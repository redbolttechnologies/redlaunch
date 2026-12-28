package databases

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/dbengine"
)

func (f *fixture) backupFile(provider, database, name, contents string) string {
	f.t.Helper()
	path := filepath.Join(f.backupRoot(), provider, database, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(contents), 0o600)); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func TestBackupAndRestore(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.create("postgres", "shop", "owner")
	if err := f.finish(f.StartBackup(t.Context(), "shop")); err != nil {
		t.Fatal(err)
	}
	backups, err := f.Backups("postgres", "shop")
	if err != nil || len(backups) != 1 || backups[0].SizeBytes != 7 {
		t.Fatalf("backups %+v, %v", backups, err)
	}
	info, err := os.Stat(filepath.Join(f.backupRoot(), "postgres", "shop", backups[0].FileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", info.Mode(), err)
	}
	f.calls = nil
	if err := f.finish(f.StartRestore(t.Context(), "shop", backups[0].FileName)); err != nil {
		t.Fatal(err)
	}
	if last := f.calls[len(f.calls)-1]; last.input != "-- dump" || !strings.Contains(last.line(), "--single-transaction --dbname=shop") {
		t.Errorf("restore %q with %q", last.line(), last.input)
	}
	for _, name := range []string{"backup-missing.sql", "../../panel.db", "backup-20260101-000000.000000000Z-x/../../y.sql", ""} {
		if err := f.StartRestore(t.Context(), "shop", name); err == nil {
			t.Errorf("restored %q", name)
		}
	}
	f.respond = func(line, _ string) (string, error) {
		if strings.Contains(line, "pg_dump") {
			return "", errors.New("no space left")
		}
		return "", nil
	}
	if err := f.finish(f.StartBackup(t.Context(), "shop")); err == nil {
		t.Error("a failed backup succeeded")
	}
	database, _ := f.Database(t.Context(), "shop")
	schedules, _ := f.Schedules(t.Context())
	if backups, _ := f.Backups("postgres", "shop"); len(backups) != 1 || schedules[database.ID].LastBackupStatus != "failed" {
		t.Errorf("%d backups, result %+v", len(backups), schedules[database.ID])
	}
}

func TestBackupsRefuseLinks(t *testing.T) {
	f := newFixture(t)
	const name = "backup-20260101-000000.000000000Z-abc.sql"
	path := f.backupFile("postgres", "shop", "other", "")
	if err := os.Symlink("/etc/passwd", filepath.Join(filepath.Dir(path), name)); err != nil {
		t.Fatal(err)
	}
	if backups, err := f.Backups("postgres", "shop"); err != nil || len(backups) != 0 {
		t.Errorf("backups %+v, %v", backups, err)
	}
	if file, err := f.OpenBackup("postgres", "shop", name); err == nil {
		_ = file.Close()
		t.Error("a link was opened")
	}
	for _, database := range []string{"..", "../postgres", "", "shop/x"} {
		if _, err := f.OpenBackup("postgres", database, name); !errors.Is(err, application.ErrManagedDatabaseNotFound) {
			t.Errorf("database %q: %v", database, err)
		}
	}
	if _, err := f.OpenBackup("..", "shop", name); err == nil {
		t.Error("an unknown engine was accepted")
	}
}

func TestKeptBackups(t *testing.T) {
	f := newFixture(t)
	f.install("mariadb", "11.8")
	f.create("mariadb", "shop", "owner")
	const name = "backup-20260101-000000.000000000Z-abc.sql"
	path := f.backupFile("mariadb", "shop", name, "-- dump")
	if kept, err := f.Kept(t.Context()); err != nil || len(kept) != 0 {
		t.Errorf("kept %+v, %v", kept, err)
	}
	if err := f.Delete(t.Context(), "shop"); err != nil {
		t.Fatal(err)
	}
	kept, err := f.Kept(t.Context())
	if err != nil || len(kept) != 1 || kept[0].Database != "shop" || kept[0].Backups[0].CreatedAt.Year() != 2026 {
		t.Fatalf("kept %+v, %v", kept, err)
	}
	if err := f.DeleteBackup(t.Context(), "mariadb", "shop", name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("the backup still exists")
	}
}

func TestSchedule(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.create("postgres", "shop", "owner")
	timer, service := "/etc/systemd/system/redlaunch-native-backup@1.timer", "/etc/systemd/system/redlaunch-native-backup@.service"
	input := application.BackupScheduleInput{Enabled: true, ScheduleType: "daily", Hour: 24, Minute: 30, RetentionDays: 2}
	if err := f.SaveSchedule(t.Context(), "shop", input); !errors.Is(err, application.ErrBackupHourInvalid) || f.read(timer) != "" {
		t.Errorf("invalid hour: %v", err)
	}
	input.Hour = 3
	if err := f.SaveSchedule(t.Context(), "shop", input); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.read(timer), "OnCalendar=*-*-* 03:30:00") || !strings.Contains(f.read(service), "redlaunch-native backup-run --database %i") {
		t.Errorf("timer %q, service %q", f.read(timer), f.read(service))
	}
	old := f.backupFile("postgres", "shop", "backup-20200101-000000.000000000Z-abc.sql", "-- old")
	if err := f.RunScheduled(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Error("the expired backup still exists")
	}
	if backups, _ := f.Backups("postgres", "shop"); len(backups) != 1 {
		t.Errorf("%d backups", len(backups))
	}
	// A failed backup must not be the reason to delete the last good one.
	old = f.backupFile("postgres", "shop", "backup-20200101-000000.000000000Z-abc.sql", "-- old")
	f.stopped = true
	if err := f.RunScheduled(t.Context(), 1); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopped engine: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Error(err)
	}
	f.stopped = false

	// Recovery replaces what is missing and removes what is unknown.
	unknown := "/etc/systemd/system/redlaunch-native-backup@9.timer"
	if err := os.Remove(filepath.Join(f.root, timer)); err != nil {
		t.Fatal(err)
	}
	f.write(unknown, "")
	if err := f.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.read(timer) == "" {
		t.Error("the timer is missing")
	}
	if _, err := os.Stat(filepath.Join(f.root, unknown)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the unknown timer still exists")
	}
	if err := f.SaveSchedule(t.Context(), "shop", application.BackupScheduleInput{}); err != nil {
		t.Fatal(err)
	}
	if err := f.RunScheduled(t.Context(), 1); !errors.Is(err, application.ErrBackupScheduleDisabled) || f.read(timer) != "" {
		t.Errorf("disabled schedule: %v", err)
	}
}

