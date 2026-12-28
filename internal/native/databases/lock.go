package databases

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockWait is how long a request waits for a backup or another long operation.
const lockWait = 5 * time.Second

func (s *Service) backupRoot() string { return filepath.Join(s.config.StateDirectory, "backups") }

// lock reserves an engine for one long operation. Scheduled backups run in a
// process of their own, so the lock is a file.
func (s *Service) lock(ctx context.Context, provider string, wait time.Duration) (release func(), err error) {
	if err := os.MkdirAll(s.backupRoot(), 0o700); err != nil {
		return nil, wrap("lock the database engine", err)
	}
	file, err := os.OpenFile(filepath.Join(s.backupRoot(), "."+provider+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, wrap("lock the database engine", err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Closing the file ends the lock.
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(wrap("lock the database engine", err), file.Close())
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
