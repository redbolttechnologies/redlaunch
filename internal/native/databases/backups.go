package databases

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/backupfile"
	"redlaunch/internal/dbengine"
	"redlaunch/internal/native/install"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
)

const (
	// BackupCommand is the panel command that the backup units run.
	BackupCommand = "backup-run"

	backupUnit = "redlaunch-native-backup@"
	// scheduledWait lets backups that are due at the same time run one after
	// another.
	scheduledWait = 45 * time.Minute

	statusSuccessful = "successful"
	statusFailed     = "failed"
)

const backupService = `[Unit]
Description=Redlaunch Native backup of database %i
After=postgresql.service mariadb.service mysql.service

[Service]
Type=oneshot
ExecStart=` + install.BinaryDirectory + "/" + install.BinaryName + " " + BackupCommand + ` --database %i
EnvironmentFile=-/etc/redlaunch-native.env
TimeoutStartSec=75min
`

// Backup is a file with one database.
type Backup struct {
	FileName  string
	CreatedAt time.Time
	SizeBytes int64
}

// KeptBackups are the backups of a database that does not exist anymore.
type KeptBackups struct {
	Engine   Engine
	Database string
	Backups  []Backup
}

// Backups returns the backups of a database, the newest first. The database does
// not need to exist anymore.
func (s *Service) Backups(provider, database string) ([]Backup, error) {
	directory, err := s.backupDirectory(provider, database)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the backups: %w", err)
	}
	var backups []Backup
	for _, entry := range entries {
		name, err := application.ValidateBackupFileName(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		backups = append(backups, Backup{FileName: name, CreatedAt: backupTime(name, info.ModTime()), SizeBytes: info.Size()})
	}
	slices.SortFunc(backups, func(a, b Backup) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return backups, nil
}

// backupTime reads the time from a file name, because copying a file can change
// its modification time.
func backupTime(name string, fallback time.Time) time.Time {
	const layout = "backup-20060102-150405.000000000Z"
	if len(name) < len(layout) {
		return fallback
	}
	at, err := time.Parse(layout, name[:len(layout)])
	if err != nil {
		return fallback
	}
	return at
}

// Kept returns the backups of deleted databases.
func (s *Service) Kept(ctx context.Context) ([]KeptBackups, error) {
	databases, err := s.config.Store.Databases(ctx)
	if err != nil {
		return nil, err
	}
	var result []KeptBackups
	for _, engine := range Engines {
		entries, err := os.ReadDir(filepath.Join(s.backupRoot(), engine.ID))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("list the backups: %w", err)
		}
		for _, entry := range entries {
			exists := slices.ContainsFunc(databases, func(d application.ManagedDatabase) bool {
				return d.Provider == engine.ID && d.Name == entry.Name()
			})
			if exists || !entry.IsDir() || validateName(entry.Name()) != nil {
				continue
			}
			backups, err := s.Backups(engine.ID, entry.Name())
			if err != nil {
				return nil, err
			}
			if len(backups) > 0 {
				result = append(result, KeptBackups{Engine: engine, Database: entry.Name(), Backups: backups})
			}
		}
	}
	return result, nil
}

// OpenBackup opens a backup for a download. The caller closes the file.
func (s *Service) OpenBackup(provider, database, fileName string) (*os.File, error) {
	path, err := s.backupPath(provider, database, fileName)
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// DeleteBackup deletes a backup file.
func (s *Service) DeleteBackup(ctx context.Context, provider, database, fileName string) error {
	release, err := s.lock(ctx, provider, lockWait)
	if err != nil {
		return err
	}
	defer release()
	path, err := s.backupPath(provider, database, fileName)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("delete the backup: %w", err)
	}
	return backupfile.SyncDirectory(filepath.Dir(path))
}

