package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/native/envfile"
	"redlaunch/internal/native/store"
)

type fakeProxy struct{ removed []int64 }

func (f *fakeProxy) RemoveApplication(_ context.Context, id int64) error {
	f.removed = append(f.removed, id)
	return nil
}

type fixture struct {
	*Service
	proxy    *fakeProxy
	journal  string
	t        *testing.T
	root     string
	database *store.Store
	calls    []string
	owners   map[string]string
	// fail returns an error for a command, or nil.
	fail func(call string) error
	// active and startedAt describe every unit.
	active    string
	startedAt time.Time
	// ignored names a sandbox option without effect.
	ignored string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	f := &fixture{proxy: &fakeProxy{}, t: t, root: t.TempDir(), database: database, owners: map[string]string{}, fail: func(string) error { return nil }, active: "active", startedAt: time.Now().Add(time.Hour)}
	service, err := New(Config{Store: database, Runner: f, Proxy: f.proxy, Root: f.root,
		Chown: func(path string, uid, gid int) error {
			name, _ := filepath.Rel(f.root, path)
			f.owners[name] = fmt.Sprintf("%d:%d", uid, gid)
			return nil
		},
		PortFree: func(port string) error {
			if port == "20000" {
				return errors.New("in use")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	service.settle = 0
	f.Service = service
	for _, folder := range []string{"etc/systemd/system", "etc/caddy", "run", "usr/bin"} {
		if err := os.MkdirAll(filepath.Join(f.root, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("etc/passwd", "root:x:0:0:root:/root:/bin/bash\napp-taken:x:990:990::/:/bin/sh\n")
	f.write("usr/bin/perl", "")
	if err := os.Chmod(filepath.Join(f.root, "usr/bin/perl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SaveRuntimeLine(t.Context(), store.RuntimeLine{Runtime: "bun", Line: "1.5", Version: "1.5.1"}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) Run(_ context.Context, name string, args ...string) (string, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	if err := f.fail(call); err != nil {
		return "", err
	}
	switch {
	case name == "useradd":
		f.write("etc/passwd", f.read("etc/passwd")+args[len(args)-1]+":x:991:991::/:/bin/sh\n")
	case name == "userdel":
		var kept string
		for line := range strings.Lines(f.read("etc/passwd")) {
			if !strings.HasPrefix(line, args[len(args)-1]+":") {
				kept += line
			}
		}
		f.write("etc/passwd", kept)
	case call == "systemctl start "+probeUnit:
		var result string
		for line := range strings.Lines(f.read("etc/systemd/system/" + probeUnit)) {
			if strings.TrimSpace(line) != f.ignored {
				result += line
			}
		}
		f.write("run/redlaunch-native-probe", result)
	case strings.HasPrefix(call, "systemctl show"):
		var blocks []string
		for _, unit := range args[3:] {
			blocks = append(blocks, fmt.Sprintf("Id=%s\nActiveState=%s\nSubState=x\nExecMainStartTimestamp=@%d", unit, f.active, f.startedAt.Unix()))
		}
		return strings.Join(blocks, "\n\n") + "\n", nil
	}
	return "", nil
}

func (f *fixture) Copy(_ context.Context, output io.Writer, name string, args ...string) error {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	_, err := io.WriteString(output, f.journal)
	return err
}

func (f *fixture) read(name string) string {
	f.t.Helper()
	contents, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(contents)
}

func (f *fixture) write(name, contents string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(contents), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(f.root, name))
	return err == nil
}

func (f *fixture) create(name, kind string, input Input) store.Application {
	f.t.Helper()
	a, err := f.Create(f.t.Context(), name, kind, input)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

const shopFolder = "srv/redlaunch/applications/shop"

func TestCreateService(t *testing.T) {
	f := newFixture(t)
	f.ignored = "ProtectProc=invisible"
	a := f.create("shop", TypeService, Input{Command: `bun run server.ts --title "100% $PORT"`, Runtime: "bun", Line: "1.5"})
	if a.Port != 20001 {
		t.Fatalf("port = %d", a.Port)
	}
	unit := f.read("etc/systemd/system/redlaunch-app-shop.service")
	for _, want := range []string{
		`ExecStart="/opt/redlaunch-native/runtimes/bun/1.5/current/bun" "run" "server.ts" "--title" "100%% 20001"` + "\n",
		"User=app-shop\n", "Environment=PORT=20001\n", "Environment=PATH=/opt/redlaunch-native/runtimes/bun/1.5/current:/usr/local/bin:",
		"EnvironmentFile=/srv/redlaunch/applications/shop/secrets.env\n", "ProtectSystem=strict\n", "NoNewPrivileges=yes\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "ProtectProc") {
		t.Error("the unit contains an option without effect")
	}
	if sandbox, _ := f.Sandbox(t.Context()); !slices.Equal(sandbox.Missing, []string{"ProtectProc"}) {
		t.Errorf("missing options = %q", sandbox.Missing)
	}
	if target, _ := os.Readlink(filepath.Join(f.root, "etc/systemd/system/redlaunch-app-shop.service.d", lxcOverride)); target != os.DevNull {
		t.Error("the LXC override is not masked")
	}
	if f.exists("etc/systemd/system/"+probeUnit) || f.exists("run/redlaunch-native-probe") {
		t.Error("the sandbox test left files behind")
	}
	for name, want := range map[string]string{"": "0:991", "/app": "991:991", "/data": "991:991", "/vars.env": "0:991", "/secrets.env": "0:991"} {
		if got := f.owners[shopFolder+name]; got != want {
			t.Errorf("owner of %q = %s", name, got)
		}
	}
	for name, want := range map[string]os.FileMode{"": 0o750, "/app": 0o750, "/data": 0o750, "/vars.env": 0o640, "/secrets.env": 0o640} {
		if info, err := os.Stat(filepath.Join(f.root, shopFolder+name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("mode of %q = %v, %v", name, info.Mode(), err)
		}
	}
	if slices.ContainsFunc(f.calls, func(call string) bool { return strings.Contains(call, "restart") }) {
		t.Error("the application was started without files")
	}
}

func TestCreateRejectsInvalidInput(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./shop"})
	if err := os.MkdirAll(filepath.Join(f.root, Directory, "kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, kind string
		input      Input
	}{
		{"", TypeService, Input{Command: "./x"}},
		{"../x", TypeService, Input{Command: "./x"}},
		{"a\nUser=root", TypeService, Input{Command: "./x"}},
		{"-x", TypeService, Input{Command: "./x"}},
		{"Shop", TypeService, Input{Command: "./x"}},
		{strings.Repeat("a", 29), TypeService, Input{Command: "./x"}},
		{"shop", TypeService, Input{Command: "./x"}},
		{"taken", TypeService, Input{Command: "./x"}},
		{"kept", TypeService, Input{Command: "./x"}},
		{"a", "job", Input{Command: "./x"}},
		{"a", TypeService, Input{}},
		{"a", TypeService, Input{Command: "../../other/app/x"}},
		{"a", TypeService, Input{Command: "./../secrets.env"}},
		{"a", TypeService, Input{Command: "bun server.ts"}},
		{"a", TypeService, Input{Command: "missing"}},
		{"a", TypeService, Input{Command: "./x", Runtime: "bun", Line: "1.4"}},
		{"a", TypeService, Input{Command: "./x", Runtime: "../..", Line: "x\nUser=root"}},
	} {
		var input *InputError
		if _, err := f.Create(t.Context(), test.name, test.kind, test.input); !errors.As(err, &input) {
			t.Errorf("%q %+v: %v", test.name, test.input, err)
		}
	}
	if list, err := f.List(t.Context()); err != nil || len(list) != 1 {
		t.Fatalf("applications = %+v, %v", list, err)
	}
}

func TestFailedCreationLeavesNothing(t *testing.T) {
	f := newFixture(t)
	f.create("other", TypeService, Input{Command: "perl x"})
	f.fail = func(call string) error {
		if call == "systemctl daemon-reload" && f.exists("etc/systemd/system/redlaunch-app-shop.service") {
			return errors.New("no")
		}
		return nil
	}
	if _, err := f.Create(t.Context(), "shop", TypeService, Input{Command: "./x"}); err == nil {
		t.Fatal("creation succeeded")
	}
	list, _ := f.List(t.Context())
	if len(list) != 1 || f.exists(shopFolder) || strings.Contains(f.read("etc/passwd"), "app-shop") || f.exists("etc/systemd/system/redlaunch-app-shop.service") {
		t.Fatalf("leftovers of a failed creation, applications = %+v", list)
	}
}

func TestSandboxWithoutBlockedOptions(t *testing.T) {
	f := newFixture(t)
	f.fail = func(call string) error {
		if call == "systemctl start "+probeUnit && strings.Contains(f.read("etc/systemd/system/"+probeUnit), "ProtectProc") {
			return errors.New("226/NAMESPACE")
		}
		return nil
	}
	sandbox, err := f.Sandbox(t.Context())
	if err != nil || !slices.Contains(sandbox.Options, "NoNewPrivileges=yes") || !slices.Contains(sandbox.Options, "ProtectSystem=strict") || !slices.Contains(sandbox.Missing, "ProtectProc") {
		t.Fatalf("sandbox = %+v, %v", sandbox, err)
	}
	f = newFixture(t)
	f.fail = func(call string) error {
		if call == "systemctl start "+probeUnit {
			return errors.New("226/NAMESPACE")
		}
		return nil
	}
	if _, err := f.Create(t.Context(), "shop", TypeService, Input{Command: "./x"}); err == nil {
		t.Fatal("an application was created without a sandbox")
	}
}

func TestEnvironment(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./x"})
	set := func(secret bool, original, key, value string) error {
		return f.SetVariable(t.Context(), "shop", secret, original, key, value)
	}
	if err := errors.Join(set(false, "", "MODE", "a b"), set(true, "", "TOKEN", "line 1\r\nline 2"), set(false, "MODE", "NODE_ENV", "$x")); err != nil {
		t.Fatal(err)
	}
	environment, err := f.Environment(t.Context(), "shop")
	if err != nil || !slices.Equal(environment.Variables, []envfile.Variable{{Name: "NODE_ENV", Value: "$x"}}) || !slices.Equal(environment.Secrets, []string{"TOKEN"}) {
		t.Fatalf("environment = %+v, %v", environment, err)
	}
	if got := f.read(shopFolder + "/secrets.env"); got != "TOKEN=\"line 1\nline 2\"\n" {
		t.Fatalf("secrets.env = %q", got)
	}
	if f.owners[shopFolder+"/secrets.env"] != "0:991" {
		t.Fatal("the application's group cannot read its secrets")
	}
	for _, invalid := range [][3]string{{"", "PORT", "1"}, {"", "1A", "1"}, {"", "A B", "1"}, {"", "A\nB", "1"}, {"", "TOKEN", "1"}, {"", "NODE_ENV", "1"}, {"", "A", "\x00"}, {"", "A", "\xff"}, {"", "A", strings.Repeat("x", maxEnvironmentSize)}} {
		var input *InputError
		if err := set(false, invalid[0], invalid[1], invalid[2]); !errors.As(err, &input) {
			t.Errorf("%.20q: %v", invalid, err)
		} else if strings.Contains(err.Error(), "line 1") {
			t.Error("an error contains a secret value")
		}
	}
	if err := f.DeleteVariable(t.Context(), "shop", true, "TOKEN"); err != nil || f.read(shopFolder+"/secrets.env") != "" {
		t.Fatalf("delete: %v", err)
	}
}

func TestRestartAndState(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "bun x", Runtime: "bun", Line: "1.5"})
	if err := f.Restart(t.Context(), "shop"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "systemctl enable --quiet redlaunch-app-shop.service") || !slices.Contains(f.calls, "systemctl restart redlaunch-app-shop.service") {
		t.Fatalf("calls = %q", f.calls)
	}
	overview, err := f.Get(t.Context(), "shop")
	if err != nil || overview.State != "running" || overview.NeedsRestart {
		t.Fatalf("overview = %+v, %v", overview, err)
	}
	f.startedAt = time.Now().Add(-time.Hour)
	if overview, _ := f.Get(t.Context(), "shop"); !overview.NeedsRestart {
		t.Fatal("a change after the start is not reported")
	}
	f.active = "failed"
	if err := f.Restart(t.Context(), "shop"); !errors.Is(err, ErrStopped) {
		t.Fatalf("restart = %v", err)
	}
	if err := f.Stop(t.Context(), "shop"); err != nil || f.calls[len(f.calls)-1] != "systemctl disable --now --quiet redlaunch-app-shop.service" {
		t.Fatalf("stop = %v, %q", err, f.calls[len(f.calls)-1])
	}
	if err := f.Restart(t.Context(), "../x"); !errors.Is(err, store.ErrApplicationNotFound) {
		t.Fatalf("unknown application: %v", err)
	}
}

func TestUpdate(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./old"})
	if err := f.Update(t.Context(), "shop", Input{Command: "./new"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.read("etc/systemd/system/redlaunch-app-shop.service"), "/shop/app/new") {
		t.Fatal("the unit was not changed")
	}
	if err := f.Update(t.Context(), "shop", Input{Command: "a | b"}); err == nil {
		t.Fatal("an invalid command was saved")
	}
	if overview, err := f.Get(t.Context(), "shop"); err != nil || overview.Command != "./new" {
		t.Fatalf("command = %q, %v", overview.Command, err)
	}
}

func TestStaticSites(t *testing.T) {
	f := newFixture(t)
	f.create("docs", TypeStatic, Input{Command: "ignored"})
	f.create("spa", TypeStatic, Input{Fallback: true})
	config := f.read(staticConfig[1:])
	for _, want := range []string{"http://:20001 {", "root * /srv/redlaunch/applications/docs/app\n", "http://:20002 {", "try_files {path} {path}/ /index.html"} {
		if !strings.Contains(config, want) {
			t.Errorf("configuration lacks %q", want)
		}
	}
	if strings.Count(config, "try_files") != 1 || !strings.Contains(f.read("etc/systemd/system/"+staticUnit), "User=redlaunch-static") {
		t.Error("unexpected static server configuration")
	}
	if f.calls[len(f.calls)-1] != "systemctl reload "+staticUnit {
		t.Errorf("last call = %q", f.calls[len(f.calls)-1])
	}
	// The static server's user is not in the application's group.
	if info, err := os.Stat(filepath.Join(f.root, Directory, "docs")); err != nil || info.Mode().Perm() != 0o751 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
	if err := errors.Join(f.Delete(t.Context(), "docs", true), f.Delete(t.Context(), "spa", true)); err != nil {
		t.Fatal(err)
	}
	if f.exists(staticConfig) || f.exists("etc/systemd/system/"+staticUnit) {
		t.Error("the static server was not removed with the last site")
	}
}

func TestDelete(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"shop", "blog"} {
		f.create(name, TypeService, Input{Command: "./x"})
		f.write(Directory+"/"+name+"/app/file", "x")
	}
	if err := f.Delete(t.Context(), "shop", true); err != nil {
		t.Fatal(err)
	}
	if f.exists(shopFolder) || f.exists("etc/systemd/system/redlaunch-app-shop.service") || f.exists("etc/systemd/system/redlaunch-app-shop.service.d") || strings.Contains(f.read("etc/passwd"), "app-shop") {
		t.Fatal("deletion left something behind")
	}
	if len(f.proxy.removed) != 1 {
		t.Fatal("the routes were not removed")
	}
	if err := f.Delete(t.Context(), "blog", false); err != nil {
		t.Fatal(err)
	}
	folder := Directory[1:] + "/blog"
	if info, err := os.Stat(filepath.Join(f.root, folder)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("kept directory: %v, %v", info, err)
	}
	for _, name := range []string{"", "/app", "/app/file", "/secrets.env"} {
		if f.owners[folder+name] != "0:0" {
			t.Errorf("kept %q belongs to %s", name, f.owners[folder+name])
		}
	}
}

func TestRecoverRestoresMissingParts(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./x"})
	f.write(shopFolder+"/vars.env", "A=1\n")
	if err := os.Remove(filepath.Join(f.root, "etc/systemd/system/redlaunch-app-shop.service")); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := f.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !f.exists("etc/systemd/system/redlaunch-app-shop.service") || f.read(shopFolder+"/vars.env") != "A=1\n" {
		t.Fatal("the unit was not restored, or the environment was replaced")
	}
	if strings.Join(f.calls, ",") != "systemctl daemon-reload" {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestRedactedLogs(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./x"})
	for name, value := range map[string]string{"TOKEN": "topsecret", "LONGER": "topsecret-2", "KEY": "first line\nsecond line", "DATABASE_URL": "postgresql://shop:hunter22@127.0.0.1/shop", "SHORT": "yes"} {
		if err := f.SetVariable(t.Context(), "shop", true, "", name, value); err != nil {
			t.Fatal(err)
		}
	}
	f.journal = "a topsecret b topsecret-2\nsecond line\npassword hunter22, yes\npostgresql://shop:hunter22@127.0.0.1/shop\n"
	lines, err := f.RedactedLogs(t.Context(), "shop")
	if want := "a [secret] b [secret]|[secret]|password [secret], yes|[secret]"; err != nil || strings.Join(lines, "|") != want {
		t.Fatalf("lines = %q, %v", lines, err)
	}
}

func TestLogs(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./x"})
	f.journal = "2026-12-28T10:00:00+00:00 x[1]: \x1b[31mred\x1b[0m\ttab\x07 \xff\n<b>\n"
	lines, err := f.Logs(t.Context(), "shop")
	if err != nil || !slices.Equal(lines, []string{"2026-12-28T10:00:00+00:00 x[1]: red\ttab \ufffd", "<b>"}) {
		t.Fatalf("lines = %q, %v", lines, err)
	}
	if call := f.calls[len(f.calls)-1]; !strings.Contains(call, "--unit=redlaunch-app-shop.service") || !strings.Contains(call, "--since=@") {
		t.Fatalf("call = %q", call)
	}
	f.journal = "cut\n" + strings.Repeat("x", maxLogView-10) + "\nlast line\n"
	if lines, err := f.Logs(t.Context(), "shop"); err != nil || len(lines) != 1 || lines[0] != "last line" {
		t.Fatalf("long journal: %d lines, %v", len(lines), err)
	}
	var output strings.Builder
	if err := f.WriteLogs(t.Context(), "shop", &output); err != nil || output.String() != f.journal {
		t.Fatalf("download: %v", err)
	}
	if _, err := f.Logs(t.Context(), "../x"); !errors.Is(err, store.ErrApplicationNotFound) {
		t.Fatalf("unknown application: %v", err)
	}
}
