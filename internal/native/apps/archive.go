package apps

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	// MaxArchiveSize is the largest zip file that can be deployed.
	MaxArchiveSize = 512 << 20

	// maxDirectorySize limits the zip's table of contents, which is read into
	// memory before its entries can be counted.
	maxDirectorySize = 32 << 20
	maxLinkLength    = 4 << 10
	// blockSize is the space that a small file takes on the disk.
	blockSize = 4 << 10
)

// archiveLimits bound what one upload may contain.
type archiveLimits struct {
	archive, unpacked int64
	entries           int
}

var defaultLimits = archiveLimits{archive: MaxArchiveSize, unpacked: 2 << 30, entries: 100_000}

// zipEntry is an accepted entry with its validated path.
type zipEntry struct {
	*zip.File
	path string
}

// directoryReader stops reading a zip whose table of contents is too large.
type directoryReader struct {
	io.ReaderAt
	left     int64
	exceeded bool
}

func (r *directoryReader) ReadAt(p []byte, offset int64) (int, error) {
	if r.left -= int64(len(p)); r.left < 0 {
		r.exceeded = true
		return 0, errors.New("the table of contents is too large")
	}
	return r.ReaderAt.ReadAt(p, offset)
}

// unpackArchive extracts a zip into an existing empty directory. It returns the
// name of the single folder that contained everything and was left out, if any.
// The zip is not trusted: nothing is written or linked outside the directory.
func unpackArchive(ctx context.Context, file *os.File, size int64, directory string, limits archiveLimits, free func(string) (uint64, error)) (string, error) {
	contents := &directoryReader{ReaderAt: file, left: maxDirectorySize}
	reader, err := zip.NewReader(contents, size)
	if contents.exceeded {
		return "", tooManyFiles(limits)
	}
	if err != nil {
		return "", &InputError{Message: "The file is not a valid zip file."}
	}
	contents.ReaderAt, contents.left = file, 1<<62
	entries, folder, err := planArchive(reader.File, limits)
	if err != nil {
		return "", err
	}
	needed := uint64(0)
	for _, entry := range entries {
		needed += entry.UncompressedSize64 + blockSize
	}
	if available, err := free(directory); err != nil {
		return "", fmt.Errorf("read the free disk space: %w", err)
	} else if available < needed {
		return "", errDiskFull
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	var links []zipEntry
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		switch {
		case entry.Mode().IsDir():
			err = root.MkdirAll(entry.path, 0o755)
		case entry.Mode().IsRegular():
			err = unpackFile(root, entry)
		default:
			links = append(links, entry)
		}
		if err != nil {
			return "", unpackError(entry.Name, err)
		}
	}
	// Links come last, so that no file can be written through one.
	for _, entry := range links {
		if err := unpackLink(root, entry); err != nil {
			return "", unpackError(entry.Name, err)
		}
	}
	// A link can lead outside through another one, so follow each of them.
	for _, entry := range links {
		if _, err := root.Stat(entry.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", unsafeLink(entry.Name)
		}
	}
	return folder, nil
}

// planArchive validates the entries before anything is written.
func planArchive(files []*zip.File, limits archiveLimits) ([]zipEntry, string, error) {
	var entries []zipEntry
	var total uint64
	folder, nested, found := "", true, false
	for _, file := range files {
		if !filepath.IsLocal(file.Name) || strings.ContainsAny(file.Name, "\\\x00") {
			return nil, "", &InputError{Message: fmt.Sprintf("The zip contains the unsafe path %.200q.", file.Name)}
		}
		name := path.Clean(file.Name)
		top, _, below := strings.Cut(name, "/")
		// macOS adds its own metadata.
		if name == "." || top == "__MACOSX" || path.Base(name) == ".DS_Store" {
			continue
		}
		mode := file.Mode()
		if !mode.IsDir() && !mode.IsRegular() && mode.Type() != fs.ModeSymlink {
			return nil, "", &InputError{Message: fmt.Sprintf("The zip entry %.200q is not a file, directory, or link.", file.Name)}
		}
		if file.Flags&1 != 0 {
			return nil, "", &InputError{Message: "The zip is protected with a password. Upload it without one."}
		}
		if entries = append(entries, zipEntry{file, name}); len(entries) > limits.entries {
			return nil, "", tooManyFiles(limits)
		}
		// Checking every step keeps the sum from overflowing.
		if file.UncompressedSize64 > uint64(limits.unpacked) || total+file.UncompressedSize64 > uint64(limits.unpacked) {
			return nil, "", &InputError{Message: fmt.Sprintf("The unpacked files are larger than %d MB.", limits.unpacked>>20)}
		}
		total += file.UncompressedSize64
		found = found || !mode.IsDir()
		if folder == "" {
			folder = top
		}
		if top != folder || !below && !mode.IsDir() {
			nested = false
		}
	}
	if !found {
		return nil, "", &InputError{Message: "The zip contains no files."}
	}
	if !nested {
		return entries, "", nil
	}
	kept := entries[:0]
	for _, entry := range entries {
		if _, rest, below := strings.Cut(entry.path, "/"); below {
			kept = append(kept, zipEntry{entry.File, rest})
		}
	}
	return kept, folder, nil
}