func (s *Service) backupDirectory(provider, database string) (string, error) {
	engine, err := Find(provider)
	if err != nil {
		return "", err
	}
	if err := validateName(database); err != nil {
		return "", application.ErrManagedDatabaseNotFound
	}
	return filepath.Join(s.backupRoot(), engine.ID, database), nil
}

func (s *Service) backupPath(provider, database, fileName string) (string, error) {
	directory, err := s.backupDirectory(provider, database)
	if err != nil {
		return "", err
	}
	path, err := backupfile.Path(directory, fileName)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", application.ErrBackupNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read the backup: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", application.ErrBackupNotFound
	}
	return path, nil
}

// StartBackup backs up a database in the background.
func (s *Service) StartBackup(ctx context.Context, name string) error {
	database, engine, record, err := s.target(ctx, name)
	if err != nil {
		return err
	}
	return s.start(s.background, "Backing up "+name, engine, backupfile.Timeout, asIs, []job.Step{
		{Label: "Write the backup", Run: func(ctx context.Context) error { return s.backUp(ctx, database, engine, record) }},
	})
}

// StartRestore replaces the contents of a database with one of its backups.
func (s *Service) StartRestore(ctx context.Context, name, fileName string) error {
	database, engine, record, err := s.target(ctx, name)
	if err != nil {
		return err
	}
	path, err := s.backupPath(engine.ID, database.Name, fileName)
	if err != nil {
		return err
	}
	// A restore of MariaDB or MySQL cannot be rolled back, so it does not stop
	// with the panel.
	return s.start(context.WithoutCancel(ctx), "Restoring "+name, engine, backupfile.Timeout, asIs, []job.Step{
		{Label: "Check the backup", Run: func(context.Context) error { return backupfile.ValidatePlainSQL(path) }},
		{Label: "Restore the database", Run: func(ctx context.Context) error { return s.restore(ctx, database, engine, record, path) }},
	})
}

func asIs(run func(context.Context) error) func(context.Context) error { return run }

// target returns a database whose engine runs.
func (s *Service) target(ctx context.Context, name string) (application.ManagedDatabase, Engine, store.DatabaseEngine, error) {
	database, err := s.config.Store.Database(ctx, name)
	if err != nil {
		return database, Engine{}, store.DatabaseEngine{}, err
	}
	engine, record, err := s.installed(ctx, database.Provider)
	if err == nil && !s.running(ctx, engine, record.Major) {
		err = ErrNotRunning
	}
	return database, engine, record, err
}

// RunScheduled makes the scheduled backup of a database and removes its expired
// ones. It runs in a process of its own.
func (s *Service) RunScheduled(ctx context.Context, id int64) error {
	database, err := s.config.Store.DatabaseByID(ctx, id)
	if err != nil {
		return err
	}
	schedules, err := s.config.Store.BackupSchedules(ctx)
	if err != nil {
		return err
	}
	schedule := schedules[id]
	if !schedule.Enabled {
		return application.ErrBackupScheduleDisabled
	}
	release, err := s.lock(ctx, database.Provider, scheduledWait)
	if err != nil {
		return errors.Join(err, s.recordFailure(id))
	}
	defer release()
	// The database can be deleted while another backup is running.
	database, engine, record, err := s.target(ctx, database.Name)
	if err != nil {
		if errors.Is(err, application.ErrManagedDatabaseNotFound) {
			return err
		}
		return errors.Join(err, s.recordFailure(id))
	}
	ctx, cancel := backupfile.WithDeadline(ctx)
	defer cancel()
	if err := s.backUp(ctx, database, engine, record); err != nil {
		return err
	}
	return s.removeExpired(database, schedule.RetentionDays)
}

func (s *Service) recordFailure(id int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.config.Store.SaveBackupResult(ctx, id, time.Now(), statusFailed, 0)
}

func (s *Service) backUp(ctx context.Context, database application.ManagedDatabase, engine Engine, record store.DatabaseEngine) error {
	size, err := s.writeBackup(ctx, database, engine, record)
	if err != nil {
		return errors.Join(fmt.Errorf("back up %s: %w", database.Name, err), s.recordFailure(database.ID))
	}
	return s.config.Store.SaveBackupResult(ctx, database.ID, time.Now(), statusSuccessful, size)
}

