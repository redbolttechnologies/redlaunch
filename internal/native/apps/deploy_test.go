package apps

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"redlaunch/internal/native/store"
)

type zipFile struct {
	name, body string
	mode       fs.FileMode
}

func makeZip(t *testing.T, files ...zipFile) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, f := range files {
		header := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
		if f.mode != 0 {
			header.SetMode(f.mode)
		}
		entry, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func (f *fixture) deploy(name string, files ...zipFile) (Deployment, error) {
	f.t.Helper()
	return f.Deploy(f.t.Context(), name, bytes.NewReader(makeZip(f.t, files...)))
}

// clean checks that no upload or replaced file is left.
func (f *fixture) clean() {
	f.t.Helper()
	if entries, err := os.ReadDir(f.Service.path(deployments)); err != nil || len(entries) != 0 {
		f.t.Errorf("left over: %v, %v", entries, err)
	}
}

// breakVersion lets the service end whenever its files contain "broken".
func (f *fixture) breakVersion() {
	f.fail = func(call string) error {
		if strings.HasPrefix(call, "systemctl restart") {
			f.active = "active"
			if strings.Contains(f.read(shopFolder+"/app/version"), "broken") {
				f.active = "activating"
			}
		}
		return nil
	}
}

func TestDeployReplacesFiles(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./bin/shop"})
	f.write(shopFolder+"/app/old", "old")
	f.write(shopFolder+"/data/kept", "kept")
	f.write(shopFolder+"/vars.env", "A=1\n")
	f.calls = nil
	result, err := f.deploy("shop",
		zipFile{name: "dist/"}, zipFile{name: "dist/bin/shop", body: "program"}, zipFile{name: "dist/run.sh", body: "x", mode: 0o4755},
		zipFile{name: "dist/link", body: "bin/shop", mode: fs.ModeSymlink | 0o777}, zipFile{name: "dist/.DS_Store", body: "x"}, zipFile{name: "__MACOSX/dist/._x", body: "x"})
	if err != nil || result.RemovedFolder != "dist" {
		t.Fatalf("deploy = %+v, %v", result, err)
	}
	if f.read(shopFolder+"/app/link") != "program" || f.exists(shopFolder+"/app/old") || f.exists(shopFolder+"/app/.DS_Store") || f.read(shopFolder+"/data/kept") != "kept" || f.read(shopFolder+"/vars.env") != "A=1\n" {
		t.Error("the wrong files were replaced")
	}
	for name, want := range map[string]fs.FileMode{"": 0o750, "/bin": 0o755, "/bin/shop": 0o755, "/run.sh": 0o755} {
		if info, err := os.Stat(filepath.Join(f.root, shopFolder, "app"+name)); err != nil || info.Mode() != want && info.Mode() != want|fs.ModeDir {
			t.Errorf("mode of %q = %v, %v", name, info.Mode(), err)
		}
	}
	owned := 0
	for name, owner := range f.owners {
		if strings.Contains(name, ".deployments/") {
			owned++
			if owner != "991:991" {
				t.Errorf("%s belongs to %s", name, owner)
			}
		}
	}
	if owned != 5 {
		t.Errorf("%d files got an owner", owned)
	}
	stop, start := slices.Index(f.calls, "systemctl stop redlaunch-app-shop.service"), slices.Index(f.calls, "systemctl restart redlaunch-app-shop.service")
	if stop < 0 || start < stop {
		t.Errorf("calls = %q", f.calls)
	}
	if info, err := os.Stat(f.Service.path(deployments)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("other users can read uploads: %v, %v", info.Mode(), err)
	}
	f.clean()
}

func TestDeployStaticSite(t *testing.T) {
	f := newFixture(t)
	f.create("docs", TypeStatic, Input{})
	f.calls = nil
	result, err := f.deploy("docs", zipFile{name: "index.html", body: "hi"}, zipFile{name: "css/a.css", body: "x"})
	if err != nil || result.RemovedFolder != "" || len(f.calls) != 0 {
		t.Fatalf("deploy = %+v, %v, calls %q", result, err, f.calls)
	}
	folder := Directory[1:] + "/docs/app"
	if info, err := os.Stat(filepath.Join(f.root, folder)); err != nil || info.Mode().Perm() != 0o755 || f.read(folder+"/index.html") != "hi" {
		t.Fatalf("site = %v, %v", info, err)
	}
	f.clean()
}

func TestFailedDeployment(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "perl x"})
	f.breakVersion()
	// Nothing was running before, so there is nothing to go back to.
	f.active = "inactive"
	if _, err := f.deploy("shop", zipFile{name: "version", body: "broken 1"}); !errors.Is(err, ErrStopped) || errors.Is(err, ErrRestored) || f.read(shopFolder+"/app/version") != "broken 1" {
		t.Fatalf("first deployment: %v", err)
	}
	if _, err := f.deploy("shop", zipFile{name: "version", body: "good"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.deploy("shop", zipFile{name: "version", body: "broken 2"}); !errors.Is(err, ErrRestored) || f.read(shopFolder+"/app/version") != "good" || f.active != "active" {
		t.Fatalf("broken deployment: %v, files %q", err, f.read(shopFolder+"/app/version"))
	}
	f.clean()
	f.write(shopFolder+"/app/version", "broken since")
	f.active = "active"
	if _, err := f.deploy("shop", zipFile{name: "version", body: "broken 3"}); !errors.Is(err, ErrRestoredStopped) || errors.Is(err, ErrRestored) || f.read(shopFolder+"/app/version") != "broken since" {
		t.Fatalf("both versions broken: %v", err)
	}
	f.clean()
	f.write(shopFolder+"/app/version", "good")
	f.active = "active"
	f.fail = func(call string) error {
		if strings.HasPrefix(call, "systemctl stop") {
			return errors.New("no")
		}
		return nil
	}
	if _, err := f.deploy("shop", zipFile{name: "version", body: "new"}); err == nil || f.read(shopFolder+"/app/version") != "good" {
		t.Fatalf("failed stop: %v", err)
	}
	f.clean()
}

func TestDeployRejectsArchives(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "perl x"})
	f.write(shopFolder+"/app/old", "old")
	f.limits = archiveLimits{archive: 4 << 10, unpacked: 1 << 20, entries: 5}
	link := func(name, target string) zipFile { return zipFile{name, target, fs.ModeSymlink | 0o777} }
	many := []zipFile{}
	for i := range 6 {
		many = append(many, zipFile{name: fmt.Sprint(i)})
	}
	damagedZip := makeZip(t, zipFile{name: "a", body: strings.Repeat("random? ", 20)})
	damagedZip[35] ^= 0xff
	wrongSize := makeZip(t, zipFile{name: "a", body: strings.Repeat("x", 1000)})
	directory := bytes.Index(wrongSize, []byte("PK\x01\x02"))
	copy(wrongSize[directory+24:], []byte{10, 0, 0, 0})
	encrypted := makeZip(t, zipFile{name: "a", body: "x"})
	encrypted[bytes.Index(encrypted, []byte("PK\x01\x02"))+8] |= 1
	for name, archive := range map[string][]byte{
		"empty upload":        {},
		"no zip":              []byte("<html>"),
		"no files":            makeZip(t, zipFile{name: "a/"}, zipFile{name: "__MACOSX/x"}),
		"parent path":         makeZip(t, zipFile{name: "../escaped", body: "x"}),
		"hidden parent path":  makeZip(t, zipFile{name: "a/../../escaped", body: "x"}),
		"absolute path":       makeZip(t, zipFile{name: "/escaped", body: "x"}),
		"backslashes":         makeZip(t, zipFile{name: `..\escaped`, body: "x"}),
		"duplicate":           makeZip(t, zipFile{name: "a", body: "1"}, zipFile{name: "a", body: "2"}),
		"file and directory":  makeZip(t, zipFile{name: "a", body: "1"}, zipFile{name: "a/b", body: "2"}),
		"device":              makeZip(t, zipFile{name: "a", mode: fs.ModeDevice | 0o666}),
		"absolute link":       makeZip(t, zipFile{name: "a"}, link("b", "/etc/passwd")),
		"link outside":        makeZip(t, zipFile{name: "a"}, link("b", "../secrets.env")),
		"link through a link": makeZip(t, zipFile{name: "d/a"}, link("d/up", ".."), link("x", "d/up/../../secrets.env"), zipFile{name: "y"}),
		"file through a link": makeZip(t, zipFile{name: "a"}, link("b", "."), zipFile{name: "b/c", body: "x"}),
		"too many files":      makeZip(t, many...),
		"too large unpacked":  makeZip(t, zipFile{name: "a", body: strings.Repeat("x", 1<<20+1)}),
		"too large":           bytes.Repeat([]byte("x"), 4<<10+1),
		"damaged":             damagedZip,
		"wrong size":          wrongSize,
		"encrypted":           encrypted,
	} {
		f.calls = nil
		var input *InputError
		if _, err := f.Deploy(t.Context(), "shop", bytes.NewReader(archive)); !errors.As(err, &input) || len(f.calls) != 0 {
			t.Errorf("%s: %v, calls %q", name, err, f.calls)
		}
		if _, _, err := f.CreateFrom(t.Context(), "blog", TypeService, Input{Command: "perl x"}, bytes.NewReader(archive)); !errors.As(err, &input) || f.exists(Directory+"/blog") {
			t.Errorf("%s: an application was created: %v", name, err)
		}
	}
	f.free = func(string) (uint64, error) { return 100, nil }
	if _, err := f.deploy("shop", zipFile{name: "a", body: "x"}); !errors.Is(err, errDiskFull) {
		t.Errorf("full disk: %v", err)
	}
	if f.read(shopFolder+"/app/old") != "old" || f.exists(Directory+"/escaped") || f.exists("escaped") {
		t.Error("a rejected upload changed files")
	}
	f.clean()
}