func TestOperationsExcludeEachOther(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.create("postgres", "shop", "owner")
	// A scheduled backup runs in another process.
	file, err := os.OpenFile(filepath.Join(f.backupRoot(), ".postgres.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lock(t.Context(), "postgres", 0); !errors.Is(err, ErrBusy) {
		t.Errorf("busy engine: %v", err)
	}
	release, err := f.lock(t.Context(), "mariadb", 0)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestWorkspace(t *testing.T) {
	f := newFixture(t)
	f.install("postgres", "18")
	f.install("mariadb", "11.8")
	f.create("postgres", "shop", "owner")
	f.create("mariadb", "wiki", "writer")
	f.respond = func(line, input string) (string, error) {
		if strings.Contains(line, clientUser) && strings.Contains(input, "secret text") {
			return "value\nx", nil
		}
		return "", nil
	}
	for database, wants := range map[string][]string{
		"shop": {"-u redlaunch-sql -- /usr/lib/postgresql/18/bin/psql", "--username=owner --dbname=shop", `--command=\restrict `},
		"wiki": {"-u redlaunch-sql -- mariadb", "--database=wiki", "--local-infile=0"},
	} {
		f.calls = nil
		result, err := f.Query(t.Context(), database, "SELECT 'secret text'")
		if err != nil || len(result.Rows) != 1 || result.Rows[0][0] != "x" {
			t.Fatalf("%s: %+v, %v", database, result, err)
		}
		if database == "wiki" && !f.sent("DROP USER") {
			t.Error("the temporary account was not removed")
		}
		for _, made := range f.calls {
			if strings.Contains(made.line(), "secret text") {
				t.Errorf("other users can see the statement: %s", made.line())
			}
			if made.input != "SELECT 'secret text'" {
				continue
			}
			for _, want := range wants {
				if !strings.Contains(made.line(), want) {
					t.Errorf("%q lacks %q", made.line(), want)
				}
			}
			for _, value := range made.Env {
				if password, found := strings.CutPrefix(value, "MYSQL_PWD="); found && strings.Contains(made.line(), password) {
					t.Error("other users can see the password")
				}
			}
		}
	}
	if _, err := f.Query(t.Context(), "shop", `\! id`); err == nil {
		t.Error("a client command was accepted")
	}
	f.respond = func(line, _ string) (string, error) {
		if strings.Contains(line, clientUser) {
			return "", errors.New("detail with data")
		}
		return "", nil
	}
	if _, err := f.Query(t.Context(), "shop", "SELECT 1"); !errors.Is(err, dbengine.ErrQueryFailed) || strings.Contains(err.Error(), "detail") {
		t.Errorf("failed query: %v", err)
	}
	if err := f.Import(t.Context(), "shop", strings.NewReader("SELECT 1;")); !errors.Is(err, ErrImportFailed) || strings.Contains(err.Error(), "detail") {
		t.Errorf("failed import: %v", err)
	}
	if err := f.Import(t.Context(), "shop", strings.NewReader("")); err == nil {
		t.Error("an empty dump was accepted")
	}
}

func TestMySQL(t *testing.T) {
	f := newFixture(t)
	f.config.Architecture = "amd64"
	f.policy = strings.ReplaceAll(strings.ReplaceAll(policy, "deb.mariadb.org", "repo.mysql.com"), "mariadb", "mysql")
	f.install("mysql", "9.7")
	if f.ran("update-alternatives --install /etc/mysql/my.cnf my.cnf /etc/mysql/redlaunch.cnf") > f.ran("install -y") {
		t.Error("the package was installed before its option file was selected")
	}
	f.create("mysql", "shop", "owner")
	if err := f.finish(f.StartBackup(t.Context(), "shop")); err != nil {
		t.Fatal(err)
	}
	if last := f.calls[len(f.calls)-1].line(); !strings.HasPrefix(last, "mysqldump ") || !strings.HasSuffix(last, " --set-gtid-purged=OFF --databases -- shop") {
		t.Errorf("command %q", last)
	}
}
