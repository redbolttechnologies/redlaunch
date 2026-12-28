package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"redlaunch/internal/native/store"
)

// A deployment is prepared next to the applications, so that it can be moved
// into place, but where only root has access:
//
//	upload-<random>/new       unpacked files
//	active-<name>/new         the same, while the application is switched
//	active-<name>/previous    replaced files, until the new ones have started
//
// An active directory that exists when the panel starts belongs to an
// interrupted deployment.
const (
	deployments  = Directory + "/.deployments"
	activePrefix = "active-"
	newFiles     = "new"
	oldFiles     = "previous"

	// switchTimeout covers stopping and starting both versions.
	switchTimeout = 3 * time.Minute
)

var (
	// ErrDeploying means another deployment of the application is running.
	ErrDeploying = errors.New("the application is already being deployed")
	// ErrUpload means the zip was not received completely.
	ErrUpload = errors.New("the upload was interrupted")
	// ErrRestored means the new version did not keep running, and the previous
	// one runs again.
	ErrRestored = errors.New("the previous version was restored")
	// ErrRestoredStopped means the previous files were restored, but do not
	// keep running either.
	ErrRestoredStopped = errors.New("the previous version was restored but does not keep running")
)

// Deployment describes a successful deployment.
type Deployment struct {
	// RemovedFolder is the single folder that contained all files of the zip.
	RemovedFolder string
}

// staged is an unpacked upload.
type staged struct {
	directory string
	Deployment
}

// Deploy replaces the files of an application with the contents of a zip, and
// starts or restarts a service.
func (s *Service) Deploy(ctx context.Context, name string, archive io.Reader) (Deployment, error) {
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return Deployment{}, err
	}
	release, err := s.claim(a.Name)
	if err != nil {
		return Deployment{}, err
	}
	defer release()
	upload, err := s.stage(ctx, archive)
	if err != nil {
		return Deployment{}, err
	}
	defer s.discard(upload)
	return upload.Deployment, s.release(ctx, a, upload)
}

// CreateFrom adds an application and deploys a zip to it. Nothing is created
// when the zip is not usable. If only the deployment fails, the application is
// returned together with the error.
func (s *Service) CreateFrom(ctx context.Context, name, kind string, input Input, archive io.Reader) (store.Application, Deployment, error) {
	upload, err := s.stage(ctx, archive)
	if err != nil {
		return store.Application{}, Deployment{}, err
	}
	defer s.discard(upload)
	a, err := s.Create(ctx, name, kind, input)
	if err != nil {
		return store.Application{}, Deployment{}, err
	}
	release, err := s.claim(a.Name)
	if err != nil {
		return a, Deployment{}, err
	}
	defer release()
	return a, upload.Deployment, s.release(ctx, a, upload)
}

// claim keeps other deployments of an application out.
func (s *Service) claim(name string) (func(), error) {
	s.deployLock.Lock()
	defer s.deployLock.Unlock()
	if s.deploying[name] {
		return nil, ErrDeploying
	}
	s.deploying[name] = true
	return func() {
		s.deployLock.Lock()
		defer s.deployLock.Unlock()
		delete(s.deploying, name)
	}, nil
}

// stage receives and unpacks a zip without touching any application.
func (s *Service) stage(ctx context.Context, archive io.Reader) (staged, error) {
	upload, err := s.newStage()
	if err != nil {
		return staged{}, fmt.Errorf("prepare the upload: %w", err)
	}
	if upload.RemovedFolder, err = s.receive(ctx, archive, upload.directory); err != nil {
		s.discard(upload)
		return staged{}, err
	}
	return upload, nil
}

func (s *Service) newStage() (staged, error) {
	if err := os.MkdirAll(s.path(Directory), 0o755); err != nil {
		return staged{}, err
	}
	if err := os.Mkdir(s.path(deployments), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return staged{}, err
	}
	s.deployLock.Lock()
	defer s.deployLock.Unlock()
	directory, err := os.MkdirTemp(s.path(deployments), "upload-*")
	if err != nil {
		return staged{}, err
	}
	s.uploads[filepath.Base(directory)] = true
	return staged{directory: directory}, nil
}

// discard deletes what is left of an upload, including the replaced files.
func (s *Service) discard(upload staged) {
	// Whatever cannot be deleted now is deleted at the next start of the panel.
	_ = os.RemoveAll(upload.directory)
	s.deployLock.Lock()
	defer s.deployLock.Unlock()
	delete(s.uploads, filepath.Base(upload.directory))
}

func (s *Service) receive(ctx context.Context, archive io.Reader, directory string) (string, error) {
	file, err := os.OpenFile(filepath.Join(directory, "archive.zip"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer file.Close()
	size, err := io.Copy(file, io.LimitReader(archive, s.limits.archive+1))
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return "", errDiskFull
	case err != nil:
		return "", errors.Join(ErrUpload, err)
	case size == 0:
		return "", &InputError{Message: "Choose a zip file that is not empty."}
	case size > s.limits.archive:
		return "", &InputError{Message: fmt.Sprintf("The zip file is larger than %d MB.", s.limits.archive>>20)}
	}
	// From here on, a closed browser tab does not interrupt the deployment.
	target := filepath.Join(directory, newFiles)
	if err := os.Mkdir(target, 0o700); err != nil {
		return "", err
	}
	folder, err := unpackArchive(context.WithoutCancel(ctx), file, size, target, s.limits, s.free)
	if err != nil {
		return "", err
	}
	return folder, os.Remove(file.Name())
}

// release gives the unpacked files to the application and switches to them.
func (s *Service) release(ctx context.Context, a store.Application, upload staged) error {
	user, found, err := s.findUser(UserName(a.Name))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the user %s does not exist", UserName(a.Name))
	}
	files := filepath.Join(upload.directory, newFiles)
	err = filepath.WalkDir(files, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			mode := fs.FileMode(0o755)
			if path == files && a.Type == TypeService {
				mode = 0o750
			}
			if err := os.Chmod(path, mode); err != nil {
				return err
			}
		}
		return s.config.Chown(path, user.uid, user.gid)
	})
	if err != nil {
		return fmt.Errorf("prepare the files: %w", err)
	}
	// After a power failure, the files must not be empty.
	syscall.Sync()
	return s.switchFiles(ctx, a.ID, a.Name, upload)
}