func TestArchiveDirectoryIsLimited(t *testing.T) {
	reader := &directoryReader{ReaderAt: bytes.NewReader(make([]byte, 100)), left: 50}
	if _, err := reader.ReadAt(make([]byte, 50), 0); err != nil || reader.exceeded {
		t.Fatalf("first read: %v", err)
	}
	if _, err := reader.ReadAt(make([]byte, 1), 50); err == nil || !reader.exceeded {
		t.Fatal("the limit was not enforced")
	}
}

// slowReader runs a function before the upload ends.
type slowReader struct {
	io.Reader
	during func() error
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.during != nil {
		during := r.during
		r.during = nil
		if err := during(); err != nil {
			return 0, err
		}
	}
	return r.Reader.Read(p)
}

func TestOverlappingDeployments(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "perl x"})
	f.create("blog", TypeService, Input{Command: "perl x"})
	archive := makeZip(t, zipFile{name: "version", body: "first"})
	upload := &slowReader{Reader: bytes.NewReader(archive), during: func() error {
		if _, err := f.deploy("shop", zipFile{name: "version", body: "second"}); !errors.Is(err, ErrDeploying) {
			t.Errorf("second deployment: %v", err)
		}
		if _, err := f.deploy("blog", zipFile{name: "version", body: "blog"}); err != nil {
			t.Errorf("other application: %v", err)
		}
		// Starting the panel cleans up without disturbing running uploads.
		return f.Recover(t.Context())
	}}
	if _, err := f.Deploy(t.Context(), "shop", upload); err != nil || f.read(shopFolder+"/app/version") != "first" {
		t.Fatalf("first deployment: %v", err)
	}
	upload = &slowReader{Reader: bytes.NewReader(archive), during: func() error { return io.ErrUnexpectedEOF }}
	if _, err := f.Deploy(t.Context(), "shop", upload); !errors.Is(err, ErrUpload) {
		t.Fatalf("interrupted upload: %v", err)
	}
	upload = &slowReader{Reader: bytes.NewReader(archive), during: func() error {
		if err := f.Delete(t.Context(), "shop", true); err != nil {
			return err
		}
		f.create("shop", TypeService, Input{Command: "perl x"})
		return nil
	}}
	if _, err := f.Deploy(t.Context(), "shop", upload); !errors.Is(err, store.ErrApplicationNotFound) || f.exists(shopFolder+"/app/version") {
		t.Fatalf("deployment to a replaced application: %v", err)
	}
	if _, err := f.deploy("missing", zipFile{name: "a"}); !errors.Is(err, store.ErrApplicationNotFound) {
		t.Fatalf("unknown application: %v", err)
	}
	f.clean()
}

