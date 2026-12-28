package runtimes

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type entry struct {
	name, body, link string
	kind             byte
	mode             int64
}

func tarGzip(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	for _, e := range entries {
		if e.kind == 0 {
			e.kind = tar.TypeReg
		}
		if e.mode == 0 {
			e.mode = 0o644
		}
		if err := writer.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.kind, Linkname: e.link, Size: int64(len(e.body)), Mode: e.mode}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func unpackBytes(t *testing.T, name string, contents []byte) (string, error) {
	t.Helper()
	base := t.TempDir()
	archive, target := filepath.Join(base, name), filepath.Join(base, "target")
	if err := os.WriteFile(archive, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	err := unpack(t.Context(), archive, target, 1)
	if _, statErr := os.Lstat(filepath.Join(base, "escaped")); statErr == nil {
		t.Fatal("a file was written outside the target")
	}
	return target, err
}

func TestUnpackTar(t *testing.T) {
	target, err := unpackBytes(t, "a.tar.gz", tarGzip(t,
		entry{name: "jdk/", kind: tar.TypeDir},
		entry{name: "jdk/bin/java", body: "java", mode: 0o4777},
		entry{name: "jdk/legal/a/LICENSE", body: "text"},
		entry{name: "jdk/legal/b/LICENSE", kind: tar.TypeSymlink, link: "../a/LICENSE"},
	))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(target, "bin/java"))
	if err != nil || info.Mode() != 0o755 {
		t.Fatalf("mode = %v, %v", info, err)
	}
	if contents, err := os.ReadFile(filepath.Join(target, "legal/b/LICENSE")); err != nil || string(contents) != "text" {
		t.Fatalf("link = %q, %v", contents, err)
	}
}

func TestUnpackRejectsUnsafeTar(t *testing.T) {
	for name, entries := range map[string][]entry{
		"parent path":       {{name: "a/../../escaped", body: "x"}},
		"absolute path":     {{name: "/escaped", body: "x"}},
		"absolute link":     {{name: "a/link", kind: tar.TypeSymlink, link: "/etc/passwd"}},
		"link outside":      {{name: "a/link", kind: tar.TypeSymlink, link: "../escaped"}},
		"write through":     {{name: "a/d/", kind: tar.TypeDir}, {name: "a/link", kind: tar.TypeSymlink, link: "d"}, {name: "a/link/file", body: "x"}},
		"nested link climb": {{name: "a/b/c", kind: tar.TypeSymlink, link: ".."}, {name: "a/b/c/x", kind: tar.TypeSymlink, link: "../.."}},
		"hard link":         {{name: "a/link", kind: tar.TypeLink, link: "/etc/passwd"}},
		"device":            {{name: "a/null", kind: tar.TypeChar}},
		"overwrite":         {{name: "a/file", body: "x"}, {name: "a/file", body: "y"}},
	} {
		if _, err := unpackBytes(t, "a.tar.gz", tarGzip(t, entries...)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestUnpackZip(t *testing.T) {
	build := func(name string, mode os.FileMode) []byte {
		var buffer bytes.Buffer
		writer := zip.NewWriter(&buffer)
		header := &zip.FileHeader{Name: name}
		header.SetMode(mode)
		file, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.Write([]byte("bun"))
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}
	target, err := unpackBytes(t, "a.zip", build("bun-linux/bun", 0o755))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(target, "bun")); err != nil || info.Mode() != 0o755 {
		t.Fatalf("mode = %v, %v", info, err)
	}
	for _, name := range []string{"a/../../escaped", "/escaped", `a\..\escaped`} {
		if _, err := unpackBytes(t, "a.zip", build(name, 0o644)); err == nil {
			t.Errorf("%q was accepted", name)
		}
	}
	if _, err := unpackBytes(t, "a.zip", build("a/link", 0o777|os.ModeSymlink)); err == nil {
		t.Error("a link was accepted")
	}
}
