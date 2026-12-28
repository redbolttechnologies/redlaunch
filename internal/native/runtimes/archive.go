package runtimes

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	maxUnpackedSize = 4 << 30
	maxEntries      = 200_000
)

// unpack extracts a tar.gz or zip archive into an existing empty directory and
// drops the given number of leading path components. The checksum was verified
// before, but the archive is still not trusted: nothing may be written or
// linked outside the directory.
func unpack(ctx context.Context, archive, directory string, strip int) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	u := &unpacker{ctx: ctx, root: root, strip: strip, links: map[string]bool{}}
	if strings.HasSuffix(archive, ".zip") {
		return u.zip(archive)
	}
	return u.tarGzip(archive)
}

type unpacker struct {
	ctx     context.Context
	root    *os.Root
	strip   int
	links   map[string]bool
	entries int
	written int64
}

func (u *unpacker) zip(archive string) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer reader.Close()
	for _, file := range reader.File {
		mode := file.Mode()
		if !mode.IsDir() && !mode.IsRegular() {
			return fmt.Errorf("archive entry %q has an unsupported type", file.Name)
		}
		name, err := u.name(file.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		if mode.IsDir() {
			err = u.root.MkdirAll(name, 0o755)
		} else {
			var contents io.ReadCloser
			if contents, err = file.Open(); err == nil {
				err = errors.Join(u.file(name, mode, contents), contents.Close())
			}
		}
		if err != nil {
			return fmt.Errorf("unpack %q: %w", file.Name, err)
		}
	}
	return nil
}

func (u *unpacker) tarGzip(archive string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		name, err := u.name(header.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = u.root.MkdirAll(name, 0o755)
		case tar.TypeReg:
			err = u.file(name, header.FileInfo().Mode(), reader)
		case tar.TypeSymlink:
			err = u.symlink(name, header.Linkname)
		case tar.TypeXGlobalHeader:
		default:
			err = errors.New("unsupported entry type")
		}
		if err != nil {
			return fmt.Errorf("unpack %q: %w", header.Name, err)
		}
	}
}

// name validates an entry's path and removes the leading components. It returns
// an empty string for entries above the stripped level.
func (u *unpacker) name(entry string) (string, error) {
	if err := u.ctx.Err(); err != nil {
		return "", err
	}
	if u.entries++; u.entries > maxEntries {
		return "", errors.New("the archive has too many entries")
	}
	if !filepath.IsLocal(entry) || strings.Contains(entry, `\`) {
		return "", fmt.Errorf("archive entry %q has an unsafe path", entry)
	}
	name := path.Clean(entry)
	if name == "." {
		return "", nil
	}
	parts := strings.Split(name, "/")
	if len(parts) <= u.strip {
		return "", nil
	}
	parts = parts[u.strip:]
	// Writing through a link inside the archive would make its location
	// differ from its name.
	for i := 1; i < len(parts); i++ {
		if u.links[path.Join(parts[:i]...)] {
			return "", fmt.Errorf("archive entry %q is inside a link", entry)
		}
	}
	return path.Join(parts...), nil
}

func (u *unpacker) file(name string, mode os.FileMode, contents io.Reader) error {
	if err := u.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	permissions := os.FileMode(0o644)
	if mode&0o111 != 0 {
		permissions = 0o755
	}
	file, err := u.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, permissions)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(contents, maxUnpackedSize-u.written+1))
	u.written += written
	if copyErr == nil && u.written > maxUnpackedSize {
		copyErr = errors.New("the archive is too large")
	}
	return errors.Join(copyErr, file.Chmod(permissions), file.Close())
}

func (u *unpacker) symlink(name, target string) error {
	if path.IsAbs(target) || !filepath.IsLocal(path.Join(path.Dir(name), target)) {
		return fmt.Errorf("link target %q is outside the archive", target)
	}
	if err := u.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	u.links[name] = true
	return u.root.Symlink(target, name)
}