func TestDeploymentSurvivesAClosedTab(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "perl x"})
	ctx, cancel := context.WithCancel(t.Context())
	archive := &slowReader{Reader: bytes.NewReader(makeZip(t, zipFile{name: "version", body: "new"})), during: func() error { return nil }}
	a, err := f.config.Store.Application(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := f.stage(ctx, archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.discard(upload)
	cancel()
	if err := f.release(ctx, a, upload); err != nil || f.read(shopFolder+"/app/version") != "new" {
		t.Fatalf("release: %v", err)
	}
}

func TestCreateFromZip(t *testing.T) {
	f := newFixture(t)
	f.active = "inactive"
	f.breakVersion()
	files := func(version string) io.Reader {
		return bytes.NewReader(makeZip(t, zipFile{name: "version", body: version}))
	}
	if _, _, err := f.CreateFrom(t.Context(), "Shop!", TypeService, Input{Command: "perl x"}, files("good")); err == nil {
		t.Fatal("an invalid name was accepted")
	}
	a, _, err := f.CreateFrom(t.Context(), "shop", TypeService, Input{Command: "perl x"}, files("broken"))
	if a.Name != "shop" || !errors.Is(err, ErrStopped) || f.read(shopFolder+"/app/version") != "broken" {
		t.Fatalf("application = %+v, %v", a, err)
	}
	if info, err := os.Stat(filepath.Join(f.root, Directory)); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("mode of the applications directory = %v, %v", info.Mode(), err)
	}
	f.clean()
}