// switchFiles replaces the application's files while its service is stopped.
// If a version that was running is replaced by one that does not keep running,
// the old files are put back.
func (s *Service) switchFiles(ctx context.Context, id int64, name string, upload staged) error {
	ctx, done := s.changeWithin(ctx, switchTimeout)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	if a.ID != id {
		// It was deleted during the upload, and another one has its name.
		return store.ErrApplicationNotFound
	}
	if err := s.recoverDeployment(ctx, a); err != nil {
		return err
	}
	running := false
	if a.Type == TypeService {
		if err := s.makeExecutable(a, filepath.Join(upload.directory, newFiles)); err != nil {
			return err
		}
		states, err := s.states(ctx, []store.Application{a})
		if err != nil {
			return err
		}
		running = states[a.Name].state == "running"
	}

	active := s.path(activeDirectory(a.Name))
	if err := os.Rename(upload.directory, active); err != nil {
		return fmt.Errorf("start the deployment: %w", err)
	}
	if a.Type == TypeService {
		err = s.stopUnit(ctx, a)
	}
	files := s.path(filepath.Join(directory(a.Name), "app"))
	if err == nil {
		err = os.Rename(files, filepath.Join(active, oldFiles))
	}
	if err == nil {
		err = os.Rename(filepath.Join(active, newFiles), files)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("replace the files: %w", err), s.recoverDeployment(ctx, a))
	}
	// Moving the directory away completes the deployment, or its rollback. The
	// caller deletes it.
	complete := func() error { return os.Rename(active, upload.directory) }
	if a.Type == TypeStatic {
		return complete()
	}
	startErr := s.start(ctx, a)
	if startErr == nil || !running {
		return errors.Join(startErr, complete())
	}
	if err := errors.Join(s.stopUnit(ctx, a), s.restoreFiles(a)); err != nil {
		return errors.Join(fmt.Errorf("restore the previous version: %w", err), startErr)
	}
	result := ErrRestored
	if err := s.start(ctx, a); err != nil {
		result = errors.Join(ErrRestoredStopped, err)
	}
	return errors.Join(result, startErr, complete())
}

func activeDirectory(name string) string {
	return filepath.Join(deployments, activePrefix+name)
}

// makeExecutable lets an uploaded program start. Zips from Windows do not say
// which files are programs.
func (s *Service) makeExecutable(a store.Application, files string) error {
	args, err := s.arguments(a)
	if err != nil {
		return err
	}
	program, uploaded := strings.CutPrefix(args[0], filepath.Join(directory(a.Name), "app")+"/")
	if !uploaded {
		return nil
	}
	root, err := os.OpenRoot(files)
	if err != nil {
		return err
	}
	defer root.Close()
	// A missing program is reported when the start fails.
	if info, err := root.Stat(program); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return root.Chmod(program, 0o755)
}

func (s *Service) stopUnit(ctx context.Context, a store.Application) error {
	if _, err := s.config.Runner.Run(ctx, "systemctl", "stop", unitName(a.Name)); err != nil {
		return fmt.Errorf("stop the application: %w", err)
	}
	return nil
}

// restoreFiles puts the replaced files back, if they were replaced.
func (s *Service) restoreFiles(a store.Application) error {
	active := s.path(activeDirectory(a.Name))
	previous := filepath.Join(active, oldFiles)
	if _, err := os.Lstat(previous); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	files, failed := s.path(filepath.Join(directory(a.Name), "app")), filepath.Join(active, "failed")
	if err := os.RemoveAll(failed); err != nil {
		return err
	}
	if err := os.Rename(files, failed); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(previous, files)
}

// recoverDeployment undoes a deployment that was interrupted while files were
// being replaced.
func (s *Service) recoverDeployment(ctx context.Context, a store.Application) error {
	active := s.path(activeDirectory(a.Name))
	if _, err := os.Lstat(active); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.restoreFiles(a); err != nil {
		return fmt.Errorf("undo an interrupted deployment: %w", err)
	}
	if a.Type == TypeService {
		// A service that a user stopped is disabled.
		if _, err := s.config.Runner.Run(ctx, "systemctl", "is-enabled", "--quiet", unitName(a.Name)); err == nil {
			if _, err := s.config.Runner.Run(ctx, "systemctl", "restart", "--no-block", unitName(a.Name)); err != nil {
				return fmt.Errorf("restart after an interrupted deployment: %w", err)
			}
		}
	}
	return os.RemoveAll(active)
}

// removeUploads deletes what earlier runs of the panel left behind.
func (s *Service) removeUploads(applications []store.Application) error {
	s.deployLock.Lock()
	defer s.deployLock.Unlock()
	entries, err := os.ReadDir(s.path(deployments))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// Failed recoveries keep their files.
	keep := map[string]bool{}
	for _, a := range applications {
		keep[activePrefix+a.Name] = true
	}
	var failures []error
	for _, entry := range entries {
		if !keep[entry.Name()] && !s.uploads[entry.Name()] {
			failures = append(failures, os.RemoveAll(filepath.Join(s.path(deployments), entry.Name())))
		}
	}
	return errors.Join(failures...)
}