func (s *Service) writeBackup(ctx context.Context, database application.ManagedDatabase, engine Engine, record store.DatabaseEngine) (int64, error) {
	directory, err := s.backupDirectory(engine.ID, database.Name)
	if err != nil {
		return 0, err
	}
	for _, path := range []string{s.backupRoot(), filepath.Dir(directory), directory} {
		if err := backupfile.EnsureDirectory(path); err != nil {
			return 0, err
		}
	}
	now := time.Now()
	if err := backupfile.RemoveAbandoned(directory, now); err != nil {
		return 0, err
	}
	file, err := os.CreateTemp(directory, backupfile.TemporaryPattern)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	command := system.Command{Name: "runuser", Args: []string{"-u", "postgres", "--", postgresTool(record.Major, "pg_dump"),
		"--no-password", "--clean", "--if-exists", "--dbname=" + database.Name}}
	if engine.flavor != "" {
		_, dump, _ := engine.flavor.Tools()
		command = system.Command{Name: dump, Args: append(mysqlArguments(), "--single-transaction", "--routines", "--events", "--triggers")}
		if engine.flavor == dbengine.MySQLFlavorMySQL {
			// Transaction IDs belong to the server, which refuses to restore them.
			command.Args = append(command.Args, "--set-gtid-purged=OFF")
		}
		command.Args = append(command.Args, "--databases", "--", database.Name)
	}
	command.Output = file
	dumpErr := s.config.Runner.Execute(ctx, command)
	if err := errors.Join(dumpErr, file.Sync(), file.Close()); err != nil {
		return 0, err
	}
	info, err := os.Stat(file.Name())
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 {
		return 0, errors.New("the backup is empty")
	}
	_, _, err = backupfile.Commit(file.Name(), directory, now)
	return info.Size(), err
}

func (s *Service) restore(ctx context.Context, database application.ManagedDatabase, engine Engine, record store.DatabaseEngine, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open the backup: %w", err)
	}
	defer file.Close()
	command := s.adminCommand(engine, record.Major, "--single-transaction", "--dbname="+database.Name)
	if engine.flavor != "" {
		// Backup files contain values that applications stored. The client must
		// not take them for its own commands.
		_, hardening, _ := engine.flavor.Workspace()
		command = s.adminCommand(engine, record.Major, "--binary-mode", hardening)
	}
	command.Input = file
	return wrap("restore "+database.Name, s.config.Runner.Execute(ctx, command))
}

// removeExpired is called after a successful backup, so at least one backup is
// always left.
func (s *Service) removeExpired(database application.ManagedDatabase, days int) error {
	backups, err := s.Backups(database.Provider, database.Name)
	if err != nil || days < 1 {
		return err
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	for _, backup := range backups {
		if !backup.CreatedAt.Before(cutoff) {
			continue
		}
		path, err := s.backupPath(database.Provider, database.Name, backup.FileName)
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil {
			return fmt.Errorf("remove an expired backup: %w", err)
		}
	}
	return nil
}

// Schedules returns the backup schedules and last results by database ID.
func (s *Service) Schedules(ctx context.Context) (map[int64]application.BackupSchedule, error) {
	return s.config.Store.BackupSchedules(ctx)
}

// DefaultSchedule is suggested for a database without a schedule.
func DefaultSchedule() application.BackupSchedule {
	return application.BackupSchedule{ScheduleType: application.BackupScheduleDaily, Hour: application.BackupDefaultHour,
		Minute: application.BackupDefaultMinute, RetentionDays: application.BackupDefaultRetention}
}

// SaveSchedule changes when a database is backed up.
func (s *Service) SaveSchedule(ctx context.Context, name string, input application.BackupScheduleInput) error {
	s.admin.Lock()
	defer s.admin.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminTimeout)
	defer cancel()
	database, err := s.config.Store.Database(ctx, name)
	if err != nil {
		return err
	}
	schedules, err := s.config.Store.BackupSchedules(ctx)
	if err != nil {
		return err
	}
	schedule, exists := schedules[database.ID]
	if !exists {
		schedule = DefaultSchedule()
	}
	schedule.ServiceID, schedule.Enabled = database.ID, input.Enabled
	if input.Enabled {
		if input, err = application.ValidateBackupScheduleInput(input); err != nil {
			return err
		}
		schedule.ScheduleType, schedule.Hour, schedule.Minute = input.ScheduleType, input.Hour, input.Minute
		schedule.Weekday, schedule.RetentionDays = input.Weekday, input.RetentionDays
		if err := s.writeTimer(ctx, schedule); err != nil {
			return err
		}
	} else if err := s.removeTimer(ctx, database.ID); err != nil {
		return err
	}
	if err := s.config.Store.SaveBackupSchedule(ctx, schedule); err != nil {
		return errors.Join(err, s.restoreTimer(ctx, database.ID))
	}
	return nil
}