func TestRecoverInterruptedDeployment(t *testing.T) {
	const active = Directory + "/.deployments/active-shop"
	for name, test := range map[string]struct {
		files map[string]string
		// moved means the application's own files are still in active.
		moved   bool
		enabled bool
	}{
		"before the files were moved":    {map[string]string{"app/version": "old", "active/new/version": "new"}, false, true},
		"between the moves":              {map[string]string{"active/previous/version": "old", "active/new/version": "new"}, true, true},
		"before the new version started": {map[string]string{"app/version": "new", "active/previous/version": "old"}, false, true},
		"during the rollback":            {map[string]string{"active/previous/version": "old", "active/failed/version": "new"}, true, true},
		"stopped application":            {map[string]string{"app/version": "new", "active/previous/version": "old"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.create("shop", TypeService, Input{Command: "perl x"})
			if test.moved {
				if err := os.Remove(filepath.Join(f.root, shopFolder, "app")); err != nil {
					t.Fatal(err)
				}
			}
			for file, contents := range test.files {
				path := strings.Replace(shopFolder+"/"+file, shopFolder+"/active", active, 1)
				if err := os.MkdirAll(filepath.Dir(filepath.Join(f.root, path)), 0o755); err != nil {
					t.Fatal(err)
				}
				f.write(path, contents)
			}
			if err := os.MkdirAll(filepath.Join(f.root, Directory, ".deployments/upload-1/new"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			f.fail = func(call string) error {
				if strings.Contains(call, "is-enabled") && !test.enabled {
					return errors.New("disabled")
				}
				return nil
			}
			if err := f.Recover(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := f.read(shopFolder + "/app/version"); got != "old" {
				t.Errorf("version = %q", got)
			}
			if restarted := slices.Contains(f.calls, "systemctl restart --no-block redlaunch-app-shop.service"); restarted != test.enabled {
				t.Errorf("calls = %q", f.calls)
			}
			f.clean()
		})
	}
}
