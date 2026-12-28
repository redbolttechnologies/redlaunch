package runtimes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

// web answers requests by address and stands in for the internet.
type web map[string][]byte

func (w web) RoundTrip(request *http.Request) (*http.Response, error) {
	body, ok := w[request.URL.String()]
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{}, Request: request, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

type fixture struct {
	*Service
	t     *testing.T
	web   web
	calls []string
	fail  func(call string) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	f := &fixture{t: t, web: web{}, fail: func(string) error { return nil }}
	service, err := New(t.Context(), database, f, "arm64")
	if err != nil {
		t.Fatal(err)
	}
	service.root = t.TempDir()
	service.catalog.client = newClient()
	service.catalog.client.Transport = f.web
	if err := os.MkdirAll(service.path(commandPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f.Service = service
	return f
}

// Run returns the content of the checked program as its version.
func (f *fixture) Run(_ context.Context, name string, args ...string) (string, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	if err := f.fail(call); err != nil {
		return "", err
	}
	if name == "apt-cache" {
		return "libicu72 - International Components\nlibicu76 - International Components\n", nil
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, f.root+"/") {
			contents, err := os.ReadFile(arg)
			return string(contents), err
		}
	}
	return "", nil
}

// publish makes one Go version the newest of its line.
func (f *fixture) publish(version string) {
	f.t.Helper()
	archive := tarGzip(f.t, entry{name: "go/bin/go", body: "go version go" + version, mode: 0o755}, entry{name: "go/bin/gofmt", mode: 0o755})
	digest := sha256.Sum256(archive)
	name := "go" + version + ".linux-arm64.tar.gz"
	f.web["https://go.dev/dl/"+name] = archive
	f.web["https://go.dev/dl/?mode=json"], _ = json.Marshal([]map[string]any{{"version": "go" + version, "stable": true, "files": []map[string]string{
		{"filename": name, "os": "linux", "arch": "arm64", "kind": "archive", "sha256": hex.EncodeToString(digest[:])}}}})
	_ = f.Check(f.t.Context()) // Only Go is published, so other runtimes fail.
}

func (f *fixture) install(id, line string) job.Progress {
	f.t.Helper()
	if err := f.Install(f.t.Context(), id, line); err != nil {
		f.t.Fatal(err)
	}
	_ = f.Wait(f.t.Context())
	f.changes.Lock() // Cleaning up has finished.
	f.changes.Unlock()
	progress, _ := f.Progress()
	return progress
}

func (f *fixture) overview(id string) Overview {
	f.t.Helper()
	list, err := f.List(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, overview := range list {
		if overview.ID == id {
			return overview
		}
	}
	f.t.Fatal("unknown runtime")
	return Overview{}
}

func (f *fixture) current(id, line string) string {
	target, _ := os.Readlink(f.build(id, line, currentLink))
	return target
}

func (f *fixture) builds(id, line string) string {
	entries, _ := os.ReadDir(filepath.Dir(f.build(id, line, currentLink)))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, " ")
}

func TestLifecycle(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	if overview := f.overview("go"); len(overview.Installed) != 0 || len(overview.Available) != 1 || overview.CheckFailed {
		t.Fatalf("overview = %+v", overview)
	}
	if !f.overview("jdk").CheckFailed {
		t.Fatal("the failed check of another runtime is not visible")
	}
	if progress := f.install("go", "1.27"); progress.State != "complete" {
		t.Fatalf("progress = %+v", progress)
	}
	if call := f.calls[0]; !strings.HasPrefix(call, "runuser -u nobody -- env -i ") {
		t.Fatalf("the new build ran as root: %q", call)
	}
	if err := f.Install(t.Context(), "go", "1.27"); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("repeated installation error = %v", err)
	}
	if err := f.SetDefault(t.Context(), "go", "1.27"); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(f.path("/usr/local/bin/gofmt")); target != "/opt/redlaunch-native/runtimes/go/1.27/current/bin/gofmt" {
		t.Fatalf("command link = %q", target)
	}
	for _, version := range []string{"1.27.2", "1.27.10"} {
		f.publish(version)
		if update := f.overview("go").Installed[0].Update; update != version {
			t.Fatalf("update = %q", update)
		}
		if progress := f.install("go", "1.27"); progress.State != "complete" || f.current("go", "1.27") != version {
			t.Fatalf("progress = %+v", progress)
		}
	}
	if got := f.builds("go", "1.27"); got != "1.27.10 1.27.2 current" {
		t.Fatalf("builds = %q", got)
	}
	if err := f.RollBack(t.Context(), "go", "1.27"); err != nil {
		t.Fatal(err)
	}
	if installed := f.overview("go").Installed[0]; f.current("go", "1.27") != "1.27.2" || installed.Previous != "1.27.10" || installed.Update != "1.27.10" || !installed.Default {
		t.Fatalf("after rollback: %+v", installed)
	}
	// Returning to the newer build reuses the kept files.
	delete(f.web, "https://go.dev/dl/go1.27.10.linux-arm64.tar.gz")
	if progress := f.install("go", "1.27"); progress.State != "complete" || f.current("go", "1.27") != "1.27.10" {
		t.Fatalf("progress = %+v", progress)
	}
	if err := f.Remove(t.Context(), "go", "1.27"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.path("/usr/local/bin/go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the default command remains")
	}
	if f.builds("go", "1.27") != "" || len(f.overview("go").Installed) != 0 {
		t.Fatal("the runtime remains")
	}
	if err := f.Remove(t.Context(), "go", "1.27"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("repeated removal error = %v", err)
	}
}

func TestFailedUpdateKeepsTheCurrentBuild(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	f.install("go", "1.27")
	f.publish("1.27.2")
	archive := "https://go.dev/dl/go1.27.2.linux-arm64.tar.gz"
	good := f.web[archive]
	for name, prepare := range map[string]func(){
		"checksum": func() { f.web[archive] = append([]byte{}, good[:len(good)-1]...) },
		"missing":  func() { delete(f.web, archive) },
		"start":    func() { f.fail = func(string) error { return errors.New("exec format error") } },
	} {
		f.web[archive], f.fail = good, func(string) error { return nil }
		prepare()
		if progress := f.install("go", "1.27"); progress.State != "failed" {
			t.Fatalf("%s: progress = %+v", name, progress)
		}
		if f.current("go", "1.27") != "1.27.1" || f.builds("go", "1.27") != "1.27.1 current" {
			t.Fatalf("%s: current = %q, builds = %q", name, f.current("go", "1.27"), f.builds("go", "1.27"))
		}
		if leftovers, _ := filepath.Glob(f.path(Directory + "/.install-*")); len(leftovers) != 0 {
			t.Fatalf("%s: leftovers = %q", name, leftovers)
		}
	}
}

func TestDefaultDoesNotReplaceForeignCommands(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	f.install("go", "1.27")
	foreign := f.path("/usr/local/bin/gofmt")
	if err := system.WriteFile(foreign, "mine", 0o755); err != nil {
		t.Fatal(err)
	}
	var exists *CommandExistsError
	if err := f.SetDefault(t.Context(), "go", "1.27"); !errors.As(err, &exists) || exists.Path != "/usr/local/bin/gofmt" {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Lstat(f.path("/usr/local/bin/go")); !errors.Is(err, os.ErrNotExist) || f.overview("go").Installed[0].Default {
		t.Fatal("the default was changed partially")
	}
}

func TestOnlyOneChangeAtATime(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	f.install("go", "1.27")
	f.changes.Lock()
	defer f.changes.Unlock()
	f.publish("1.27.2")
	for _, err := range []error{f.Install(t.Context(), "go", "1.27"), f.Remove(t.Context(), "go", "1.27"), f.RollBack(t.Context(), "go", "1.27")} {
		if !errors.Is(err, job.ErrRunning) {
			t.Errorf("error = %v", err)
		}
	}
}

func TestUnknownNamesAreRejected(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	for _, name := range [][2]string{{"ruby", "3"}, {"go", "../../etc"}, {"go", "1.2"}} {
		if err := f.Install(t.Context(), name[0], name[1]); !errors.Is(err, ErrUnknown) {
			t.Errorf("%v: %v", name, err)
		}
		if err := f.Remove(t.Context(), name[0], name[1]); err == nil {
			t.Errorf("%v was removed", name)
		}
	}
}

func TestRecover(t *testing.T) {
	f := newFixture(t)
	f.publish("1.27.1")
	f.install("go", "1.27")
	if err := f.SetDefault(t.Context(), "go", "1.27"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".install-1/build", "go/1.27/1.27.9", "go/1.99/1.99.1"} {
		if err := os.MkdirAll(f.path(Directory+"/"+path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.link("go", "1.27", "1.27.9"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path("/usr/local/bin/go")); err != nil {
		t.Fatal(err)
	}
	if err := f.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.current("go", "1.27") != "1.27.1" || f.builds("go", "1.27") != "1.27.1 current" || f.builds("go", "1.99") != "" {
		t.Fatalf("current = %q, builds = %q", f.current("go", "1.27"), f.builds("go", "1.27"))
	}
	if _, err := os.Lstat(f.path("/usr/local/bin/go")); err != nil {
		t.Fatal("the default command was not restored")
	}
	if leftovers, _ := filepath.Glob(f.path(Directory + "/.install-*")); len(leftovers) != 0 {
		t.Fatalf("leftovers = %q", leftovers)
	}
}

func TestDotnetPackages(t *testing.T) {
	f := newFixture(t)
	if err := f.installDotnetPackages(t.Context()); err != nil {
		t.Fatal(err)
	}
	if last := f.calls[len(f.calls)-1]; !strings.HasSuffix(last, " tzdata libicu76") {
		t.Fatalf("call = %q", last)
	}
}

func TestSupportStatus(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		line Line
		want Status
	}{
		{Line{Name: "3.14", EndsOn: "2030-10-31"}, StatusCurrent},
		{Line{Name: "3.14", EndsOn: "2027-02-01"}, StatusEndingSoon},
		{Line{Name: "3.14", EndsOn: "2026-12-28"}, StatusEndingSoon},
		{Line{Name: "3.14", EndsOn: "2026-12-01"}, StatusEnded},
		{Line{Name: "3.14", Ended: true}, StatusEnded},
		{Line{Name: "3.14"}, StatusCurrent},
		{Line{Name: "3.15"}, StatusEnded},
	} {
		if got := describe(store.RuntimeLine{Line: "3.14", Version: "3.14.1"}, []Line{test.line}, now).Support; got != test.want {
			t.Errorf("%+v: %s", test.line, got)
		}
	}
	if got := describe(store.RuntimeLine{Line: "3.14"}, nil, now).Support; got != StatusCurrent {
		t.Errorf("unknown support = %s", got)
	}
}

func TestCompareVersions(t *testing.T) {
	ordered := []string{"1.9.9", "1.10.0", "3.14.11+20261201", "3.14.11+20261215", "25", "25.0.5+8", "25.0.5.1+2", "25.0.5.1+10"}
	for i := range ordered[1:] {
		if compareVersions(ordered[i], ordered[i+1]) >= 0 || compareVersions(ordered[i+1], ordered[i]) <= 0 {
			t.Errorf("%s is not older than %s", ordered[i], ordered[i+1])
		}
	}
	if compareVersions("1.27", "1.27.0") != 0 {
		t.Error("1.27 differs from 1.27.0")
	}
}

func TestLineValidation(t *testing.T) {
	valid := Line{Name: "1.27", Version: "1.27.1", URL: "https://go.dev/dl/go.tar.gz", Checksum: strings.Repeat("a", 64)}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Line){
		func(l *Line) { l.Name = "../x" }, func(l *Line) { l.Version = "1/../../x" }, func(l *Line) { l.Checksum = "" },
		func(l *Line) { l.URL = "http://go.dev/dl/go.tar.gz" }, func(l *Line) { l.URL = "https://example.com/go.tar.gz" },
		func(l *Line) { l.URL = "https://127.0.0.1/go.tar.gz" }, func(l *Line) { l.URL = "https://go.dev/dl/go.exe" },
	} {
		line := valid
		change(&line)
		if line.validate() == nil {
			t.Errorf("accepted %+v", line)
		}
	}
}

func TestCatalogs(t *testing.T) {
	sum := strings.Repeat("a", 64)
	github := func(assets ...string) []map[string]string {
		var list []map[string]string
		for _, name := range assets {
			list = append(list, map[string]string{"name": name, "browser_download_url": "https://github.com/x/" + name})
		}
		return list
	}
	encode := func(value any) []byte { contents, _ := json.Marshal(value); return contents }
	bun := func(version string, prerelease bool) map[string]any {
		return map[string]any{"tag_name": "bun-v" + version, "prerelease": prerelease, "assets": github("bun-linux-aarch64.zip", "SHASUMS256.txt")}
	}
	python := func(version string) string {
		return "cpython-" + version + "+20261215-aarch64-unknown-linux-gnu-install_only_stripped.tar.gz"
	}
	adoptium := func(name string) []byte {
		return encode([]any{map[string]any{"release_name": name, "binary": map[string]any{"package": map[string]string{"link": "https://github.com/x/jdk.tar.gz", "checksum": sum}}}})
	}
	f := newFixture(t)
	for address, body := range map[string][]byte{
		"https://api.github.com/repos/oven-sh/bun/releases?per_page=30": encode([]any{bun("1.6.0", true), bun("1.4.9", false), bun("1.5.0", false), bun("1.4.10", false), bun("1.3.1", false)}),
		"https://github.com/x/SHASUMS256.txt":                           []byte(sum + "  bun-linux-aarch64.zip\n"),
		dotnetMetadata + "releases-index.json": encode(map[string]any{"releases-index": []map[string]string{
			{"channel-version": "10.0", "latest-sdk": "10.0.405", "support-phase": "active", "release-type": "lts", "eol-date": "2028-11-14"},
			{"channel-version": "9.0", "latest-sdk": "9.0.321", "support-phase": "eol"}, {"channel-version": "12.0", "latest-sdk": "12.0.100-preview.1", "support-phase": "preview"}}}),
		dotnetMetadata + "10.0/releases.json": encode(map[string]any{"releases": []any{map[string]any{"sdks": []any{
			map[string]any{"version": "10.0.116"},
			map[string]any{"version": "10.0.405", "files": []map[string]string{{"name": "dotnet-sdk-linux-arm64.tar.gz", "rid": "linux-arm64", "url": "https://builds.dotnet.microsoft.com/sdk.tar.gz", "hash": strings.Repeat("B", 128)}}}}}}}),
		"https://api.adoptium.net/v3/info/available_releases":                            encode(map[string]any{"available_lts_releases": []int{8, 25}, "most_recent_feature_release": 27}),
		"https://api.github.com/repos/astral-sh/python-build-standalone/releases/latest": encode(map[string]any{"tag_name": "20261215", "assets": github(python("3.14.11"), python("3.10.20"), python("3.16.0a3"), "SHA256SUMS")}),
		"https://peps.python.org/api/release-cycle.json":                                 encode(map[string]any{"3.14": map[string]string{"status": "bugfix", "end_of_life": "2030-10"}, "3.10": map[string]string{"status": "end-of-life"}, "3.16": map[string]string{"status": "feature"}}),
		"https://github.com/x/SHA256SUMS":                                                []byte(sum + "  " + python("3.14.11") + "\n"),
	} {
		f.web[address] = body
	}
	for major, name := range map[int]string{25: "jdk-25.0.5.1+2", 27: "jdk-27.0.1+9"} {
		f.web[fmt.Sprintf("https://api.adoptium.net/v3/assets/latest/%d/hotspot?architecture=aarch64&image_type=jdk&os=linux&vendor=eclipse", major)] = adoptium(name)
	}
	for runtime, want := range map[string]string{
		"bun":    "1.5 1.5.0 false false , 1.4 1.4.10 true false ",
		"dotnet": "10.0 10.0.405 false true 2028-11-14",
		"jdk":    "27 27.0.1+9 false false , 25 25.0.5.1+2 false true ",
		"python": "3.14 3.14.11+20261215 false false 2030-10-31",
	} {
		lines, err := f.catalog.lines(t.Context(), runtime)
		if err != nil {
			t.Errorf("%s: %v", runtime, err)
			continue
		}
		var got []string
		for _, line := range lines {
			got = append(got, fmt.Sprintf("%s %s %t %t %s", line.Name, line.Version, line.Ended, line.LTS, line.EndsOn))
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("%s = %q", runtime, got)
		}
	}
	// A missing checksum must not lead to an unverified installation.
	f.web["https://github.com/x/SHA256SUMS"] = []byte("")
	if _, err := f.catalog.lines(t.Context(), "python"); err == nil {
		t.Error("a release without a checksum was accepted")
	}
}

func TestRedirectsStayOnOfficialServers(t *testing.T) {
	request, _ := http.NewRequest(http.MethodGet, "https://169.254.169.254/latest", nil)
	if err := newClient().CheckRedirect(request, nil); err == nil {
		t.Fatal("a redirect to another server was accepted")
	}
}

func TestRuntimeInUseIsKept(t *testing.T) {
	f := newFixture(t)
	database := f.store.(*store.Store)
	if err := database.SaveRuntimeLine(t.Context(), store.RuntimeLine{Runtime: "go", Line: "1.27", Version: "1.27.1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateApplication(t.Context(), store.Application{Name: "shop", Type: "service", Runtime: "go", Line: "1.27", Port: 20000}); err != nil {
		t.Fatal(err)
	}
	var inUse *InUseError
	if err := f.Remove(t.Context(), "go", "1.27"); !errors.As(err, &inUse) || inUse.Applications[0] != "shop" {
		t.Fatalf("remove = %v", err)
	}
	if _, err := f.installed(t.Context(), "go", "1.27"); err != nil {
		t.Fatal(err)
	}
}

func TestEnvironment(t *testing.T) {
	const build = "/opt/redlaunch-native/runtimes/jdk/25/current"
	if got := strings.Join(Environment("jdk", "25"), " "); got != "PATH="+build+"/bin:/usr/local/bin:/usr/bin:/bin JAVA_HOME="+build {
		t.Fatalf("environment = %s", got)
	}
	if got := Commands("jdk", "25")["java"]; got != build+"/bin/java" {
		t.Fatalf("java = %s", got)
	}
}
