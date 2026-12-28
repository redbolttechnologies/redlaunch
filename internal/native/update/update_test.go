package update

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/github"
	"redlaunch/internal/native/install"
)

const checksum = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fakeReleases struct{ release github.Release }

func (f *fakeReleases) LatestWithManifest(context.Context, string) (github.Release, error) {
	return f.release, nil
}

func (f *fakeReleases) Download(_ context.Context, _ application.ReleaseAsset, destination, expected string, _ int64) error {
	if expected != checksum {
		return errors.New("wrong checksum requested")
	}
	return os.WriteFile(destination, []byte("new"), 0o600)
}

func release(version string, contractVersion int) github.Release {
	contents, _ := json.Marshal(map[string]any{
		"version": version, "contract": contractVersion,
		"binaries": map[string]any{"amd64": map[string]string{"asset": "native-amd64", "sha256": checksum}},
	})
	return github.Release{
		Version: version, Manifest: contents,
		Assets:    []application.ReleaseAsset{{Name: "native-amd64", URL: "https://github.com/a"}},
		Checksums: map[string]string{"native-amd64": checksum},
	}
}

type fixture struct {
	*Service
	t        *testing.T
	releases *fakeReleases
	calls    []string
	// onCall can fail a command or stop the update.
	onCall func(call string) error
	// healthy decides by the content of the installed program.
	healthy func(program string) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, releases: &fakeReleases{release: release("v2.0.0", 1)}, onCall: func(string) error { return nil }, healthy: func(string) error { return nil }}
	stateDirectory := t.TempDir()
	service, err := New(Config{
		Releases: f.releases, Runner: f, Version: "v1.0.0", Architecture: "amd64",
		StateDirectory: stateDirectory, BinaryDirectory: t.TempDir(),
		Snapshot: func(_ context.Context, destination string) error {
			return copyFile(filepath.Join(stateDirectory, "panel.db"), destination, 0o600)
		},
		Healthy: func(context.Context) error { return f.healthy(f.read(f.binary(install.BinaryName))) },
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Service = service
	f.write(f.binary(install.BinaryName), "old")
	f.write(filepath.Join(stateDirectory, "panel.db"), "old data")
	return f
}

func (f *fixture) Run(_ context.Context, name string, args ...string) (string, error) {
	call := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	f.calls = append(f.calls, call)
	if strings.HasSuffix(name, ".new") {
		return "redlaunch-native v2.0.0 (commit x)", f.onCall(call)
	}
	return "", f.onCall(call)
}

func (f *fixture) read(path string) string {
	f.t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(contents)
}

func (f *fixture) write(path, contents string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) database() string { return filepath.Join(f.config.StateDirectory, "panel.db") }

// download runs the panel's part of the update.
func (f *fixture) download() Progress {
	f.t.Helper()
	if err := f.Start("v2.0.0"); err != nil {
		f.t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		done := !f.downloading
		f.mu.Unlock()
		if done {
			return f.progress()
		}
		time.Sleep(time.Millisecond)
	}
	f.t.Fatal("the download did not finish")
	return Progress{}
}

func (f *fixture) progress() Progress {
	f.t.Helper()
	progress, ok, err := f.Progress()
	if err != nil || !ok {
		f.t.Fatalf("progress = %t, %v", ok, err)
	}
	return progress
}

func TestCheck(t *testing.T) {
	f := newFixture(t)
	if status, err := f.Check(t.Context()); err != nil || !status.Available || status.Latest != "v2.0.0" {
		t.Fatalf("status = %+v, %v", status, err)
	}
	f.releases.release = release("v1.0.0", 1)
	if status, err := f.Check(t.Context()); err != nil || status.Available {
		t.Fatalf("current status = %+v, %v", status, err)
	}
	f.releases.release = release("v2.0.0", 2)
	if _, err := f.Check(t.Context()); !errors.Is(err, application.ErrReleaseIncompatible) {
		t.Fatalf("contract error = %v", err)
	}
	f.releases.release = release("v2.0.0", 1)
	f.releases.release.Checksums["native-amd64"] = strings.Repeat("b", 64)
	if _, err := f.Check(t.Context()); !errors.Is(err, application.ErrReleaseUnavailable) {
		t.Fatalf("checksum error = %v", err)
	}
	f.config.Version = "dev"
	if _, err := f.Check(t.Context()); !errors.Is(err, ErrDevelopmentBuild) {
		t.Fatalf("development error = %v", err)
	}
}

func TestUpdateSucceeds(t *testing.T) {
	f := newFixture(t)
	if progress := f.download(); progress.State != "running" || !progress.Downloaded {
		t.Fatalf("progress = %+v", progress)
	}
	if err := f.Start("v2.0.0"); !errors.Is(err, ErrRunning) {
		t.Fatalf("second update error = %v", err)
	}
	if err := f.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.read(f.binary(install.BinaryName)); got != "new" {
		t.Fatalf("program = %q", got)
	}
	if got := f.read(f.binary(install.PreviousName)); got != "old" {
		t.Fatalf("previous program = %q", got)
	}
	if progress := f.progress(); progress.State != "complete" || f.pending() {
		t.Fatalf("progress = %+v", progress)
	}
}

func TestUpdateRollsBackWhenUnhealthy(t *testing.T) {
	f := newFixture(t)
	f.healthy = func(program string) error {
		if program != "new" {
			return nil
		}
		// The new version migrates the data before it fails.
		f.write(f.database(), "new data")
		f.write(f.database()+"-wal", "new log")
		return errors.New("no answer")
	}
	f.download()
	if err := f.Apply(t.Context()); err == nil {
		t.Fatal("the failed update was reported as successful")
	}
	if got := f.read(f.binary(install.BinaryName)); got != "old" {
		t.Fatalf("program = %q", got)
	}
	if got := f.read(f.database()); got != "old data" {
		t.Fatalf("database = %q", got)
	}
	if _, err := os.Stat(f.database() + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write-ahead log error = %v", err)
	}
	if progress := f.progress(); progress.State != "rolled_back" || !strings.Contains(progress.Reason, "no answer") || f.pending() {
		t.Fatalf("progress = %+v", progress)
	}
}

func TestUpdateKeepsCurrentProgramWhenStopFails(t *testing.T) {
	f := newFixture(t)
	f.download()
	f.onCall = func(call string) error {
		if strings.HasPrefix(call, "systemctl stop") {
			return errors.New("stop failed")
		}
		return nil
	}
	_ = f.Apply(t.Context())
	if got := f.read(f.binary(install.BinaryName)); got != "old" || f.progress().State != "rolled_back" {
		t.Fatalf("program = %q, progress = %+v", got, f.progress())
	}
}

func TestInterruptedUpdateIsRolledBackAtTheNextBoot(t *testing.T) {
	f := newFixture(t)
	f.download()
	ctx, shutDown := context.WithCancel(t.Context())
	f.onCall = func(call string) error {
		if strings.HasPrefix(call, "systemctl start redlaunch-native.service") {
			shutDown()
			return ctx.Err()
		}
		return nil
	}
	if err := f.Apply(ctx); !errors.Is(err, context.Canceled) || !f.pending() {
		t.Fatalf("interrupted error = %v, pending = %t", err, f.pending())
	}
	f.onCall = func(string) error { return nil }
	_ = f.Apply(t.Context())
	if got := f.read(f.binary(install.BinaryName)); got != "old" || f.progress().State != "rolled_back" || f.pending() {
		t.Fatalf("program = %q, progress = %+v", got, f.progress())
	}
}

func TestFailedRollbackIsReported(t *testing.T) {
	f := newFixture(t)
	f.healthy = func(string) error { return errors.New("no answer") }
	f.download()
	_ = f.Apply(t.Context())
	if progress := f.progress(); progress.State != "failed" {
		t.Fatalf("progress = %+v", progress)
	}
}

func TestDownloadedProgramMustStart(t *testing.T) {
	f := newFixture(t)
	f.onCall = func(string) error { return errors.New("exec format error") }
	if progress := f.download(); progress.State != "failed" || f.pending() {
		t.Fatalf("progress = %+v", progress)
	}
	if err := f.Apply(t.Context()); err != nil || f.read(f.binary(install.BinaryName)) != "old" {
		t.Fatalf("nothing was prepared, error = %v", err)
	}
}

func TestStartRefusesDowngrade(t *testing.T) {
	f := newFixture(t)
	for _, version := range []string{"v1.0.0", "v0.9.0", "latest"} {
		if err := f.Start(version); err == nil {
			t.Errorf("version %s was accepted", version)
		}
	}
}