func unpackFile(root *os.Root, entry zipEntry) error {
	if err := root.MkdirAll(path.Dir(entry.path), 0o755); err != nil {
		return err
	}
	contents, err := entry.Open()
	if err != nil {
		return damaged(err)
	}
	defer contents.Close()
	mode := fs.FileMode(0o644)
	if entry.Mode()&0o111 != 0 {
		mode = 0o755
	}
	file, err := root.OpenFile(entry.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	// The size in the table of contents was checked, but may be wrong.
	source := &readErrors{Reader: io.LimitReader(contents, int64(entry.UncompressedSize64)+1)}
	written, err := io.Copy(file, source)
	if source.err != nil {
		err = damaged(source.err)
	} else if err == nil && written != int64(entry.UncompressedSize64) {
		err = damaged(errors.New("wrong size"))
	}
	return errors.Join(err, file.Chmod(mode), file.Close())
}

func unpackLink(root *os.Root, entry zipEntry) error {
	contents, err := entry.Open()
	if err != nil {
		return damaged(err)
	}
	defer contents.Close()
	target, err := io.ReadAll(io.LimitReader(contents, maxLinkLength+1))
	if err != nil {
		return damaged(err)
	}
	if len(target) == 0 || len(target) > maxLinkLength || strings.ContainsRune(string(target), 0) || path.IsAbs(string(target)) || !filepath.IsLocal(path.Join(path.Dir(entry.path), string(target))) {
		return unsafeLink(entry.Name)
	}
	if err := root.MkdirAll(path.Dir(entry.path), 0o755); err != nil {
		return err
	}
	return root.Symlink(string(target), entry.path)
}

// readErrors remembers a failed read, to tell a damaged zip from a full disk.
type readErrors struct {
	io.Reader
	err error
}

func (r *readErrors) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

var errDiskFull = &InputError{Message: "There is not enough free disk space for this upload."}

func damaged(err error) error {
	if errors.Is(err, zip.ErrAlgorithm) {
		return &InputError{Message: "The zip uses a compression method that is not supported. Use the standard one, Deflate."}
	}
	return &InputError{Message: "The zip file is damaged."}
}

func unsafeLink(name string) error {
	return &InputError{Message: fmt.Sprintf("The link %.200q in the zip leads outside the uploaded files.", name)}
}

func tooManyFiles(limits archiveLimits) error {
	return &InputError{Message: fmt.Sprintf("The zip contains more than %d files and directories, or very long names.", limits.entries)}
}

func unpackError(name string, err error) error {
	var input *InputError
	switch {
	case errors.As(err, &input):
		return input
	case errors.Is(err, syscall.ENOSPC):
		return errDiskFull
	case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EISDIR):
		return &InputError{Message: fmt.Sprintf("The zip contains %.200q more than once, or as both a file and a directory.", name)}
	case errors.Is(err, syscall.ENAMETOOLONG):
		return &InputError{Message: fmt.Sprintf("The name %.200q in the zip is too long.", name)}
	}
	return fmt.Errorf("unpack %.200q: %w", name, err)
}

func freeSpace(path string) (uint64, error) {
	var state syscall.Statfs_t
	if err := syscall.Statfs(path, &state); err != nil {
		return 0, err
	}
	return uint64(state.Bavail) * uint64(state.Bsize), nil
}
