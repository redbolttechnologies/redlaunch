// Package backupfile stores database backups as files and describes their
// schedules to systemd.
package backupfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
)

// DirectoryMode is the mode of every backup directory.
const DirectoryMode os.FileMode = 0o700

// TemporaryPattern names unfinished backups for os.CreateTemp.
const TemporaryPattern = ".redlaunch-backup-*.sql"

const temporaryRetention = 24 * time.Hour

// Timeout bounds every lease-holding backup operation below the
// lease window so a live owner can never still be running when its lease
// expires. Web jobs carry a shorter 15-minute tracked-job deadline; this cap
// exists for direct service callers and the backup-run CLI, which otherwise
// pass an unbounded signal context. The generated systemd unit kills overruns
// at the same boundary. Lease expiry then only handles true process death,
// never a still-running owner.
const Timeout = 25 * time.Minute

// Calendar returns a schedule as a systemd OnCalendar expression.
func Calendar(schedule application.BackupSchedule) string {
	switch schedule.ScheduleType {
	case application.BackupScheduleHourly:
		return fmt.Sprintf("*-*-* *:%02d:00", schedule.Minute)
	case application.BackupScheduleWeekly:
		return fmt.Sprintf("%s *-*-* %02d:%02d:00", systemdWeekday(schedule.Weekday), schedule.Hour, schedule.Minute)
	default:
		return fmt.Sprintf("*-*-* %02d:%02d:00", schedule.Hour, schedule.Minute)
	}
}

func systemdWeekday(value string) string {
	switch strings.ToLower(value) {
	case "monday":
		return "Mon"
	case "tuesday":
		return "Tue"
	case "wednesday":
		return "Wed"
	case "thursday":
		return "Thu"
	case "friday":
		return "Fri"
	case "saturday":
		return "Sat"
	case "sunday":
		return "Sun"
	default:
		return "Mon"
	}
}

// QuoteUnitArgument quotes one literal argument of a systemd ExecStart line.
func QuoteUnitArgument(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, character := range value {
		switch character {
		case '\\', '"':
			builder.WriteByte('\\')
			builder.WriteRune(character)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		case '%':
			// Percent specifiers are expanded by systemd in ExecStart. Escape
			// them so configured paths remain literal arguments.
			builder.WriteString(`%%`)
		default:
			builder.WriteRune(character)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}

// EnsureDirectory creates a private directory and refuses a symbolic link.
func EnsureDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, DirectoryMode); err != nil {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("backup path must be a directory")
	}
	if err := os.Chmod(path, DirectoryMode); err != nil {
		return err
	}
	return nil
}

// Path returns the path of a backup file inside its directory.
func Path(directory, fileName string) (string, error) {
	fileName, err := application.ValidateBackupFileName(fileName)
	if err != nil {
		return "", err
	}
	path := filepath.Join(directory, fileName)
	relative, err := filepath.Rel(directory, path)
	if err != nil || relative != fileName || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("backup file is outside the backup directory")
	}
	return path, nil
}

// ValidatePlainSQL establishes the supported restore format contract:
// only plain-text SQL dumps produced by pg_dump may be restored through the
// single-transaction psql path. Custom/tar/directory archives start with the
// PGDMP magic or binary framing and are rejected before any database work.
func ValidatePlainSQL(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("inspect backup file: %w", err)
	}
	defer file.Close()
	header := make([]byte, 512)
	n, err := file.Read(header)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("inspect backup file: %w", err)
	}
	header = header[:n]
	if bytes.HasPrefix(header, []byte("PGDMP")) {
		return application.ErrBackupFormatUnsupported
	}
	if bytes.IndexByte(header, 0) >= 0 {
		return application.ErrBackupFormatUnsupported
	}
	return nil
}

func temporaryPath(directory, fileName string) (string, error) {
	if fileName == "" || filepath.Base(fileName) != fileName || strings.ContainsAny(fileName, `/\\`) {
		return "", errors.New("temporary backup file is outside the backup directory")
	}
	path := filepath.Join(directory, fileName)
	relative, err := filepath.Rel(directory, path)
	if err != nil || relative != fileName || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("temporary backup file is outside the backup directory")
	}
	return path, nil
}

// Commit gives a completed temporary file its final name and returns it with its
// path.
func Commit(temporary, directory string, at time.Time) (string, string, error) {
	base := "backup-" + at.UTC().Format("20060102-150405.000000000Z")
	for index := 0; index < 1000; index++ {
		fileName := base + ".sql"
		if index > 0 {
			fileName = base + "-" + strconv.Itoa(index) + ".sql"
		}
		path, err := Path(directory, fileName)
		if err != nil {
			return "", "", err
		}
		// Hard-linking the completed temporary file reserves the final name
		// atomically and never overwrites a concurrent backup.
		if err := os.Link(temporary, path); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", err
		}
		if err := os.Remove(temporary); err != nil {
			_ = os.Remove(path)
			return "", "", err
		}
		if err := SyncDirectory(directory); err != nil {
			cleanupErr := os.Remove(path)
			if cleanupErr == nil {
				cleanupErr = SyncDirectory(directory)
			}
			if cleanupErr != nil {
				return "", "", errors.Join(err, fmt.Errorf("remove unpublished backup file: %w", cleanupErr))
			}
			return "", "", err
		}
		return fileName, path, nil
	}
	return "", "", errors.New("could not allocate a unique backup file name")
}

// RemoveAbandoned deletes old temporary files of interrupted backups.
func RemoveAbandoned(directory string, now time.Time) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	removed := false
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".redlaunch-backup-") || !strings.HasSuffix(name, ".sql") {
			continue
		}
		path, err := temporaryPath(directory, name)
		if err != nil {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) <= temporaryRetention {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		return SyncDirectory(directory)
	}
	return nil
}

// Sync flushes a file to disk.
func Sync(path string) error {
	file, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// WithDeadline caps a lease-holding operation below the lease
// window. Callers with an earlier deadline (such as the 15-minute web tracked
// jobs) keep their own shorter bound; unbounded callers such as backup-run
// and direct service uses gain the 25-minute cap. The returned cancel must be
// deferred by the caller.
func WithDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= Timeout {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, Timeout)
}

// SyncDirectory flushes a directory's entries to disk.
func SyncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