func timerName(id int64) string { return backupUnit + strconv.FormatInt(id, 10) + ".timer" }

const unitDirectory = "/etc/systemd/system"

func (s *Service) writeTimer(ctx context.Context, schedule application.BackupSchedule) error {
	timer := "[Unit]\nDescription=Redlaunch Native backup schedule of database %i\n\n[Timer]\nOnCalendar=" + backupfile.Calendar(schedule) +
		"\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"
	name := timerName(schedule.ServiceID)
	for unit, contents := range map[string]string{backupUnit + ".service": backupService, name: timer} {
		if err := system.WriteFile(s.path(filepath.Join(unitDirectory, unit)), contents, 0o644); err != nil {
			return fmt.Errorf("schedule the backup: %w", err)
		}
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", name}, {"restart", name}} {
		if _, err := s.config.Runner.Run(ctx, "systemctl", args...); err != nil {
			return fmt.Errorf("schedule the backup: %w", err)
		}
	}
	return nil
}

func (s *Service) removeTimer(ctx context.Context, id int64) error {
	path := s.path(filepath.Join(unitDirectory, timerName(id)))
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := s.config.Runner.Run(ctx, "systemctl", "disable", "--now", timerName(id)); err != nil {
		return fmt.Errorf("stop the backup schedule: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("stop the backup schedule: %w", err)
	}
	_, err := s.config.Runner.Run(ctx, "systemctl", "daemon-reload")
	return wrap("stop the backup schedule", err)
}

// restoreTimer makes the timer match the saved schedule again.
func (s *Service) restoreTimer(ctx context.Context, id int64) error {
	schedules, err := s.config.Store.BackupSchedules(ctx)
	if err != nil {
		return err
	}
	if schedule := schedules[id]; schedule.Enabled {
		return s.writeTimer(ctx, schedule)
	}
	return s.removeTimer(ctx, id)
}

// Recover makes the timers match the saved schedules, for example after an
// update of the panel or an interrupted change.
func (s *Service) Recover(ctx context.Context) error {
	s.admin.Lock()
	defer s.admin.Unlock()
	schedules, err := s.config.Store.BackupSchedules(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, schedule := range schedules {
		if schedule.Enabled {
			failures = append(failures, s.writeTimer(ctx, schedule))
		}
	}
	timers, err := filepath.Glob(s.path(filepath.Join(unitDirectory, backupUnit+"*.timer")))
	failures = append(failures, err)
	for _, path := range timers {
		number := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), backupUnit), ".timer")
		id, err := strconv.ParseInt(number, 10, 64)
		if err == nil && !schedules[id].Enabled {
			failures = append(failures, s.removeTimer(ctx, id))
		}
	}
	return errors.Join(failures...)
}
