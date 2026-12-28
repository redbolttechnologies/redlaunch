package apps

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type linuxUser struct{ uid, gid int }

func (s *Service) findUser(name string) (linuxUser, bool, error) {
	contents, err := os.ReadFile(s.path("/etc/passwd"))
	if err != nil {
		return linuxUser{}, false, fmt.Errorf("read the users: %w", err)
	}
	for line := range strings.Lines(string(contents)) {
		fields := strings.Split(line, ":")
		if len(fields) != 7 || fields[0] != name {
			continue
		}
		uid, uidErr := strconv.Atoi(fields[2])
		gid, gidErr := strconv.Atoi(fields[3])
		if err := errors.Join(uidErr, gidErr); err != nil || uid == 0 || gid == 0 {
			return linuxUser{}, false, fmt.Errorf("the user %s is not usable", name)
		}
		return linuxUser{uid, gid}, true, nil
	}
	return linuxUser{}, false, nil
}

func (s *Service) ensureUser(ctx context.Context, name, home, shell string) (linuxUser, error) {
	user, found, err := s.findUser(name)
	if err != nil || found {
		return user, err
	}
	// The password "*" matches nothing. Unlike a locked account, the user can
	// still sign in with an SSH key.
	if _, err := s.config.Runner.Run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", home,
		"--shell", shell, "--password", "*", "--comment", "Redlaunch application", name); err != nil {
		return linuxUser{}, fmt.Errorf("create the user %s: %w", name, err)
	}
	user, found, err = s.findUser(name)
	if err == nil && !found {
		err = fmt.Errorf("the user %s was not created", name)
	}
	return user, err
}

func (s *Service) removeUser(ctx context.Context, name string) error {
	user, found, err := s.findUser(name)
	if err != nil || !found {
		return err
	}
	// Ignore the result: it is an error when no process is left. SSH sessions
	// and their programs are not part of the application's service.
	_, _ = s.config.Runner.Run(ctx, "pkill", "-KILL", "-u", strconv.Itoa(user.uid))
	if err := os.Remove(s.path(filepath.Join("/var/spool/cron/crontabs", name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the scheduled jobs of %s: %w", name, err)
	}
	// A process that was just killed can still be listed for a moment.
	if _, err := s.config.Runner.Run(ctx, "userdel", "--force", name); err != nil {
		return fmt.Errorf("remove the user %s: %w", name, err)
	}
	return nil
}
