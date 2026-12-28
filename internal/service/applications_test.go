package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/compose"
	"redlaunch/internal/store"
)

type applicationRepositoryStub struct {
	applications         []application.Application
	services             []application.Service
	domains              []application.Domain
	routings             []application.Routing
	created              application.Application
	service              application.Service
	domain               application.Domain
	routing              application.Routing
	redlaunchDomains     []application.RedlaunchDomain
	err                  error
	serviceErr           error
	domainErr            error
	routingErr           error
	routingListErr       error
	routingUpdateErr     error
	routingDeleteErr     error
	redlaunchDomainsErr  error
	deleteErr            error
	applicationDeleteErr error
	deletedID            int64
	deletedName          string
	deletedApplicationID int64
	deletedDomainID      int64
	deletedDomainName    string
	deletedRoutingID     int64
}

func (s *applicationRepositoryStub) ListRedlaunchDomains(context.Context) ([]application.RedlaunchDomain, error) {
	if s.redlaunchDomainsErr != nil {
		return nil, s.redlaunchDomainsErr
	}
	return append([]application.RedlaunchDomain(nil), s.redlaunchDomains...), nil
}

func (s *applicationRepositoryStub) CreateRedlaunchDomain(_ context.Context, item application.RedlaunchDomain) (application.RedlaunchDomain, error) {
	if s.redlaunchDomainsErr != nil {
		return application.RedlaunchDomain{}, s.redlaunchDomainsErr
	}
	for _, existing := range s.redlaunchDomains {
		if existing.Name == item.Name {
			return application.RedlaunchDomain{}, application.ErrDomainAlreadyExists
		}
	}
	item.ID = int64(len(s.redlaunchDomains) + 1)
	s.redlaunchDomains = append(s.redlaunchDomains, item)
	return item, nil
}

func (s *applicationRepositoryStub) DeleteRedlaunchDomain(_ context.Context, name string) error {
	if s.redlaunchDomainsErr != nil {
		return s.redlaunchDomainsErr
	}
	for index, existing := range s.redlaunchDomains {
		if existing.Name == name {
			s.redlaunchDomains = append(s.redlaunchDomains[:index], s.redlaunchDomains[index+1:]...)
			return nil
		}
	}
	return application.ErrDomainNotFound
}

type serviceRuntimeRunner struct {
	runtime          []compose.ServiceRuntime
	configured       []compose.ConfiguredService
	configErr        error
	configCheck      func(string) error
	configCalls      int
	projectDir       string
	action           string
	actions          []string
	service          string
	actionErr        error
	stopErr          error
	removeErr        error
	downErr          error
	logs             string
	logsTail         int
	logsErr          error
	allLogs          string
	allLogsErr       error
	allLogsCalled    bool
	environment      []compose.EnvironmentVariable
	environmentErr   error
	environmentCalls int
	reloadErr        error
	reloads          []string
	oneOffParameters compose.OneOffRunParameters
	oneOffResult     compose.OneOffRunResult
}

type blockingServiceRuntimeRunner struct {
	blockedPath string
	started     chan struct{}
	release     chan struct{}
}

func (r *blockingServiceRuntimeRunner) Up(context.Context, string) error {
	return nil
}

func (r *blockingServiceRuntimeRunner) ListServices(ctx context.Context, projectDir string) ([]compose.ServiceRuntime, error) {
	if strings.Contains(projectDir, r.blockedPath) {
		select {
		case r.started <- struct{}{}:
		default:
		}
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, nil
}

func (r *serviceRuntimeRunner) Up(context.Context, string) error {
	return nil
}

func (r *serviceRuntimeRunner) ConfigServices(_ context.Context, projectDir string) ([]compose.ConfiguredService, error) {
	r.projectDir = projectDir
	r.configCalls++
	if r.configCheck != nil {
		if err := r.configCheck(projectDir); err != nil {
			return nil, err
		}
	}
	return r.configured, r.configErr
}

func (r *serviceRuntimeRunner) ReloadProxy(_ context.Context, projectDir string) error {
	r.reloads = append(r.reloads, projectDir)
	return r.reloadErr
}

func (r *serviceRuntimeRunner) ListServices(_ context.Context, projectDir string) ([]compose.ServiceRuntime, error) {
	r.projectDir = projectDir
	return r.runtime, nil
}

func (r *serviceRuntimeRunner) Logs(_ context.Context, projectDir, _ string, tail int) (string, error) {
	r.projectDir = projectDir
	r.logsTail = tail
	return r.logs, r.logsErr
}

func (r *serviceRuntimeRunner) AllLogs(_ context.Context, projectDir, _ string) (string, error) {
	r.projectDir = projectDir
	r.allLogsCalled = true
	return r.allLogs, r.allLogsErr
}

func (r *serviceRuntimeRunner) Environment(_ context.Context, projectDir, _ string) ([]compose.EnvironmentVariable, error) {
	r.projectDir = projectDir
	r.environmentCalls++
	return r.environment, r.environmentErr
}

func (r *serviceRuntimeRunner) Start(_ context.Context, projectDir, serviceName string) error {
	r.action = "start"
	r.actions = append(r.actions, "start")
	r.projectDir = projectDir
	r.service = serviceName
	return r.actionErr
}

func (r *serviceRuntimeRunner) UpService(_ context.Context, projectDir, serviceName string) error {
	r.action = "up"
	r.actions = append(r.actions, "up")
	r.projectDir = projectDir
	r.service = serviceName
	return r.actionErr
}

func (r *serviceRuntimeRunner) Stop(_ context.Context, projectDir, serviceName string) error {
	r.action = "stop"
	r.actions = append(r.actions, "stop")
	r.projectDir = projectDir
	r.service = serviceName
	if r.stopErr != nil {
		return r.stopErr
	}
	return r.actionErr
}

func (r *serviceRuntimeRunner) Restart(_ context.Context, projectDir, serviceName string) error {
	r.action = "restart"
	r.actions = append(r.actions, "restart")
	r.projectDir = projectDir
	r.service = serviceName
	return r.actionErr
}

func (r *serviceRuntimeRunner) RunOneOff(_ context.Context, projectDir, serviceName string, parameters compose.OneOffRunParameters) (compose.OneOffRunResult, error) {
	r.action = "run"
	r.actions = append(r.actions, "run")
	r.projectDir = projectDir
	r.service = serviceName
	r.oneOffParameters = parameters
	return r.oneOffResult, r.actionErr
}

func (r *serviceRuntimeRunner) Remove(_ context.Context, projectDir, serviceName string) error {
	r.action = "remove"
	r.actions = append(r.actions, "remove")
	r.projectDir = projectDir
	r.service = serviceName
	return r.removeErr
}

func (r *serviceRuntimeRunner) Down(_ context.Context, projectDir string) error {
	r.action = "down"
	r.actions = append(r.actions, "down")
	r.projectDir = projectDir
	return r.downErr
}

func (s *applicationRepositoryStub) List(context.Context) ([]application.Application, error) {
	return s.applications, nil
}

func (s *applicationRepositoryStub) Create(_ context.Context, item application.Application) (application.Application, error) {
	if s.err != nil {
		return application.Application{}, s.err
	}
	item.ID = 1
	s.created = item
	s.applications = append(s.applications, item)
	return item, nil
}

func (s *applicationRepositoryStub) UpdateApplicationName(_ context.Context, id int64, name string) (application.Application, error) {
	if s.err != nil {
		return application.Application{}, s.err
	}
	for index := range s.applications {
		if s.applications[index].ID == id {
			for _, item := range s.applications {
				if item.ID != id && item.Name == name {
					return application.Application{}, application.ErrAlreadyExists
				}
			}
			s.applications[index].Name = name
			return s.applications[index], nil
		}
	}
	return application.Application{}, application.ErrNotFound
}

func (s *applicationRepositoryStub) Get(_ context.Context, id int64) (application.Application, error) {
	for _, item := range s.applications {
		if item.ID == id {
			return item, nil
		}
	}
	return application.Application{}, application.ErrNotFound
}

func (s *applicationRepositoryStub) ListServices(context.Context, int64) ([]application.Service, error) {
	return s.services, nil
}

func (s *applicationRepositoryStub) ListDomains(context.Context, int64) ([]application.Domain, error) {
	return s.domains, nil
}

func (s *applicationRepositoryStub) GetDomain(_ context.Context, applicationID, domainID int64) (application.Domain, error) {
	for _, item := range s.domains {
		if item.ApplicationID == applicationID && item.ID == domainID {
			return item, nil
		}
	}
	return application.Domain{}, application.ErrDomainNotFound
}

func (s *applicationRepositoryStub) CreateService(_ context.Context, item application.Service) (application.Service, error) {
	if s.serviceErr != nil {
		return application.Service{}, s.serviceErr
	}
	item.ID = int64(len(s.services) + 1)
	s.service = item
	s.services = append(s.services, item)
	return item, nil
}

func (s *applicationRepositoryStub) UpdateServiceImage(_ context.Context, applicationID int64, serviceName, imageName string) (application.Service, error) {
	if s.serviceErr != nil {
		return application.Service{}, s.serviceErr
	}
	for index := range s.services {
		if s.services[index].ApplicationID == applicationID && s.services[index].Name == serviceName {
			s.services[index].ImageName = imageName
			s.service = s.services[index]
			return s.services[index], nil
		}
	}
	return application.Service{}, application.ErrServiceNotFound
}

func (s *applicationRepositoryStub) CreateDomain(_ context.Context, item application.Domain) (application.Domain, error) {
	if s.domainErr != nil {
		return application.Domain{}, s.domainErr
	}
	item.ID = int64(len(s.domains) + 1)
	s.domain = item
	s.domains = append(s.domains, item)
	return item, nil
}

func (s *applicationRepositoryStub) DeleteService(_ context.Context, applicationID int64, serviceName string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deletedID = applicationID
	s.deletedName = serviceName
	for index, item := range s.services {
		if item.ApplicationID == applicationID && item.Name == serviceName {
			s.services = append(s.services[:index], s.services[index+1:]...)
			return nil
		}
	}
	return application.ErrServiceNotFound
}

func (s *applicationRepositoryStub) DeleteApplication(_ context.Context, applicationID int64) error {
	if s.applicationDeleteErr != nil {
		return s.applicationDeleteErr
	}
	for index, item := range s.applications {
		if item.ID == applicationID {
			s.deletedApplicationID = applicationID
			s.applications = append(s.applications[:index], s.applications[index+1:]...)
			return nil
		}
	}
	return application.ErrNotFound
}

func (s *applicationRepositoryStub) DeleteDomain(_ context.Context, applicationID int64, domainName string) error {
	s.deletedDomainID = applicationID
	s.deletedDomainName = domainName
	if s.domainErr != nil {
		return s.domainErr
	}
	for index, item := range s.domains {
		if item.ApplicationID == applicationID && item.Name == domainName {
			s.domains = append(s.domains[:index], s.domains[index+1:]...)
			return nil
		}
	}
	return application.ErrDomainNotFound
}

func (s *applicationRepositoryStub) ListRoutings(_ context.Context, applicationID, domainID int64) ([]application.Routing, error) {
	if s.routingListErr != nil {
		return nil, s.routingListErr
	}
	var routings []application.Routing
	for _, item := range s.routings {
		if item.ApplicationID == applicationID && item.DomainID == domainID {
			routings = append(routings, item)
		}
	}
	return routings, nil
}

func (s *applicationRepositoryStub) ListAllRoutings(context.Context) ([]application.Routing, error) {
	if s.routingListErr != nil {
		return nil, s.routingListErr
	}
	return s.routings, nil
}

func (s *applicationRepositoryStub) GetRouting(_ context.Context, applicationID, domainID, routingID int64) (application.Routing, error) {
	for _, item := range s.routings {
		if item.ApplicationID == applicationID && item.DomainID == domainID && item.ID == routingID {
			return item, nil
		}
	}
	return application.Routing{}, application.ErrRoutingNotFound
}

func (s *applicationRepositoryStub) CreateRouting(_ context.Context, item application.Routing) (application.Routing, error) {
	if s.routingErr != nil {
		return application.Routing{}, s.routingErr
	}
	item.ID = int64(len(s.routings) + 1)
	s.routing = item
	s.routings = append(s.routings, item)
	return item, nil
}

func (s *applicationRepositoryStub) UpdateRouting(_ context.Context, item application.Routing) error {
	if s.routingUpdateErr != nil {
		return s.routingUpdateErr
	}
	for index := range s.routings {
		if s.routings[index].ID == item.ID && s.routings[index].ApplicationID == item.ApplicationID && s.routings[index].DomainID == item.DomainID {
			s.routings[index] = item
			s.routing = item
			return nil
		}
	}
	return application.ErrRoutingNotFound
}

func (s *applicationRepositoryStub) DeleteRouting(_ context.Context, applicationID, domainID, routingID int64) error {
	if s.routingDeleteErr != nil {
		return s.routingDeleteErr
	}
	s.deletedRoutingID = routingID
	for index, item := range s.routings {
		if item.ID == routingID && item.ApplicationID == applicationID && item.DomainID == domainID {
			s.routings = append(s.routings[:index], s.routings[index+1:]...)
			return nil
		}
	}
	return application.ErrRoutingNotFound
}

func TestApplicationsCreateScaffoldsFilesAndPersistsMetadata(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	created, err := applications.Create(t.Context(), " Status page ", " status-page ")
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != "Status page" || created.FolderName != "status-page" {
		t.Fatalf("Create() = %#v, want normalized metadata", created)
	}
	if repository.created.Name != created.Name || repository.created.FolderName != created.FolderName {
		t.Fatalf("stored application = %#v, want %#v", repository.created, created)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	composePath := filepath.Join(directory, "compose.yml")
	if got := readServiceFile(t, composePath); !strings.Contains(got, "redlaunch-common") || !strings.Contains(got, "external: true") {
		t.Fatalf("Compose file does not declare the shared network: %s", got)
	}
	if got := serviceFilePermissions(t, composePath); got != 0o644 {
		t.Errorf("Compose permissions = %o, want %o", got, 0o644)
	}
	for _, name := range []string{varsEnvFile, secretsEnvFile} {
		path := filepath.Join(directory, name)
		if got := readServiceFile(t, path); got != "" {
			t.Errorf("%s = %q, want an empty file", name, got)
		}
		if got := serviceFilePermissions(t, path); got != envFileMode {
			t.Errorf("%s permissions = %o, want %o", name, got, envFileMode)
		}
	}
	if _, err := os.Stat(filepath.Join(directory, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy .env stat error = %v, want not exist", err)
	}
}

func TestApplicationsImportDockerComposeProjectRegistersManagedServices(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{
		configured: []compose.ConfiguredService{
			{Name: "web", Image: "nginx:1.27"},
			{Name: "worker", Image: "busybox:1.36"},
		},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}

	contents := []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"8080:80\"\n  worker:\n    image: busybox:1.36\n    command: [\"sh\", \"-c\", \"echo ready\"]\n\nnetworks:\n  default:\n    external: true\n")
	services, err := applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, contents)
	if err != nil {
		t.Fatal(err)
	}
	if runner.configCalls != 1 {
		t.Fatalf("ConfigServices() calls = %d, want 1", runner.configCalls)
	}
	if len(services) != 2 || services[0].Name != "web" || services[1].Name != "worker" {
		t.Fatalf("imported services = %#v, want web and worker in Compose order", services)
	}
	if services[0].Type != application.ServiceTypeApplication || services[0].ImageName != "nginx:1.27" || services[1].ImageName != "busybox:1.36" {
		t.Fatalf("imported service metadata = %#v, want application services with image references", services)
	}

	directory := filepath.Join(root, applicationsDir, "status")
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	for _, serviceName := range []string{"web", "worker"} {
		if !strings.Contains(composeContents, "container_name: redbolt-1-"+serviceName) {
			t.Fatalf("Compose file has no managed container name for %s: %s", serviceName, composeContents)
		}
	}
	if strings.Count(composeContents, "- vars.env") != 2 || strings.Count(composeContents, "- secrets.env") != 2 {
		t.Fatalf("Compose env_file entries = %q, want both files for each service", composeContents)
	}
	if strings.Count(composeContents, "redlaunch.managed=true") != 2 {
		t.Fatalf("Compose managed labels = %q, want one label per service", composeContents)
	}
	if !strings.Contains(composeContents, "8080:80") || !strings.Contains(composeContents, "echo ready") {
		t.Fatalf("imported Compose configuration lost service fields: %s", composeContents)
	}
	for _, name := range []string{varsEnvFile, secretsEnvFile} {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Fatalf("%s was not created: %v", name, err)
		}
	}
}

func TestApplicationsImportDockerComposeProjectAttachesSharedNetwork(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		contents string
	}{
		{
			name:     "no networks section",
			contents: "services:\n  web:\n    image: nginx:1.27\n",
		},
		{
			name:     "isolated default without name",
			contents: "services:\n  web:\n    image: nginx:1.27\n\nnetworks:\n  default:\n    external: true\n",
		},
		{
			name:     "isolated default driver",
			contents: "services:\n  web:\n    image: nginx:1.27\n\nnetworks:\n  default:\n    driver: bridge\n",
		},
		{
			name:     "unused custom network with services on default",
			contents: "services:\n  web:\n    image: nginx:1.27\n    networks:\n      - default\n  db:\n    image: postgres:17\n    networks:\n      - default\n\nnetworks:\n  internal:\n    driver: bridge\n",
		},
		{
			name:     "service on custom network only",
			contents: "services:\n  web:\n    image: nginx:1.27\n    networks:\n      - frontend\n\nnetworks:\n  frontend:\n    driver: bridge\n",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			runner := &serviceRuntimeRunner{
				configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}},
			}
			// The unused-custom fixture declares web and db, so the stub must
			// report both services for metadata setup to match.
			contents := testCase.contents
			if strings.Contains(testCase.name, "unused custom") {
				runner.configured = []compose.ConfiguredService{
					{Name: "web", Image: "nginx:1.27"},
					{Name: "db", Image: "postgres:17"},
				}
			}
			applications, err := NewApplications(&applicationRepositoryStub{}, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			createdApplication, err := applications.Create(t.Context(), "Status", "status")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte(contents)); err != nil {
				t.Fatal(err)
			}
			composeContents := readServiceFile(t, filepath.Join(root, applicationsDir, "status", "compose.yml"))
			for _, expected := range []string{
				"networks:",
				"  default:",
				"    external: true",
				"    name: redlaunch-common",
				"      - default",
			} {
				if !strings.Contains(composeContents, expected) {
					t.Fatalf("imported Compose is missing %q:\n%s", expected, composeContents)
				}
			}
			if strings.Contains(testCase.name, "custom network only") && !strings.Contains(composeContents, "- frontend") {
				t.Fatalf("imported Compose lost the custom network:\n%s", composeContents)
			}
			if strings.Contains(testCase.name, "unused custom") {
				if !strings.Contains(composeContents, "internal:") {
					t.Fatalf("imported Compose lost the custom network:\n%s", composeContents)
				}
				if strings.Contains(composeContents, "talenthunt_default") {
					t.Fatalf("imported Compose still references an isolated network:\n%s", composeContents)
				}
			}
		})
	}
}

func TestApplicationsImportDockerComposeProjectCreatesMissingReferencedEnvFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{
		configured: []compose.ConfiguredService{
			{Name: "api", Image: "example/api:latest"},
			{Name: "db", Image: "postgres:16-alpine"},
		},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	contents := []byte("services:\n  api:\n    image: example/api:latest\n    env_file:\n      - .env\n  db:\n    image: postgres:16-alpine\n    environment:\n      POSTGRES_PASSWORD: ${DB_PASSWORD}\n")
	if _, err := applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, contents); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status")
	for _, name := range []string{varsEnvFile, secretsEnvFile, ".env"} {
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("%s was not created: %v", name, err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("%s is not a regular file", name)
		}
	}
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	if !strings.Contains(composeContents, "- .env") {
		t.Fatalf("imported Compose lost original .env reference:\n%s", composeContents)
	}
	if strings.Count(composeContents, "- vars.env") != 2 || strings.Count(composeContents, "- secrets.env") != 2 {
		t.Fatalf("imported Compose env_file entries = %q, want managed files for each service", composeContents)
	}
}

func TestRequiredImportedInterpolationVariables(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		contents string
		want     []string
	}{
		{name: "plain is required", contents: "environment:\n  POSTGRES_PASSWORD: ${DB_PASSWORD}\n", want: []string{"DB_PASSWORD"}},
		{name: "defaults are skipped", contents: "a: ${A:-x}\nb: ${B-def}\nc: ${C:=y}\nd: ${D=z}\n", want: nil},
		{name: "error and alternate forms are required", contents: "a: ${A:?msg}\nb: ${B?msg}\nc: ${C:+alt}\n", want: []string{"A", "B", "C"}},
		{name: "bare and escaped", contents: "a: $BARE\nb: $${ESCAPED}\n", want: []string{"BARE"}},
		{name: "invalid are skipped", contents: "a: ${1BAD}\nb: ${}\nc: ${UN_CLOSED\nd: ${BAD-CHAR!}\n", want: nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := requiredImportedInterpolationVariables(testCase.contents)
			if len(got) != len(testCase.want) {
				t.Fatalf("requiredImportedInterpolationVariables() = %#v, want %#v", got, testCase.want)
			}
			for _, name := range testCase.want {
				if _, ok := got[name]; !ok {
					t.Fatalf("requiredImportedInterpolationVariables() = %#v, want %#v", got, testCase.want)
				}
			}
		})
	}
}

func TestImportedInterpolationVariableIsSecret(t *testing.T) {
	for name, want := range map[string]bool{
		"DB_PASSWORD": true, "BETTER_AUTH_SECRET": true, "AI_API_KEY": true,
		"APP_PORT": false, "DATABASE_URL": false, "DB_USER": false,
	} {
		if got := importedInterpolationVariableIsSecret(name); got != want {
			t.Fatalf("importedInterpolationVariableIsSecret(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestApplicationsImportCreatesInterpolationPlaceholders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{
		configured: []compose.ConfiguredService{{Name: "db", Image: "postgres:16-alpine"}},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status")
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), []byte("PLAIN_VAR=preset\nOTHER=keep\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	contents := []byte("services:\n  db:\n    image: postgres:16-alpine\n    environment:\n      POSTGRES_PASSWORD: ${DB_PASSWORD}\n      POSTGRES_USER: ${DB_USER:-appuser}\n      TOKEN: ${MY_TOKEN}\n      MODE: ${APP_MODE}\n      PLAIN: $PLAIN_VAR\n")
	if _, err := applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, contents); err != nil {
		t.Fatal(err)
	}
	varsContents := readServiceFile(t, filepath.Join(directory, varsEnvFile))
	secretsContents := readServiceFile(t, filepath.Join(directory, secretsEnvFile))
	if !strings.Contains(varsContents, "PLAIN_VAR=preset\n") || !strings.Contains(varsContents, "OTHER=keep\n") {
		t.Fatalf("vars.env lost predefined entries:\n%s", varsContents)
	}
	if strings.Count(varsContents, "PLAIN_VAR=") != 1 {
		t.Fatalf("vars.env duplicated predefined variable:\n%s", varsContents)
	}
	if !strings.Contains(varsContents, "APP_MODE=\n") {
		t.Fatalf("vars.env is missing the APP_MODE placeholder:\n%s", varsContents)
	}
	if !strings.Contains(secretsContents, "DB_PASSWORD=\n") || !strings.Contains(secretsContents, "MY_TOKEN=\n") {
		t.Fatalf("secrets.env is missing secret placeholders:\n%s", secretsContents)
	}
	if strings.Contains(varsContents, "DB_USER=") || strings.Contains(secretsContents, "DB_USER=") {
		t.Fatalf("placeholder was created for a variable with a default:\nvars:\n%s\nsecrets:\n%s", varsContents, secretsContents)
	}
}

func TestApplicationsImportDockerComposeProjectValidatesManagedFieldsAfterStaging(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{
		configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}},
		configCheck: func(projectDir string) error {
			contents, err := os.ReadFile(filepath.Join(projectDir, "compose.yml"))
			if err != nil {
				return err
			}
			for _, expected := range []string{
				"container_name: redbolt-1-web",
				"- vars.env",
				"- secrets.env",
				"redlaunch.managed=true",
			} {
				if !strings.Contains(string(contents), expected) {
					return fmt.Errorf("staged Compose file does not contain %q", expected)
				}
			}
			return nil
		},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte("services:\n  web:\n    image: nginx:1.27\n")); err != nil {
		t.Fatalf("ImportDockerComposeProject() error = %v", err)
	}
	if runner.configCalls != 1 {
		t.Fatalf("ConfigServices() calls = %d, want one final staged validation", runner.configCalls)
	}
}

func TestPhaseZeroMigrationComposeFixturesCoverProjectCollisionAndNamedVolumes(t *testing.T) {
	applicationCompose, err := os.ReadFile("testdata/phase0_migration/applications/proxy/compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	coreCompose, err := os.ReadFile("testdata/phase0_migration/core/proxy/compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{"application": applicationCompose, "core": coreCompose} {
		lines := strings.Split(string(contents), "\n")
		_, projectName, ok := findTopLevelYAMLKey(lines, "name")
		if !ok || projectName != "proxy" {
			t.Fatalf("%s fixture project name = %q, want imported proxy", name, projectName)
		}
	}
	services, err := parseImportedComposeServices(string(applicationCompose))
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 2 {
		t.Fatalf("application fixture services = %#v, want two databases", services)
	}
	for _, volumeName := range []string{"redbolt-7-db-primary-data", "redbolt-7-db-analytics-data"} {
		if !strings.Contains(string(applicationCompose), "name: "+volumeName) {
			t.Fatalf("application fixture does not preserve named volume %q", volumeName)
		}
	}
}

func TestApplicationsImportDockerComposeProjectRollsBackOnValidationFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{configErr: errors.New("invalid Compose project")}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status")
	originalCompose := readServiceFile(t, filepath.Join(directory, "compose.yml"))

	_, err = applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte("services:\n  web:\n    image: nginx:1.27\n"))
	if err == nil {
		t.Fatal("ImportDockerComposeProject() error = nil, want validation failure")
	}
	if len(repository.services) != 0 {
		t.Fatalf("persisted services after failed import = %#v, want none", repository.services)
	}
	if got := readServiceFile(t, filepath.Join(directory, "compose.yml")); got != originalCompose {
		t.Fatalf("Compose file after failed import = %q, want original %q", got, originalCompose)
	}
	for _, name := range []string{varsEnvFile, secretsEnvFile} {
		if got := readServiceFile(t, filepath.Join(directory, name)); got != "" {
			t.Fatalf("%s after failed import = %q, want empty original file", name, got)
		}
	}
}

func TestApplicationsImportDockerComposeProjectRejectsUnsafeSourcesBeforeCompose(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		contents string
	}{
		{name: "escaping env file", contents: "services:\n  web:\n    image: nginx:1.27\n    env_file: ../outside.env\n"},
		{name: "escaping bind mount", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - ../../outside:/data\n"},
		{name: "remote build context", contents: "services:\n  web:\n    build: https://example.com/source.git\n"},
		{name: "remote additional build context", contents: "services:\n  web:\n    build:\n      context: .\n      additional_contexts:\n        shared: https://example.com/source.git\n"},
		{name: "host capability", contents: "services:\n  web:\n    image: nginx:1.27\n    privileged: true\n"},
		{name: "docker socket bind", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - ./docker.sock:/var/run/docker.sock\n"},
		{name: "compose include", contents: "include: https://example.com/compose.yml\nservices:\n  web:\n    image: nginx:1.27\n"},
		{name: "external volume", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - data:/data\nvolumes:\n  data:\n    external: true\n"},
		{name: "label file", contents: "services:\n  web:\n    image: nginx:1.27\n    label_file: /absolute/path/to/labels.txt\n"},
		{name: "flow mapping bind", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes: [{type: bind, source: /tmp/review-synthetic, target: /data}]\n"},
		{name: "explicit volume name", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes: [reviewdata:/data]\nvolumes:\n  reviewdata: {name: redlaunch-review-foreign}\n"},
		{name: "manager-owned bind", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - ./vars.env:/data\n"},
		{name: "volume driver options", contents: "services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - data:/data\nvolumes:\n  data:\n    driver_opts:\n      device: /var/lib/data\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			repository := &applicationRepositoryStub{}
			runner := &serviceRuntimeRunner{configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}}}
			applications, err := NewApplications(repository, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			createdApplication, err := applications.Create(t.Context(), "Status", "status")
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, applicationsDir, "status")
			composePath := filepath.Join(directory, "compose.yml")
			varsPath := filepath.Join(directory, varsEnvFile)
			secretsPath := filepath.Join(directory, secretsEnvFile)
			before := map[string]string{
				composePath: readServiceFile(t, composePath),
				varsPath:    readServiceFile(t, varsPath),
				secretsPath: readServiceFile(t, secretsPath),
			}

			_, err = applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte(testCase.contents))
			if !errors.Is(err, application.ErrComposeFileInvalid) {
				t.Fatalf("ImportDockerComposeProject() error = %v, want %v", err, application.ErrComposeFileInvalid)
			}
			if runner.configCalls != 0 {
				t.Fatalf("ConfigServices() calls = %d, want 0 for rejected policy", runner.configCalls)
			}
			if len(repository.services) != 0 {
				t.Fatalf("persisted services = %#v, want none", repository.services)
			}
			for path, want := range before {
				if got := readServiceFile(t, path); got != want {
					t.Fatalf("%s after rejected import = %q, want %q", filepath.Base(path), got, want)
				}
			}
		})
	}
}

func TestApplicationsImportDockerComposeProjectRejectsMappingAliasWithoutChanges(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status")
	composePath := filepath.Join(directory, "compose.yml")
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	originalCompose := readServiceFile(t, composePath)
	originalVars := readServiceFile(t, varsPath)
	originalSecrets := readServiceFile(t, secretsPath)

	contents := []byte("x-labels: &shared-labels\n  example.owner: platform\nname: imported-project\nservices:\n  web:\n    image: nginx:1.27\n    labels: *shared-labels\n")
	_, err = applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, contents)
	if !errors.Is(err, application.ErrComposeFileInvalid) {
		t.Fatalf("ImportDockerComposeProject() error = %v, want %v", err, application.ErrComposeFileInvalid)
	}
	if len(repository.services) != 0 {
		t.Fatalf("persisted services after rejected alias import = %#v, want none", repository.services)
	}
	for path, want := range map[string]string{
		composePath: originalCompose,
		varsPath:    originalVars,
		secretsPath: originalSecrets,
	} {
		if got := readServiceFile(t, path); got != want {
			t.Fatalf("%s after rejected alias import = %q, want original %q", filepath.Base(path), got, want)
		}
	}
}

func TestApplicationsImportDockerComposeProjectRollsBackOnMetadataFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{serviceErr: errors.New("database unavailable")}
	runner := &serviceRuntimeRunner{configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status")
	originalCompose := readServiceFile(t, filepath.Join(directory, "compose.yml"))

	_, err = applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte("services:\n  web:\n    image: nginx:1.27\n"))
	if err == nil {
		t.Fatal("ImportDockerComposeProject() error = nil, want metadata failure")
	}
	if len(repository.services) != 0 {
		t.Fatalf("persisted services after failed metadata write = %#v, want none", repository.services)
	}
	if got := readServiceFile(t, filepath.Join(directory, "compose.yml")); got != originalCompose {
		t.Fatalf("Compose file after failed metadata write = %q, want original %q", got, originalCompose)
	}
}

func TestApplicationsImportDockerComposeProjectRejectsExistingServices(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{configured: []compose.ConfiguredService{{Name: "web", Image: "nginx:1.27"}}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	createdApplication, err := applications.Create(t.Context(), "Status", "status")
	if err != nil {
		t.Fatal(err)
	}
	repository.services = []application.Service{{ID: 1, ApplicationID: createdApplication.ID, Name: "existing"}}

	_, err = applications.ImportDockerComposeProject(t.Context(), createdApplication.ID, []byte("services:\n  web:\n    image: nginx:1.27\n"))
	if !errors.Is(err, application.ErrComposeServicesAlreadyExist) {
		t.Fatalf("ImportDockerComposeProject() error = %v, want %v", err, application.ErrComposeServicesAlreadyExist)
	}
	if runner.configCalls != 0 {
		t.Fatalf("ConfigServices() calls = %d, want 0 for an application with services", runner.configCalls)
	}
}

func TestApplicationsCreateRejectsTraversalAndExistingDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.Create(t.Context(), "Outside", "../outside"); !errors.Is(err, application.ErrFolderNameInvalid) {
		t.Fatalf("Create(traversal) error = %v, want %v", err, application.ErrFolderNameInvalid)
	}
	if len(repository.applications) != 0 {
		t.Fatalf("repository applications = %#v, want none after traversal", repository.applications)
	}

	existing := filepath.Join(root, applicationsDir, "existing")
	if err := os.Mkdir(existing, 0o750); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(existing, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := applications.Create(t.Context(), "Existing", "existing"); !errors.Is(err, application.ErrAlreadyExists) {
		t.Fatalf("Create(existing) error = %v, want %v", err, application.ErrAlreadyExists)
	}
	if got := readServiceFile(t, sentinel); got != "keep" {
		t.Fatalf("existing sentinel = %q, want keep", got)
	}
}

func TestApplicationsCreateCleansUpWhenPersistenceFails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{err: errors.New("database unavailable")}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.Create(t.Context(), "Status page", "status-page"); err == nil {
		t.Fatal("Create() error = nil, want persistence error")
	}
	if _, err := os.Stat(filepath.Join(root, applicationsDir, "status-page")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("application directory stat error = %v, want not exist", err)
	}
}

func TestApplicationsDetailsReturnsApplicationAndServices(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 1, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 1, Name: "web"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	gotApplication, err := applications.Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if gotApplication.Name != "Status page" || gotApplication.FolderName != "status-page" {
		t.Fatalf("Get() = %#v, want stored application", gotApplication)
	}

	gotServices, err := applications.ListServices(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotServices) != 1 || gotServices[0].Name != "web" {
		t.Fatalf("ListServices() = %#v, want web service", gotServices)
	}
}

func TestApplicationsCreateListAndDeleteDomains(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	created, err := applications.CreateDomain(t.Context(), 7, " Example.COM ")
	if err != nil {
		t.Fatal(err)
	}
	if created != (application.Domain{ID: 1, ApplicationID: 7, Name: "example.com"}) {
		t.Fatalf("CreateDomain() = %#v, want normalized domain", created)
	}
	if repository.domain != created {
		t.Fatalf("stored domain = %#v, want %#v", repository.domain, created)
	}

	domains, err := applications.ListDomains(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(domains) != 1 || domains[0] != created {
		t.Fatalf("ListDomains() = %#v, want %#v", domains, []application.Domain{created})
	}

	if err := applications.DeleteDomain(t.Context(), 7, " EXAMPLE.COM "); err != nil {
		t.Fatal(err)
	}
	if repository.deletedDomainID != 7 || repository.deletedDomainName != "example.com" {
		t.Fatalf("deleted domain = (%d, %q), want (7, example.com)", repository.deletedDomainID, repository.deletedDomainName)
	}
}

func TestApplicationsCreateDomainRejectsInvalidName(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.CreateDomain(t.Context(), 7, "example.com/path"); !errors.Is(err, application.ErrDomainNameInvalid) {
		t.Fatalf("CreateDomain(invalid) error = %v, want %v", err, application.ErrDomainNameInvalid)
	}
	if repository.domain.ID != 0 {
		t.Fatalf("stored domain after rejected create = %#v, want none", repository.domain)
	}
}

func TestApplicationsCreateUpdateAndDeleteRoutingRefreshesCaddy(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		domains:      []application.Domain{{ID: 1, ApplicationID: 7, Name: "example.com"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "frontend"}, {ID: 2, ApplicationID: 7, Name: "identity"}},
	}
	runner := &serviceRuntimeRunner{}
	prepareRoutingProxy(t, root)
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	created, err := applications.CreateRouting(t.Context(), 7, 1, application.RoutingInput{
		Subdomain:   "api",
		Path:        "/register",
		ServiceName: "identity",
		ServicePort: 3000,
		ServicePath: "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != 1 || created.DomainName != "example.com" || created.Subdomain != "api" || created.ServicePort != 3000 {
		t.Fatalf("CreateRouting() = %#v, want persisted routing", created)
	}
	if len(runner.reloads) != 1 {
		t.Fatalf("Caddy reloads after create = %d, want 1", len(runner.reloads))
	}
	caddyPath := filepath.Join(root, coreDir, proxyDir, "Caddyfile")
	caddy := readServiceFile(t, caddyPath)
	for _, expected := range []string{
		"api.example.com {",
		"path /register /register/*",
		"uri strip_prefix /register",
		"reverse_proxy redbolt-7-identity:3000",
	} {
		if !strings.Contains(caddy, expected) {
			t.Fatalf("Caddyfile does not contain %q:\n%s", expected, caddy)
		}
	}
	if strings.Contains(caddy, "rewrite * /") {
		t.Fatalf("Caddyfile rewrites subpaths to / instead of preserving them:\n%s", caddy)
	}

	if err := applications.UpdateRouting(t.Context(), 7, 1, created.ID, application.RoutingInput{
		Path:        "/",
		ServiceName: "frontend",
		ServicePort: 8080,
		ServicePath: "/app",
	}); err != nil {
		t.Fatal(err)
	}
	if len(runner.reloads) != 2 {
		t.Fatalf("Caddy reloads after update = %d, want 2", len(runner.reloads))
	}
	caddy = readServiceFile(t, caddyPath)
	for _, expected := range []string{"example.com {", "path /*", "rewrite * /app{uri}", "reverse_proxy redbolt-7-frontend:8080"} {
		if !strings.Contains(caddy, expected) {
			t.Fatalf("updated Caddyfile does not contain %q:\n%s", expected, caddy)
		}
	}
	if strings.Contains(caddy, "api.example.com") || strings.Contains(caddy, "/register") {
		t.Fatalf("updated Caddyfile retained the previous route:\n%s", caddy)
	}

	if err := applications.DeleteRouting(t.Context(), 7, 1, created.ID); err != nil {
		t.Fatal(err)
	}
	if len(runner.reloads) != 3 {
		t.Fatalf("Caddy reloads after delete = %d, want 3", len(runner.reloads))
	}
	if caddy := readServiceFile(t, caddyPath); caddy != "# Routes managed by Redlaunch.\n" {
		t.Fatalf("Caddyfile after delete = %q, want managed header only", caddy)
	}
}

func TestRenderCaddyfileUsesPrefixMatchers(t *testing.T) {
	routings := []application.Routing{
		{ID: 1, DomainName: "example.com", Path: "/", ServiceName: "web", ServicePort: 80, ServicePath: "/"},
		{ID: 2, DomainName: "example.com", Path: "/api", ServiceName: "api", ServicePort: 3000, ServicePath: "/"},
		{ID: 3, DomainName: "example.com", Path: "/app", ServiceName: "frontend", ServicePort: 8080, ServicePath: "/app"},
	}
	got := renderCaddyfileWithSettings(routings, nil, defaultManagementPort, nil)

	// The site-root route must match subpaths such as /_app/immutable/*.js
	// and proxy them unchanged instead of returning an empty unmatched handle.
	if !strings.Contains(got, "@redlaunch_route_1 path /*\n") {
		t.Fatalf("root routing does not use a prefix matcher:\n%s", got)
	}
	routeOne := got[strings.Index(got, "@redlaunch_route_1"):]
	routeOne = routeOne[:strings.Index(routeOne, "}\n")]
	if strings.Contains(routeOne, "rewrite") || strings.Contains(routeOne, "uri ") {
		t.Fatalf("root identity routing must not rewrite the path:\n%s", routeOne)
	}

	for _, expected := range []string{
		"@redlaunch_route_2 path /api /api/*",
		"uri strip_prefix /api",
		"@redlaunch_route_3 path /app /app/*",
		`uri path_regexp ^/app($|/) /app$1`,
	} {
		if !strings.Contains(got, expected) {
			t.Fatalf("Caddyfile does not contain %q:\n%s", expected, got)
		}
	}
	if strings.Contains(got, "rewrite * /app\n") || strings.Contains(got, "rewrite * /\n") {
		t.Fatalf("Caddyfile discards routing subpaths instead of preserving them:\n%s", got)
	}
}

func TestApplicationsRedlaunchDomainsRefreshCaddy(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{}
	prepareRoutingProxy(t, root)
	applications, err := NewApplicationsWithOptions(repository, root, ApplicationsOptions{ManagementHTTPAddr: "127.0.0.1:9090"}, runner)
	if err != nil {
		t.Fatal(err)
	}

	created, err := applications.CreateRedlaunchDomain(t.Context(), " Admin.Example.COM ")
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != "admin.example.com" {
		t.Fatalf("created Redlaunch domain = %#v, want normalized name", created)
	}
	if len(repository.redlaunchDomains) != 1 {
		t.Fatalf("stored Redlaunch domains = %#v, want one domain", repository.redlaunchDomains)
	}
	if len(runner.reloads) != 1 {
		t.Fatalf("Caddy reloads after creating domain = %d, want 1", len(runner.reloads))
	}
	caddyPath := filepath.Join(root, coreDir, proxyDir, "Caddyfile")
	caddy := readServiceFile(t, caddyPath)
	for _, expected := range []string{"admin.example.com {", "handle {", "reverse_proxy http://host.docker.internal:9090"} {
		if !strings.Contains(caddy, expected) {
			t.Fatalf("Caddyfile does not contain %q:\n%s", expected, caddy)
		}
	}

	if _, err := applications.CreateRedlaunchDomain(t.Context(), "redlaunch.example.com"); err != nil {
		t.Fatal(err)
	}
	caddy = readServiceFile(t, caddyPath)
	for _, expected := range []string{"admin.example.com {", "redlaunch.example.com {"} {
		if !strings.Contains(caddy, expected) {
			t.Fatalf("Caddyfile does not contain %q:\n%s", expected, caddy)
		}
	}

	if err := applications.DeleteRedlaunchDomain(t.Context(), "admin.example.com"); err != nil {
		t.Fatal(err)
	}
	if len(repository.redlaunchDomains) != 1 {
		t.Fatalf("stored Redlaunch domains after deletion = %#v, want one domain", repository.redlaunchDomains)
	}
	if got := readServiceFile(t, caddyPath); strings.Contains(got, "admin.example.com {") {
		t.Fatalf("Caddyfile after deleting domain still contains admin host:\n%s", got)
	}

	if err := applications.DeleteRedlaunchDomain(t.Context(), "redlaunch.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, caddyPath); got != "# Routes managed by Redlaunch.\n" {
		t.Fatalf("Caddyfile after deleting all domains = %q, want managed header only", got)
	}
}

func TestApplicationsRedlaunchDomainsValidateAndRollBack(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &serviceRuntimeRunner{reloadErr: errors.New("Caddy unavailable")}
	prepareRoutingProxy(t, root)
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.CreateRedlaunchDomain(t.Context(), "   "); !errors.Is(err, application.ErrDomainNameRequired) {
		t.Fatalf("CreateRedlaunchDomain(blank) error = %v, want %v", err, application.ErrDomainNameRequired)
	}
	if _, err := applications.CreateRedlaunchDomain(t.Context(), "bad/domain"); !errors.Is(err, application.ErrDomainNameInvalid) {
		t.Fatalf("CreateRedlaunchDomain(invalid) error = %v, want %v", err, application.ErrDomainNameInvalid)
	}
	if _, err := applications.CreateRedlaunchDomain(t.Context(), "admin.example.com"); err == nil {
		t.Fatal("CreateRedlaunchDomain(Caddy failure) error = nil, want error")
	}
	if len(repository.redlaunchDomains) != 0 {
		t.Fatalf("Redlaunch domains after Caddy failure = %#v, want none", repository.redlaunchDomains)
	}
	if got := readServiceFile(t, filepath.Join(root, coreDir, proxyDir, "Caddyfile")); got != "# Routes managed by Redlaunch.\n" {
		t.Fatalf("Caddyfile after failed create = %q, want original contents", got)
	}
}

func TestApplicationsRoutingValidationAndCaddyFailureDoNotPersist(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		domains:      []application.Domain{{ID: 1, ApplicationID: 7, Name: "example.com"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "frontend"}},
	}
	runner := &serviceRuntimeRunner{reloadErr: errors.New("Caddy unavailable")}
	prepareRoutingProxy(t, root)
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.CreateRouting(t.Context(), 7, 1, application.RoutingInput{Path: "register", ServiceName: "frontend", ServicePath: "/"}); !errors.Is(err, application.ErrRoutingPathInvalid) {
		t.Fatalf("CreateRouting(invalid path) error = %v, want %v", err, application.ErrRoutingPathInvalid)
	}
	if len(repository.routings) != 0 {
		t.Fatalf("routings after validation failure = %#v, want none", repository.routings)
	}

	if _, err := applications.CreateRouting(t.Context(), 7, 1, application.RoutingInput{Path: "/", ServiceName: "frontend", ServicePath: "/"}); err == nil {
		t.Fatal("CreateRouting(Caddy failure) error = nil, want error")
	}
	if len(repository.routings) != 0 {
		t.Fatalf("routings after Caddy failure = %#v, want none", repository.routings)
	}
	if got := readServiceFile(t, filepath.Join(root, coreDir, proxyDir, "Caddyfile")); got != "# Routes managed by Redlaunch.\n" {
		t.Fatalf("Caddyfile after failed create = %q, want original contents", got)
	}
}

func prepareRoutingProxy(t *testing.T, root string) {
	t.Helper()
	directory := filepath.Join(root, coreDir, proxyDir)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	compose := "services:\n  proxy:\n    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n    volumes:\n      - caddy_data:/data\n      - caddy_config:/config\n      - ./Caddyfile:/etc/caddy/Caddyfile:ro\n"
	if err := os.WriteFile(filepath.Join(directory, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "Caddyfile"), []byte("# Routes managed by Redlaunch.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteManagedFileInPlacePreservesFileIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Caddyfile")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeManagedFileInPlace(path, "new\n", 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("writeManagedFileInPlace replaced the existing file")
	}
	if got := readServiceFile(t, path); got != "new\n" {
		t.Fatalf("file contents = %q, want new contents", got)
	}
}

func TestAddProxyHostGatewayUpgradesExistingCompose(t *testing.T) {
	compose := "services:\n  proxy:\n    image: caddy:2.11.4-alpine\n    ports:\n      - \"80:80\"\n"
	updated, changed, err := addProxyHostGateway(compose)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("addProxyHostGateway() changed = false, want true")
	}
	if !strings.Contains(updated, "  proxy:\n    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n    image:") {
		t.Fatalf("updated proxy Compose does not contain host gateway under proxy service:\n%s", updated)
	}

	unchanged, changed, err := addProxyHostGateway(updated)
	if err != nil {
		t.Fatal(err)
	}
	if changed || unchanged != updated {
		t.Fatalf("addProxyHostGateway(existing) = (%q, %t), want unchanged false", unchanged, changed)
	}
}

func TestApplicationsGetEnvironmentFilesReadsVariablesAndSecrets(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), []byte("# application settings\nAPP_NAME=Status page\nexport PASSWORD_LIKE_VARIABLE=visible-value\nEMPTY=\nPORT=8080 # local port\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile), []byte("API_TOKEN=super-secret\nDATABASE_URL=\"postgres://user:password@db/app\"\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	got, err := applications.GetEnvironmentFiles(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !got.VariablesAvailable || !got.SecretsAvailable {
		t.Fatalf("environment file availability = (%v, %v), want both available", got.VariablesAvailable, got.SecretsAvailable)
	}
	if len(got.Variables) != 4 {
		t.Fatalf("variables = %#v, want four parsed entries", got.Variables)
	}
	if got.Variables[0] != (application.EnvironmentVariable{Key: "APP_NAME", Value: "Status page"}) {
		t.Fatalf("first variable = %#v, want APP_NAME with value", got.Variables[0])
	}
	if got.Variables[1] != (application.EnvironmentVariable{Key: "PASSWORD_LIKE_VARIABLE", Value: "visible-value"}) {
		t.Fatalf("password-like variable = %#v, want unmasked value", got.Variables[1])
	}
	if got.Variables[2] != (application.EnvironmentVariable{Key: "EMPTY", Value: ""}) || got.Variables[3] != (application.EnvironmentVariable{Key: "PORT", Value: "8080"}) {
		t.Fatalf("remaining variables = %#v, want empty and inline-comment values", got.Variables[2:])
	}
	if len(got.Secrets) != 2 {
		t.Fatalf("secrets = %#v, want two parsed entries", got.Secrets)
	}
	for _, secret := range got.Secrets {
		if !secret.Sensitive {
			t.Fatalf("secret = %#v, want Sensitive=true", secret)
		}
	}
	if got.Secrets[0].Value != "super-secret" || got.Secrets[1].Value != "postgres://user:password@db/app" {
		t.Fatalf("secret values = %#v, want parsed values", got.Secrets)
	}
}

func TestApplicationsGetEnvironmentSecretValueReturnsSingleValue(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile), []byte("API_TOKEN=super-secret\nDATABASE_URL=\"postgres://user:password@db/app\"\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	value, err := applications.GetEnvironmentSecretValue(t.Context(), 7, "API_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if value != "super-secret" {
		t.Fatalf("secret value = %q, want super-secret", value)
	}

	value, err = applications.GetEnvironmentSecretValue(t.Context(), 7, "DATABASE_URL")
	if err != nil {
		t.Fatal(err)
	}
	if value != "postgres://user:password@db/app" {
		t.Fatalf("quoted secret value = %q, want parsed value", value)
	}

	if _, err := applications.GetEnvironmentSecretValue(t.Context(), 7, "MISSING"); !errors.Is(err, application.ErrEnvironmentVariableNotFound) {
		t.Fatalf("missing secret error = %v, want not-found", err)
	}
	if _, err := applications.GetEnvironmentSecretValue(t.Context(), 7, "invalid-name"); !errors.Is(err, application.ErrEnvironmentVariableNameInvalid) {
		t.Fatalf("invalid secret name error = %v, want invalid", err)
	}
}

func TestApplicationsGetEnvironmentSecretValueRejectsDuplicate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile), []byte("API_TOKEN=one\nAPI_TOKEN=two\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	if _, err := applications.GetEnvironmentSecretValue(t.Context(), 7, "API_TOKEN"); !errors.Is(err, application.ErrEnvironmentVariableDuplicate) {
		t.Fatalf("duplicate secret error = %v, want duplicate", err)
	}
}

func TestApplicationsUpdateEnvironmentVariablePreservesFileStructure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "\ufeff# application settings\r\nexport APP_NAME=Status page\r\nPORT=8080 # local port\r\nEMPTY=\r\n"
	if err := os.WriteFile(varsPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := applications.UpdateEnvironmentVariable(t.Context(), 7, "APP_NAME", "APP_TITLE", "New title #1"); err != nil {
		t.Fatal(err)
	}

	want := "\ufeff# application settings\r\nexport APP_TITLE=\"New title #1\"\r\nPORT=8080 # local port\r\nEMPTY=\r\n"
	if got := readServiceFile(t, varsPath); got != want {
		t.Fatalf("updated vars.env = %q, want %q", got, want)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("updated vars.env permissions = %o, want %o", got, 0o640)
	}
}

func TestApplicationsUnchangedDollarValuePreservesRawToken(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "# Compose escapes a literal dollar as two dollars.\nCOST=\"$$5\"\n"
	if err := os.WriteFile(varsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}

	// The editor displays the decoded literal "$5"; submitting it back is a
	// no-op that must preserve the raw token byte for byte.
	if err := applications.UpdateEnvironmentVariable(t.Context(), 7, "COST", "COST", "$5"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, varsPath); got != original {
		t.Fatalf("unchanged vars.env = %q, want exact original %q", got, original)
	}
}

func TestApplicationsUpdateEnvironmentVariableRejectsUnsafeOrAmbiguousUpdates(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "APP_NAME=Status page\nAPP_TITLE=Existing\n"
	if err := os.WriteFile(varsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		original    string
		updatedName string
		value       string
		wantErr     error
	}{
		{name: "duplicate name", original: "APP_NAME", updatedName: "APP_TITLE", value: "new", wantErr: application.ErrEnvironmentVariableAlreadyExists},
		{name: "missing variable", original: "MISSING", updatedName: "APP_NEW", value: "new", wantErr: application.ErrEnvironmentVariableNotFound},
		{name: "invalid name", original: "APP_NAME", updatedName: "../outside", value: "new", wantErr: application.ErrEnvironmentVariableNameInvalid},
		{name: "control character", original: "APP_NAME", updatedName: "APP_NEW", value: "line\nvalue", wantErr: application.ErrEnvironmentVariableValueInvalid},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if err := applications.UpdateEnvironmentVariable(t.Context(), 7, testCase.original, testCase.updatedName, testCase.value); !errors.Is(err, testCase.wantErr) {
				t.Fatalf("UpdateEnvironmentVariable() error = %v, want %v", err, testCase.wantErr)
			}
			if got := readServiceFile(t, varsPath); got != original {
				t.Fatalf("vars.env after rejected update = %q, want %q", got, original)
			}
		})
	}
}

func TestApplicationsAddEnvironmentVariableAppendsToVariablesFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	if err := os.WriteFile(varsPath, nil, envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := applications.AddEnvironmentVariable(t.Context(), 7, "APP_EMPTY", ""); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, varsPath); got != "APP_EMPTY=\"\"\n" {
		t.Fatalf("vars.env after adding to empty file = %q, want %q", got, "APP_EMPTY=\"\"\n")
	}

	original := "\ufeff# application settings\r\nAPP_NAME=Status page"
	if err := os.Chmod(varsPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(varsPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "API_TOKEN=keep-me\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.AddEnvironmentVariable(t.Context(), 7, "APP_TITLE", "New title #1"); err != nil {
		t.Fatal(err)
	}

	want := "\ufeff# application settings\r\nAPP_NAME=Status page\r\nAPP_TITLE=\"New title #1\"\r\n"
	if got := readServiceFile(t, varsPath); got != want {
		t.Fatalf("vars.env after add = %q, want %q", got, want)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("vars.env permissions after add = %o, want %o", got, 0o640)
	}
	if got := readServiceFile(t, secretsPath); got != secrets {
		t.Fatalf("secrets.env after add = %q, want unchanged contents", got)
	}
}

func TestApplicationsAddEnvironmentVariableRejectsDuplicateAndUnsafeValues(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "APP_NAME=Status page\n"
	if err := os.WriteFile(varsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		value   string
		wantErr error
	}{
		{name: "duplicate", value: "new", wantErr: application.ErrEnvironmentVariableAlreadyExists},
		{name: "invalid name", value: "new", wantErr: application.ErrEnvironmentVariableNameInvalid},
		{name: "control character", value: "line\nvalue", wantErr: application.ErrEnvironmentVariableValueInvalid},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			name := "APP_NAME"
			if testCase.name == "invalid name" {
				name = "../outside"
			} else if testCase.name == "control character" {
				name = "APP_NEW"
			}
			if err := applications.AddEnvironmentVariable(t.Context(), 7, name, testCase.value); !errors.Is(err, testCase.wantErr) {
				t.Fatalf("AddEnvironmentVariable() error = %v, want %v", err, testCase.wantErr)
			}
			if got := readServiceFile(t, varsPath); got != original {
				t.Fatalf("vars.env after rejected add = %q, want %q", got, original)
			}
		})
	}
}

func TestApplicationsDeleteEnvironmentVariablePreservesFileStructure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "\ufeff# application settings\r\nexport APP_NAME=Status page\r\nPORT=8080 # local port\r\nEMPTY=\r\n"
	if err := os.WriteFile(varsPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "API_TOKEN=keep-me\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteEnvironmentVariable(t.Context(), 7, "APP_NAME"); err != nil {
		t.Fatal(err)
	}

	want := "\ufeff# application settings\r\nPORT=8080 # local port\r\nEMPTY=\r\n"
	if got := readServiceFile(t, varsPath); got != want {
		t.Fatalf("deleted vars.env = %q, want %q", got, want)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("deleted vars.env permissions = %o, want %o", got, 0o640)
	}
	if got := readServiceFile(t, secretsPath); got != secrets {
		t.Fatalf("secrets.env after delete = %q, want unchanged contents", got)
	}
}

func TestApplicationsDeleteEnvironmentVariableRejectsUnsafeOrAmbiguousDeletes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)

	tests := []struct {
		name     string
		contents string
		target   string
		wantErr  error
	}{
		{name: "missing variable", contents: "APP_NAME=Status page\n", target: "MISSING", wantErr: application.ErrEnvironmentVariableNotFound},
		{name: "invalid name", contents: "APP_NAME=Status page\n", target: "../outside", wantErr: application.ErrEnvironmentVariableNameInvalid},
		{name: "duplicate variable", contents: "APP_NAME=one\nAPP_NAME=two\n", target: "APP_NAME", wantErr: application.ErrEnvironmentVariableDuplicate},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if err := os.WriteFile(varsPath, []byte(testCase.contents), envFileMode); err != nil {
				t.Fatal(err)
			}
			if err := applications.DeleteEnvironmentVariable(t.Context(), 7, testCase.target); !errors.Is(err, testCase.wantErr) {
				t.Fatalf("DeleteEnvironmentVariable() error = %v, want %v", err, testCase.wantErr)
			}
			if got := readServiceFile(t, varsPath); got != testCase.contents {
				t.Fatalf("vars.env after rejected delete = %q, want %q", got, testCase.contents)
			}
		})
	}
}

func TestApplicationsMoveEnvironmentVariableToSecretsPreservesFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	vars := "\ufeff# application settings\r\nexport APP_NAME=Status page\r\nPORT=8080 # local port\r\n"
	if err := os.WriteFile(varsPath, []byte(vars), 0o640); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "# application secrets\nAPI_TOKEN=keep-me\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := applications.MoveEnvironmentVariableToSecrets(t.Context(), 7, "APP_NAME"); err != nil {
		t.Fatal(err)
	}

	wantVars := "\ufeff# application settings\r\nPORT=8080 # local port\r\n"
	if got := readServiceFile(t, varsPath); got != wantVars {
		t.Fatalf("vars.env after move = %q, want %q", got, wantVars)
	}
	wantSecrets := "# application secrets\nAPI_TOKEN=keep-me\nAPP_NAME=Status page\n"
	if got := readServiceFile(t, secretsPath); got != wantSecrets {
		t.Fatalf("secrets.env after move = %q, want %q", got, wantSecrets)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("vars.env permissions after move = %o, want %o", got, 0o640)
	}
	if got := serviceFilePermissions(t, secretsPath); got != 0o600 {
		t.Fatalf("secrets.env permissions after move = %o, want %o", got, 0o600)
	}
}

func TestApplicationsMoveEnvironmentVariablePreservesInterpolationToken(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	if err := os.WriteFile(varsPath, []byte("BASE=https://example.test\nTARGET=${BASE}/api # preserve this note\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte("# application secrets\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.MoveEnvironmentVariableToSecrets(t.Context(), 7, "TARGET"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, varsPath); got != "BASE=https://example.test\n" {
		t.Fatalf("vars.env after interpolation move = %q", got)
	}
	if got := readServiceFile(t, secretsPath); got != "# application secrets\nTARGET=${BASE}/api # preserve this note\n" {
		t.Fatalf("secrets.env after interpolation move = %q, want raw interpolation token and comment", got)
	}
}

func TestApplicationsUpdateEnvironmentVariableRenamePreservesToken(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	original := "BASE=https://example.test\nTARGET=\"${BASE}/api\" # keep token\n"
	if err := os.WriteFile(varsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.UpdateEnvironmentVariable(t.Context(), 7, "TARGET", "PUBLIC_URL", "${BASE}/api"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, varsPath); got != "BASE=https://example.test\nPUBLIC_URL=\"${BASE}/api\" # keep token\n" {
		t.Fatalf("renamed vars.env = %q, want original token and comment preserved", got)
	}
}

func TestApplicationsMoveEnvironmentVariableToSecretsRejectsExistingSecret(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	vars := "APP_NAME=Status page\n"
	if err := os.WriteFile(varsPath, []byte(vars), envFileMode); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "APP_NAME=already-secret\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.MoveEnvironmentVariableToSecrets(t.Context(), 7, "APP_NAME"); !errors.Is(err, application.ErrEnvironmentVariableAlreadyExists) {
		t.Fatalf("MoveEnvironmentVariableToSecrets() error = %v, want %v", err, application.ErrEnvironmentVariableAlreadyExists)
	}
	if got := readServiceFile(t, varsPath); got != vars {
		t.Fatalf("vars.env after rejected move = %q, want %q", got, vars)
	}
	if got := readServiceFile(t, secretsPath); got != secrets {
		t.Fatalf("secrets.env after rejected move = %q, want %q", got, secrets)
	}
}

func TestApplicationsMoveEnvironmentSecretToVariablesPreservesFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "\ufeff# application secrets\r\nexport API_TOKEN=Secret value\r\nKEEP=unchanged # keep this comment\r\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	vars := "# application settings\nAPP_NAME=Status page\n"
	if err := os.WriteFile(varsPath, []byte(vars), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := applications.MoveEnvironmentSecretToVariables(t.Context(), 7, "API_TOKEN"); err != nil {
		t.Fatal(err)
	}

	wantSecrets := "\ufeff# application secrets\r\nKEEP=unchanged # keep this comment\r\n"
	if got := readServiceFile(t, secretsPath); got != wantSecrets {
		t.Fatalf("secrets.env after move = %q, want %q", got, wantSecrets)
	}
	wantVars := "# application settings\nAPP_NAME=Status page\nAPI_TOKEN=Secret value\n"
	if got := readServiceFile(t, varsPath); got != wantVars {
		t.Fatalf("vars.env after move = %q, want %q", got, wantVars)
	}
	if got := serviceFilePermissions(t, secretsPath); got != 0o600 {
		t.Fatalf("secrets.env permissions after move = %o, want %o", got, 0o600)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("vars.env permissions after move = %o, want %o", got, 0o640)
	}
}

func TestApplicationsMoveEnvironmentSecretToVariablesRejectsExistingVariable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	secrets := "API_TOKEN=Secret value\n"
	if err := os.WriteFile(secretsPath, []byte(secrets), envFileMode); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	vars := "API_TOKEN=already-variable\n"
	if err := os.WriteFile(varsPath, []byte(vars), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.MoveEnvironmentSecretToVariables(t.Context(), 7, "API_TOKEN"); !errors.Is(err, application.ErrEnvironmentVariableAlreadyExists) {
		t.Fatalf("MoveEnvironmentSecretToVariables() error = %v, want %v", err, application.ErrEnvironmentVariableAlreadyExists)
	}
	if got := readServiceFile(t, secretsPath); got != secrets {
		t.Fatalf("secrets.env after rejected move = %q, want %q", got, secrets)
	}
	if got := readServiceFile(t, varsPath); got != vars {
		t.Fatalf("vars.env after rejected move = %q, want %q", got, vars)
	}
}

func TestApplicationsUpdateEnvironmentSecretPreservesFileStructure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	original := "\ufeff# application secrets\r\nexport API_TOKEN=old-value\r\nKEEP=unchanged # keep this comment\r\n"
	if err := os.WriteFile(secretsPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	vars := "APP_NAME=Status page\n"
	if err := os.WriteFile(varsPath, []byte(vars), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.UpdateEnvironmentSecret(t.Context(), 7, "API_TOKEN", "API_KEY", "new secret #1"); err != nil {
		t.Fatal(err)
	}

	want := "\ufeff# application secrets\r\nexport API_KEY=\"new secret #1\"\r\nKEEP=unchanged # keep this comment\r\n"
	if got := readServiceFile(t, secretsPath); got != want {
		t.Fatalf("updated secrets.env = %q, want %q", got, want)
	}
	if got := serviceFilePermissions(t, secretsPath); got != 0o640 {
		t.Fatalf("updated secrets.env permissions = %o, want %o", got, 0o640)
	}
	if got := readServiceFile(t, varsPath); got != vars {
		t.Fatalf("vars.env after secret update = %q, want unchanged contents %q", got, vars)
	}
}

func TestApplicationsUpdateEnvironmentSecretCanRenameWithoutReplacingValue(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	original := "export API_TOKEN='old value #1' # keep\n"
	if err := os.WriteFile(secretsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), nil, envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.UpdateEnvironmentSecretValue(t.Context(), 7, "API_TOKEN", "API_KEY", "", false); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, secretsPath); got != "export API_KEY='old value #1' # keep\n" {
		t.Fatalf("renamed secrets.env = %q, want original value token preserved", got)
	}
}

func TestApplicationsUpdateEnvironmentSecretCanClearValueExplicitly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	if err := os.WriteFile(secretsPath, []byte("API_TOKEN=old\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), nil, envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.UpdateEnvironmentSecretValue(t.Context(), 7, "API_TOKEN", "API_TOKEN", "", true); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, secretsPath); got != "API_TOKEN=\"\"\n" {
		t.Fatalf("cleared secrets.env = %q, want explicit empty value", got)
	}
}

func TestApplicationsAddAndDeleteEnvironmentSecret(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	if err := os.WriteFile(secretsPath, []byte("# managed secrets\nEXISTING=keep\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := applications.AddEnvironmentSecret(t.Context(), 7, "API_TOKEN", "generated-value"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, secretsPath); got != "# managed secrets\nEXISTING=keep\nAPI_TOKEN=generated-value\n" {
		t.Fatalf("secrets.env after add = %q, want appended secret", got)
	}
	if got := serviceFilePermissions(t, secretsPath); got != 0o640 {
		t.Fatalf("secrets.env permissions after add = %o, want %o", got, 0o640)
	}

	if err := applications.DeleteEnvironmentSecret(t.Context(), 7, "EXISTING"); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, secretsPath); got != "# managed secrets\nAPI_TOKEN=generated-value\n" {
		t.Fatalf("secrets.env after delete = %q, want remaining secret", got)
	}
}

func TestApplicationsEnvironmentSecretRejectsUnsafeUpdates(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, secretsEnvFile)
	original := "API_TOKEN=keep\n"
	if err := os.WriteFile(secretsPath, []byte(original), envFileMode); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		original    string
		updatedName string
		value       string
		wantErr     error
	}{
		{name: "invalid original name", original: "../outside", updatedName: "API_KEY", value: "new", wantErr: application.ErrEnvironmentVariableNameInvalid},
		{name: "invalid updated name", original: "API_TOKEN", updatedName: "../outside", value: "new", wantErr: application.ErrEnvironmentVariableNameInvalid},
		{name: "control character", original: "API_TOKEN", updatedName: "API_KEY", value: "line\nvalue", wantErr: application.ErrEnvironmentVariableValueInvalid},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if err := applications.UpdateEnvironmentSecret(t.Context(), 7, testCase.original, testCase.updatedName, testCase.value); !errors.Is(err, testCase.wantErr) {
				t.Fatalf("UpdateEnvironmentSecret() error = %v, want %v", err, testCase.wantErr)
			}
			if got := readServiceFile(t, secretsPath); got != original {
				t.Fatalf("secrets.env after rejected update = %q, want %q", got, original)
			}
		})
	}
}

func TestApplicationsImportEnvironmentFilesMergesSelectedFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	if err := os.WriteFile(varsPath, []byte("OLD=value\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte("OLD_SECRET=old\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	variables := "# imported variables\r\nexport APP_NAME=Status page\r\nPORT=8080 # local port\r\n"
	secrets := "# imported secrets\nAPI_TOKEN=super-secret\n"
	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Variables:         []byte(variables),
		VariablesProvided: true,
		Secrets:           []byte(secrets),
		SecretsProvided:   true,
	}); err != nil {
		t.Fatal(err)
	}
	wantVars := "OLD=value\nAPP_NAME=\"Status page\"\nPORT=8080 # local port\n"
	if got := readServiceFile(t, varsPath); got != wantVars {
		t.Fatalf("vars.env after import = %q, want merged contents %q", got, wantVars)
	}
	wantSecrets := "OLD_SECRET=old\nAPI_TOKEN=super-secret\n"
	if got := readServiceFile(t, secretsPath); got != wantSecrets {
		t.Fatalf("secrets.env after import = %q, want merged contents %q", got, wantSecrets)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("vars.env permissions after import = %o, want existing permissions", got)
	}
	if got := serviceFilePermissions(t, secretsPath); got != envFileMode {
		t.Fatalf("secrets.env permissions after import = %o, want existing permissions", got)
	}

	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Variables:         []byte("APP_NAME=updated\n"),
		VariablesProvided: true,
	}); err != nil {
		t.Fatal(err)
	}
	wantVars = "OLD=value\nAPP_NAME=updated\nPORT=8080 # local port\n"
	if got := readServiceFile(t, varsPath); got != wantVars {
		t.Fatalf("vars.env after variables-only import = %q, want merged contents %q", got, wantVars)
	}
	if got := readServiceFile(t, secretsPath); got != wantSecrets {
		t.Fatalf("secrets.env after variables-only import = %q, want unchanged contents", got)
	}
}

func TestApplicationsImportEnvironmentFilesCreatesBothFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Secrets:         []byte("API_TOKEN=secret\n"),
		SecretsProvided: true,
	}); err != nil {
		t.Fatal(err)
	}

	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	if got := readServiceFile(t, varsPath); got != "" {
		t.Fatalf("created vars.env = %q, want empty file", got)
	}
	if got := readServiceFile(t, secretsPath); got != "API_TOKEN=secret\n" {
		t.Fatalf("created secrets.env = %q, want uploaded contents", got)
	}
	for _, path := range []string{varsPath, secretsPath} {
		if got := serviceFilePermissions(t, path); got != envFileMode {
			t.Fatalf("created environment file %s permissions = %o, want %o", path, got, envFileMode)
		}
	}
}

func TestApplicationsImportEnvironmentFilesRejectsInvalidInputWithoutChangingFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	originalVars := "KEEP=variable\n"
	originalSecrets := "KEEP_SECRET=secret\n"
	if err := os.WriteFile(varsPath, []byte(originalVars), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte(originalSecrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	for _, contents := range [][]byte{
		[]byte("BROKEN=\"unterminated\n"),
		[]byte("DUPLICATE=one\nDUPLICATE=two\n"),
	} {
		err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
			Variables:         []byte("NEW=value\n"),
			VariablesProvided: true,
			Secrets:           contents,
			SecretsProvided:   true,
		})
		if !errors.Is(err, application.ErrEnvironmentImportInvalid) {
			t.Fatalf("ImportEnvironmentFiles() error = %v, want invalid environment file", err)
		}
		if got := readServiceFile(t, varsPath); got != originalVars {
			t.Fatalf("vars.env after rejected import = %q, want unchanged contents", got)
		}
		if got := readServiceFile(t, secretsPath); got != originalSecrets {
			t.Fatalf("secrets.env after rejected import = %q, want unchanged contents", got)
		}
	}

	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{}); !errors.Is(err, application.ErrEnvironmentImportFileRequired) {
		t.Fatalf("empty ImportEnvironmentFiles() error = %v, want required-file error", err)
	}
	tooLarge := strings.Repeat("A", application.MaxEnvironmentFileSize+1)
	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Variables:         []byte(tooLarge),
		VariablesProvided: true,
	}); !errors.Is(err, application.ErrEnvironmentImportFileTooLarge) {
		t.Fatalf("oversized ImportEnvironmentFiles() error = %v, want too-large error", err)
	}
}

func TestApplicationsImportEnvironmentFilesMergeKeepsOverwritesAndAdds(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	originalVars := "# keep this\nKEEP=old\nOVERWRITE=old # keep comment\nexport PREFIXED=old\n"
	originalSecrets := "# keep secrets\nKEEP_SECRET=old\nOVERWRITE_SECRET=old\n"
	if err := os.WriteFile(varsPath, []byte(originalVars), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte(originalSecrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Variables:         []byte("OVERWRITE=new\nPREFIXED=new\nADDED=value # new note\n"),
		VariablesProvided: true,
		Secrets:           []byte("OVERWRITE_SECRET=new-secret\nADDED_SECRET=secret\n"),
		SecretsProvided:   true,
	}); err != nil {
		t.Fatal(err)
	}
	wantVars := "# keep this\nKEEP=old\nOVERWRITE=new # keep comment\nexport PREFIXED=new\nADDED=value # new note\n"
	if got := readServiceFile(t, varsPath); got != wantVars {
		t.Fatalf("vars.env after merge = %q, want %q", got, wantVars)
	}
	wantSecrets := "# keep secrets\nKEEP_SECRET=old\nOVERWRITE_SECRET=new-secret\nADDED_SECRET=secret\n"
	if got := readServiceFile(t, secretsPath); got != wantSecrets {
		t.Fatalf("secrets.env after merge = %q, want %q", got, wantSecrets)
	}
}

func TestApplicationsImportEnvironmentFilesEmptyImportKeepsExisting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(directory, varsEnvFile)
	secretsPath := filepath.Join(directory, secretsEnvFile)
	originalVars := "KEEP=variable\n"
	originalSecrets := "KEEP_SECRET=secret\n"
	if err := os.WriteFile(varsPath, []byte(originalVars), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte(originalSecrets), envFileMode); err != nil {
		t.Fatal(err)
	}

	if err := applications.ImportEnvironmentFiles(t.Context(), 7, application.EnvironmentFileImportInput{
		Variables:         []byte{},
		VariablesProvided: true,
		Secrets:           []byte("# only a comment\n\n"),
		SecretsProvided:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, varsPath); got != originalVars {
		t.Fatalf("vars.env after empty merge = %q, want unchanged %q", got, originalVars)
	}
	if got := readServiceFile(t, secretsPath); got != originalSecrets {
		t.Fatalf("secrets.env after comment-only merge = %q, want unchanged %q", got, originalSecrets)
	}
	if got := serviceFilePermissions(t, varsPath); got != 0o640 {
		t.Fatalf("vars.env permissions after empty merge = %o, want unchanged", got)
	}
}

func TestApplicationsGetEnvironmentFilesRejectsSymlinkedEnvironmentFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile+".outside"), []byte("API_TOKEN=super-secret\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretsEnvFile+".outside", filepath.Join(directory, secretsEnvFile)); err != nil {
		t.Fatal(err)
	}

	if _, err := applications.GetEnvironmentFiles(t.Context(), 7); err == nil {
		t.Fatal("GetEnvironmentFiles() error = nil, want symlink rejection")
	}
}

func TestApplicationsListServicesEnrichesDockerRuntimeDetails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services: []application.Service{{
			ID:            1,
			ApplicationID: 7,
			Name:          "db",
			Type:          application.ServiceTypePostgreSQL,
			CreatedAt:     time.Date(2026, time.August, 30, 7, 20, 0, 0, time.UTC),
		}},
	}
	runner := &serviceRuntimeRunner{runtime: []compose.ServiceRuntime{{
		ServiceName:   "db",
		ContainerName: "redbolt-7-db",
		CreatedAt:     time.Date(2026, time.August, 30, 7, 25, 29, 0, time.UTC),
		Status:        "Up 9 minutes",
		Ports:         "5432/tcp",
	}}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}

	services, err := applications.ListServices(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 1 {
		t.Fatalf("ListServices() returned %d services, want 1", len(services))
	}
	got := services[0]
	if got.ContainerName != "redbolt-7-db" || !got.ContainerCreatedAt.Equal(runner.runtime[0].CreatedAt) || got.Status != "Up 9 minutes" || got.Ports != "5432/tcp" {
		t.Fatalf("ListServices() runtime = %#v, want Docker runtime details", got)
	}
	wantDirectory := filepath.Join(root, applicationsDir, "status-page")
	if runner.projectDir != wantDirectory {
		t.Fatalf("runtime inspection directory = %q, want %q", runner.projectDir, wantDirectory)
	}
}

func TestApplicationsGetProxyDetailsIncludesRuntimeAndRoutedDomainMappings(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{
			{ID: 7, Name: "Status page"},
			{ID: 8, Name: "Admin"},
		},
		routings: []application.Routing{
			{ID: 1, ApplicationID: 7, DomainName: "example.com", Path: "/", ServiceName: "web", ServicePath: "/"},
			{ID: 2, ApplicationID: 7, DomainName: "example.com", Subdomain: "api", Path: "/v1", ServiceName: "api", ServicePath: "/api"},
			{ID: 3, ApplicationID: 8, DomainName: "admin.example.com", Path: "/admin", ServiceName: "dashboard", ServicePath: "/"},
		},
	}
	runner := &serviceRuntimeRunner{runtime: []compose.ServiceRuntime{
		{
			ServiceName:   "proxy",
			ContainerName: "redbolt-proxy",
			CreatedAt:     time.Date(2026, time.August, 30, 7, 25, 29, 0, time.UTC),
			Status:        "Up 9 minutes",
			Image:         "caddy:2.11.4-alpine",
			Ports:         "0.0.0.0:80->80/tcp, [::]:443->443/tcp",
		},
	}, logs: "proxy started\n"}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	details, err := applications.GetProxyDetails(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if details.ContainerName != "redbolt-proxy" || details.ImageName != "caddy:2.11.4-alpine" || details.Status != "Up 9 minutes" || details.Ports == "" {
		t.Fatalf("GetProxyDetails() runtime = %#v, want proxy runtime details", details)
	}
	wantCreatedAt := time.Date(2026, time.August, 30, 7, 25, 29, 0, time.UTC)
	if !details.CreatedAt.Equal(wantCreatedAt) {
		t.Fatalf("GetProxyDetails() CreatedAt = %s, want %s", details.CreatedAt, wantCreatedAt)
	}
	if !details.LogsAvailable || details.Logs != "proxy started\n" || runner.logsTail != application.ProxyLogLineLimit {
		t.Fatalf("GetProxyDetails() logs = (%v, %q), tail = %d, want bounded proxy logs", details.LogsAvailable, details.Logs, runner.logsTail)
	}
	wantDomains := []application.ProxyDomain{
		{Name: "example.com", ApplicationName: "Status page", RequestPath: "/", MappedService: "web", MappedPath: "/"},
		{Name: "api.example.com", ApplicationName: "Status page", RequestPath: "/v1", MappedService: "api", MappedPath: "/api"},
		{Name: "admin.example.com", ApplicationName: "Admin", RequestPath: "/admin", MappedService: "dashboard", MappedPath: "/"},
	}
	if !reflect.DeepEqual(details.Domains, wantDomains) {
		t.Fatalf("GetProxyDetails() domains = %#v, want %#v", details.Domains, wantDomains)
	}
	wantDirectory := filepath.Join(root, coreDir, proxyDir)
	if runner.projectDir != wantDirectory {
		t.Fatalf("proxy runtime inspection directory = %q, want %q", runner.projectDir, wantDirectory)
	}
}

func TestApplicationsProxyActionsUseTheManagedProxyService(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	runner := &serviceRuntimeRunner{}
	applications, err := NewApplications(&applicationRepositoryStub{}, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	for _, testCase := range []struct {
		name   string
		action func(context.Context) error
		want   string
	}{
		{name: "start", action: applications.StartProxy, want: "start"},
		{name: "stop", action: applications.StopProxy, want: "stop"},
		{name: "restart", action: applications.RestartProxy, want: "restart"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := testCase.action(t.Context()); err != nil {
				t.Fatal(err)
			}
			if runner.action != testCase.want || runner.service != proxyDir {
				t.Fatalf("proxy action = (%q, %q), want (%q, %q)", runner.action, runner.service, testCase.want, proxyDir)
			}
			wantDirectory := filepath.Join(root, coreDir, proxyDir)
			if runner.projectDir != wantDirectory {
				t.Fatalf("proxy action directory = %q, want %q", runner.projectDir, wantDirectory)
			}
		})
	}
}

func TestApplicationsGetProxyFullLogsUsesCompatibilityInspector(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	runner := &serviceRuntimeRunner{allLogs: "old line\nnew line\n"}
	applications, err := NewApplications(&applicationRepositoryStub{}, root, runner)
	if err != nil {
		t.Fatal(err)
	}

	logs, err := applications.GetProxyFullLogs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if logs != "old line\nnew line\n" || !runner.allLogsCalled {
		t.Fatalf("GetProxyFullLogs() = (%q, called=%t), want all runner logs", logs, runner.allLogsCalled)
	}
	wantDirectory := filepath.Join(root, coreDir, proxyDir)
	if runner.projectDir != wantDirectory {
		t.Fatalf("full proxy logs directory = %q, want %q", runner.projectDir, wantDirectory)
	}
}

func TestApplicationsGetServiceDetailsIncludesRuntimeAndLogsWithoutEnvironmentResolution(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db", CreatedAt: time.Date(2026, time.August, 30, 7, 20, 0, 0, time.UTC)}},
	}
	runner := &serviceRuntimeRunner{
		runtime: []compose.ServiceRuntime{{
			ServiceName:   "db",
			ContainerName: "redbolt-7-db",
			CreatedAt:     time.Date(2026, time.August, 30, 7, 25, 29, 0, time.UTC),
			Status:        "Up 9 minutes",
			Ports:         "5432/tcp",
		}},
		logs: "database system is ready\n",
		environment: []compose.EnvironmentVariable{
			{Key: "POSTGRES_PASSWORD", Value: "server-secret"},
			{Key: "POSTGRES_DB", Value: "status"},
		},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}

	details, err := applications.GetServiceDetails(t.Context(), 7, "db")
	if err != nil {
		t.Fatal(err)
	}
	if details.Service.ContainerName != "redbolt-7-db" || details.Service.Status != "Up 9 minutes" || details.Service.Ports != "5432/tcp" {
		t.Fatalf("service details runtime = %#v, want Docker runtime details", details.Service)
	}
	if !details.LogsAvailable || details.Logs != "database system is ready\n" || runner.logsTail != application.ServiceLogLineLimit {
		t.Fatalf("service details logs = (%v, %q), tail = %d, want available logs and tail %d", details.LogsAvailable, details.Logs, runner.logsTail, application.ServiceLogLineLimit)
	}
	if details.EnvironmentAvailable || len(details.Environment) != 0 || runner.environmentCalls != 0 {
		t.Fatalf("service details environment = (%v, %#v), calls = %d, want no resolved environment", details.EnvironmentAvailable, details.Environment, runner.environmentCalls)
	}
}

func TestApplicationsProjectLockDoesNotBlockUnrelatedApplication(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{
			{ID: 1, Name: "First", FolderName: "first"},
			{ID: 2, Name: "Second", FolderName: "second"},
		},
		services: []application.Service{
			{ID: 1, ApplicationID: 1, Name: "web"},
			{ID: 2, ApplicationID: 2, Name: "web"},
		},
	}
	runner := &blockingServiceRuntimeRunner{
		blockedPath: "first",
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	for _, folderName := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(root, applicationsDir, folderName), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := applications.ListServices(context.Background(), 1)
		firstDone <- err
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("slow application inspection did not start")
	}

	secondDone := make(chan error, 1)
	go func() {
		_, err := applications.ListServices(context.Background(), 2)
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("unrelated application inspection error = %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("slow application inspection blocked an unrelated application")
	}

	close(runner.release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestApplicationsGetServiceFullLogsUsesCompatibilityInspector(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	runner := &serviceRuntimeRunner{allLogs: "oldest line\nnewest line\n"}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}

	logs, err := applications.GetServiceFullLogs(t.Context(), 7, "db")
	if err != nil {
		t.Fatal(err)
	}
	if logs != runner.allLogs || !runner.allLogsCalled {
		t.Fatalf("GetServiceFullLogs() = (%q, called=%t), want complete runner logs", logs, runner.allLogsCalled)
	}
	wantDirectory := filepath.Join(root, applicationsDir, "status-page")
	if runner.projectDir != wantDirectory {
		t.Fatalf("full service logs directory = %q, want %q", runner.projectDir, wantDirectory)
	}
}

func TestApplicationsGetServiceDetailsRejectsUnknownService(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.GetServiceDetails(t.Context(), 7, "web"); !errors.Is(err, application.ErrServiceNotFound) {
		t.Fatalf("GetServiceDetails(unknown) error = %v, want %v", err, application.ErrServiceNotFound)
	}
	if _, err := applications.GetServiceDetails(t.Context(), 7, "../outside"); !errors.Is(err, application.ErrServiceNameInvalid) {
		t.Fatalf("GetServiceDetails(traversal) error = %v, want %v", err, application.ErrServiceNameInvalid)
	}
}

func TestApplicationsControlsRegisteredServices(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		action string
		run    func(*Applications) error
	}{
		{name: "start", action: "up", run: func(applications *Applications) error {
			return applications.StartService(context.Background(), 7, "db")
		}},
		{name: "stop", action: "stop", run: func(applications *Applications) error {
			return applications.StopService(context.Background(), 7, "db")
		}},
		{name: "restart", action: "restart", run: func(applications *Applications) error {
			return applications.RestartService(context.Background(), 7, "db")
		}},
		{name: "run once", action: "run", run: func(applications *Applications) error {
			return applications.RunServiceOnce(context.Background(), 7, "db")
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			repository := &applicationRepositoryStub{
				applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
				services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
			}
			runner := &serviceRuntimeRunner{}
			applications, err := NewApplications(repository, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, applicationsDir, "status-page")
			if err := os.Mkdir(directory, 0o750); err != nil {
				t.Fatal(err)
			}

			if err := testCase.run(applications); err != nil {
				t.Fatal(err)
			}
			if runner.action != testCase.action || runner.service != "db" || runner.projectDir != directory {
				t.Fatalf("service action = (%q, %q, %q), want (%q, db, %q)", runner.action, runner.service, runner.projectDir, testCase.action, directory)
			}
		})
	}
}

func TestApplicationsRunServiceOnceWithParametersPassesValuesAndReturnsResult(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "migrate"}},
	}
	runner := &serviceRuntimeRunner{oneOffResult: compose.OneOffRunResult{
		ExitCode: 0,
		Stdout:   "migration complete\n",
		Stderr:   "warning\n",
		Duration: time.Second,
	}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	parameters := application.OneOffRunParameters{
		Args: []string{"--database-name", "example", "--confirm"},
		Env:  map[string]string{"NODE_ENV": "development"},
	}
	result, err := applications.RunServiceOnceWithParameters(context.Background(), 7, "migrate", parameters)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "migration complete\n" || result.Stderr != "warning\n" || result.ExitCode != 0 {
		t.Fatalf("result = %+v, want captured output", result)
	}
	if strings.Join(runner.oneOffParameters.Args, "\x00") != strings.Join(parameters.Args, "\x00") || runner.oneOffParameters.Env["NODE_ENV"] != "development" {
		t.Fatalf("one-off parameters = %#v, want %#v", runner.oneOffParameters, parameters)
	}
	if runner.service != "migrate" || runner.projectDir != directory {
		t.Fatalf("one-off target = (%q, %q), want (%q, migrate)", runner.projectDir, runner.service, directory)
	}
}

func TestApplicationsRunServiceOnceWithoutParametersKeepsEmptyValues(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "migrate"}},
	}
	runner := &serviceRuntimeRunner{oneOffResult: compose.OneOffRunResult{ExitCode: 0, Stdout: "legacy output"}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := applications.RunServiceOnce(context.Background(), 7, "migrate"); err != nil {
		t.Fatal(err)
	}
	if len(runner.oneOffParameters.Args) != 0 || len(runner.oneOffParameters.Env) != 0 {
		t.Fatalf("legacy RunServiceOnce parameters = %#v, want empty", runner.oneOffParameters)
	}
	if runner.action != "run" || runner.service != "migrate" {
		t.Fatalf("legacy run action = (%q, %q), want (run, migrate)", runner.action, runner.service)
	}
}

func TestApplicationsRunServiceOnceRejectsInvalidParametersBeforeRunner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "migrate"}},
	}
	runner := &serviceRuntimeRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err = applications.RunServiceOnceWithParameters(context.Background(), 7, "migrate", application.OneOffRunParameters{
		Env: map[string]string{"PATH": "/tmp"},
	})
	if !errors.Is(err, application.ErrOneOffRunEnvironmentKeyNotAllowed) {
		t.Fatalf("RunServiceOnceWithParameters(invalid) error = %v, want allowlist error", err)
	}
	if runner.action != "" {
		t.Fatalf("runner action = %q, want no action", runner.action)
	}
}

func TestApplicationsRunServiceOnceReturnsResultOnRunnerFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "migrate"}},
	}
	runner := &serviceRuntimeRunner{
		actionErr:    errors.New("compose failed"),
		oneOffResult: compose.OneOffRunResult{ExitCode: 2, Stdout: "partial", Stderr: "failure"},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}
	result, err := applications.RunServiceOnceWithParameters(context.Background(), 7, "migrate", application.OneOffRunParameters{})
	if err == nil {
		t.Fatal("RunServiceOnceWithParameters() error = nil, want runner failure")
	}
	if result.ExitCode != 2 || result.Stdout != "partial" || result.Stderr != "failure" {
		t.Fatalf("result = %+v, want captured failure output", result)
	}
}

func TestApplicationsStartFallsBackToStartWithoutUpService(t *testing.T) {
	// Runners that predate UpService only implement Start; StartService must
	// still work through the legacy controller path.
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	inner := &serviceRuntimeRunner{}
	// Hide UpService by wrapping a runner that only exposes Start/Stop/etc.
	// via an interface that lacks UpService: use a controller-only adapter.
	runner := struct {
		composeServiceControllerAdapter
	}{
		composeServiceControllerAdapter{runner: inner},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := applications.StartService(context.Background(), 7, "db"); err != nil {
		t.Fatal(err)
	}
	if inner.action != "start" || inner.service != "db" {
		t.Fatalf("fallback start action = (%q, %q), want (start, db)", inner.action, inner.service)
	}
}

func TestApplicationsRunServiceOnceRequiresOneOffRunner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "migrate"}},
	}
	inner := &serviceRuntimeRunner{}
	runner := struct {
		composeServiceControllerAdapter
	}{
		composeServiceControllerAdapter{runner: inner},
	}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := applications.RunServiceOnce(context.Background(), 7, "migrate"); err == nil {
		t.Fatal("RunServiceOnce() error = nil, want one-off runner not configured")
	}
	if inner.action != "" {
		t.Fatalf("run-once action = %q, want no action", inner.action)
	}
}

type composeServiceControllerAdapter struct {
	runner *serviceRuntimeRunner
}

func (a composeServiceControllerAdapter) Up(ctx context.Context, projectDir string) error {
	return a.runner.Up(ctx, projectDir)
}

func (a composeServiceControllerAdapter) ConfigServices(ctx context.Context, projectDir string) ([]compose.ConfiguredService, error) {
	return a.runner.ConfigServices(ctx, projectDir)
}

func (a composeServiceControllerAdapter) ListServices(ctx context.Context, projectDir string) ([]compose.ServiceRuntime, error) {
	return a.runner.ListServices(ctx, projectDir)
}

func (a composeServiceControllerAdapter) Start(ctx context.Context, projectDir, service string) error {
	return a.runner.Start(ctx, projectDir, service)
}

func (a composeServiceControllerAdapter) Stop(ctx context.Context, projectDir, service string) error {
	return a.runner.Stop(ctx, projectDir, service)
}

func (a composeServiceControllerAdapter) Restart(ctx context.Context, projectDir, service string) error {
	return a.runner.Restart(ctx, projectDir, service)
}

func (a composeServiceControllerAdapter) Remove(ctx context.Context, projectDir, service string) error {
	return a.runner.Remove(ctx, projectDir, service)
}

func (a composeServiceControllerAdapter) Down(ctx context.Context, projectDir string) error {
	return a.runner.Down(ctx, projectDir)
}

func TestApplicationsRejectsUnregisteredServiceActions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	runner := &serviceRuntimeRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, applicationsDir, "status-page"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := applications.StartService(context.Background(), 7, "web"); !errors.Is(err, application.ErrServiceNotFound) {
		t.Fatalf("StartService(unregistered) error = %v, want %v", err, application.ErrServiceNotFound)
	}
	if err := applications.RunServiceOnce(context.Background(), 7, "web"); !errors.Is(err, application.ErrServiceNotFound) {
		t.Fatalf("RunServiceOnce(unregistered) error = %v, want %v", err, application.ErrServiceNotFound)
	}
	if err := applications.DeleteService(context.Background(), 7, "web"); !errors.Is(err, application.ErrServiceNotFound) {
		t.Fatalf("DeleteService(unregistered) error = %v, want %v", err, application.ErrServiceNotFound)
	}
	if runner.action != "" {
		t.Fatalf("unregistered service action = %q, want no action", runner.action)
	}
	if err := applications.StartService(context.Background(), 7, "../outside"); !errors.Is(err, application.ErrServiceNameInvalid) {
		t.Fatalf("StartService(traversal) error = %v, want %v", err, application.ErrServiceNameInvalid)
	}
	if err := applications.RunServiceOnce(context.Background(), 7, "../outside"); !errors.Is(err, application.ErrServiceNameInvalid) {
		t.Fatalf("RunServiceOnce(traversal) error = %v, want %v", err, application.ErrServiceNameInvalid)
	}
}

func TestApplicationsDeletesRegisteredServiceInOrder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	runner := &serviceRuntimeRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte("services:\n  db:\n    image: postgres:17\n    volumes:\n      - db_data:/var/lib/postgresql/data\n  keep:\n    image: nginx:1.27\n    volumes:\n      - shared_data:/data\n\nnetworks:\n  default:\n    external: true\n\nvolumes:\n  db_data:\n    name: redbolt-7-db-data\n  shared_data:\n    name: redbolt-7-shared-data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteService(context.Background(), 7, "db"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(runner.actions, "\x00") != "stop\x00remove" {
		t.Fatalf("service deletion actions = %v, want stop then remove", runner.actions)
	}
	if runner.projectDir != directory || runner.service != "db" {
		t.Fatalf("service deletion target = (%q, %q), want (%q, db)", runner.projectDir, runner.service, directory)
	}
	if repository.deletedID != 7 || repository.deletedName != "db" || len(repository.services) != 0 {
		t.Fatalf("deleted service metadata = (%d, %q), remaining = %#v; want application 7/db and none", repository.deletedID, repository.deletedName, repository.services)
	}
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	if strings.Contains(composeContents, "\n  db:\n") {
		t.Fatalf("deleted service remains in Compose file:\n%s", composeContents)
	}
	if strings.Contains(composeContents, "db_data") {
		t.Fatalf("deleted service volume remains in Compose file:\n%s", composeContents)
	}
	if !strings.Contains(composeContents, "\n  keep:\n") || !strings.Contains(composeContents, "shared_data") || !strings.Contains(composeContents, "networks:\n") {
		t.Fatalf("Compose file lost unrelated definitions:\n%s", composeContents)
	}
}

func TestApplicationsDoesNotDeleteServiceWhenStagedComposeValidationFails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	runner := &serviceRuntimeRunner{configErr: errors.New("invalid staged Compose")}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(directory, "compose.yml")
	originalCompose := "services:\n  db:\n    image: postgres:17\n"
	if err := os.WriteFile(composePath, []byte(originalCompose), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteService(t.Context(), 7, "db"); err == nil {
		t.Fatal("DeleteService() error = nil, want staged validation failure")
	}
	if got := readServiceFile(t, composePath); got != originalCompose {
		t.Fatalf("Compose after staged validation failure = %q, want original", got)
	}
	if len(runner.actions) != 0 {
		t.Fatalf("Docker actions after staged validation failure = %v, want none", runner.actions)
	}
	if len(repository.services) != 1 {
		t.Fatalf("services after staged validation failure = %#v, want original service", repository.services)
	}
}

func TestApplicationsDeletesDependentAfterDependencyRemoval(t *testing.T) {
	// Reproduces the reported stuck deletion: db was deleted first, leaving
	// migrate with a dangling depends_on. Deleting migrate must repair the
	// Compose file first so Docker validation (simulated here) succeeds.
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 2, ApplicationID: 7, Name: "migrate"}},
	}
	runner := &validatingComposeRunner{runner: &serviceRuntimeRunner{}}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	brokenCompose := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on:\n      db:\n        condition: service_started\n"
	composePath := filepath.Join(directory, "compose.yml")
	if err := os.WriteFile(composePath, []byte(brokenCompose), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteService(t.Context(), 7, "migrate"); err != nil {
		t.Fatalf("DeleteService(dependent with dangling dependency) = %v, want nil", err)
	}
	got := readServiceFile(t, composePath)
	if strings.Contains(got, "depends_on") || strings.Contains(got, "db:") {
		t.Fatalf("Compose file still references deleted dependency:\n%s", got)
	}
	if len(repository.services) != 0 {
		t.Fatalf("services after dependent deletion = %#v, want none", repository.services)
	}
	if strings.Join(runner.runner.actions, "\x00") != "stop\x00remove" {
		t.Fatalf("Docker actions = %v, want stop and remove", runner.runner.actions)
	}
}

// validatingComposeRunner simulates Docker Compose validation: every
// operation fails while the Compose file contains a dangling depends_on,
// mirroring "service X depends on undefined service Y: invalid compose
// project" and the "resolve Compose volume ownership" ownership check that
// runs config under the hood.
type validatingComposeRunner struct {
	runner *serviceRuntimeRunner
}

func (r *validatingComposeRunner) Up(ctx context.Context, projectDir string) error {
	if r.runner == nil {
		r.runner = &serviceRuntimeRunner{}
	}
	return r.runner.Up(ctx, projectDir)
}

func (r *validatingComposeRunner) ConfigServices(ctx context.Context, projectDir string) ([]compose.ConfiguredService, error) {
	if err := validateComposeDependsOnForTest(projectDir); err != nil {
		return nil, err
	}
	return r.runner.ConfigServices(ctx, projectDir)
}

func (r *validatingComposeRunner) Stop(ctx context.Context, projectDir, serviceName string) error {
	if err := validateComposeDependsOnForTest(projectDir); err != nil {
		return fmt.Errorf("resolve Compose volume ownership: %w", err)
	}
	return r.runner.Stop(ctx, projectDir, serviceName)
}

func (r *validatingComposeRunner) Remove(ctx context.Context, projectDir, serviceName string) error {
	if err := validateComposeDependsOnForTest(projectDir); err != nil {
		return fmt.Errorf("resolve Compose volume ownership: %w", err)
	}
	return r.runner.Remove(ctx, projectDir, serviceName)
}

func (r *validatingComposeRunner) Start(ctx context.Context, projectDir, serviceName string) error {
	return r.runner.Start(ctx, projectDir, serviceName)
}

func (r *validatingComposeRunner) UpService(ctx context.Context, projectDir, serviceName string) error {
	if err := validateComposeDependsOnForTest(projectDir); err != nil {
		return fmt.Errorf("resolve Compose volume ownership: %w", err)
	}
	return r.runner.UpService(ctx, projectDir, serviceName)
}

func (r *validatingComposeRunner) Restart(ctx context.Context, projectDir, serviceName string) error {
	return r.runner.Restart(ctx, projectDir, serviceName)
}

func (r *validatingComposeRunner) Down(ctx context.Context, projectDir string) error {
	if err := validateComposeDependsOnForTest(projectDir); err != nil {
		return fmt.Errorf("resolve Compose volume ownership: %w", err)
	}
	return r.runner.Down(ctx, projectDir)
}

func (r *validatingComposeRunner) ListServices(ctx context.Context, projectDir string) ([]compose.ServiceRuntime, error) {
	return r.runner.ListServices(ctx, projectDir)
}

func (r *validatingComposeRunner) ReloadProxy(ctx context.Context, projectDir string) error {
	return r.runner.ReloadProxy(ctx, projectDir)
}

func validateComposeDependsOnForTest(projectDir string) error {
	composePath := filepath.Join(projectDir, "compose.yml")
	contents, err := os.ReadFile(composePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			composePath = filepath.Join(projectDir, "docker-compose.yml")
			contents, err = os.ReadFile(composePath)
		}
		if err != nil {
			return nil
		}
	}
	pruned, err := pruneDanglingComposeDependsOn(string(contents))
	if err != nil {
		return err
	}
	if pruned != string(contents) {
		return errors.New(`service "migrate" depends on undefined service "db": invalid compose project`)
	}
	return nil
}

func TestApplicationsStopsDeletionWhenAStageFails(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		runner     func(*serviceRuntimeRunner)
		repository func(*applicationRepositoryStub)
		wantStages string
	}{
		{name: "stop", runner: func(runner *serviceRuntimeRunner) { runner.stopErr = errors.New("stop failed") }, wantStages: "stop"},
		{name: "remove", runner: func(runner *serviceRuntimeRunner) { runner.removeErr = errors.New("remove failed") }, wantStages: "stop\x00remove"},
		{name: "metadata", repository: func(repository *applicationRepositoryStub) { repository.deleteErr = errors.New("database unavailable") }, wantStages: "stop\x00remove"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			repository := &applicationRepositoryStub{
				applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
				services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
			}
			if testCase.repository != nil {
				testCase.repository(repository)
			}
			runner := &serviceRuntimeRunner{}
			if testCase.runner != nil {
				testCase.runner(runner)
			}
			applications, err := NewApplications(repository, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, applicationsDir, "status-page")
			if err := os.Mkdir(directory, 0o750); err != nil {
				t.Fatal(err)
			}
			composePath := filepath.Join(directory, "compose.yml")
			originalCompose := "services:\n  db:\n    image: postgres:17\n"
			if err := os.WriteFile(composePath, []byte(originalCompose), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := applications.DeleteService(context.Background(), 7, "db"); err == nil {
				t.Fatal("DeleteService() error = nil, want failure")
			}
			if strings.Join(runner.actions, "\x00") != testCase.wantStages {
				t.Fatalf("service deletion actions = %v, want %q", runner.actions, testCase.wantStages)
			}
			if repository.deletedName != "" {
				t.Fatalf("service metadata deleted after failed %s stage: %q", testCase.name, repository.deletedName)
			}
			if got := readServiceFile(t, composePath); got != originalCompose {
				t.Fatalf("Compose file after failed %s stage = %q, want %q", testCase.name, got, originalCompose)
			}
		})
	}
}

func TestApplicationsDeletesApplicationResourcesMetadataAndFolderInOrder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
		services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
	}
	runner := &serviceRuntimeRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "keep-me.txt"), []byte("removed with the application"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stages []string
	if err := applications.DeleteApplicationWithProgress(context.Background(), 7, func(stage, _ string) {
		stages = append(stages, stage)
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(runner.actions, "\x00") != "down" {
		t.Fatalf("application deletion actions = %v, want down", runner.actions)
	}
	if runner.projectDir != directory {
		t.Fatalf("application deletion target = %q, want %q", runner.projectDir, directory)
	}
	if strings.Join(stages, "\x00") != "resources\x00metadata\x00folder" {
		t.Fatalf("application deletion stages = %v, want resources, metadata, folder", stages)
	}
	if repository.deletedApplicationID != 7 || len(repository.applications) != 0 {
		t.Fatalf("deleted application = %d, remaining = %#v; want application 7 and none", repository.deletedApplicationID, repository.applications)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("application directory stat error = %v, want not exist", err)
	}
}

func TestApplicationsStopsApplicationDeletionBeforeMetadataWhenAStageFails(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		runnerErr     error
		repositoryErr error
		wantStages    string
		wantAction    string
	}{
		{name: "resources", runnerErr: errors.New("Docker unavailable"), wantStages: "resources", wantAction: "down"},
		{name: "metadata", repositoryErr: errors.New("database unavailable"), wantStages: "resources\x00metadata", wantAction: "down"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			repository := &applicationRepositoryStub{
				applications:         []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
				applicationDeleteErr: testCase.repositoryErr,
			}
			runner := &serviceRuntimeRunner{downErr: testCase.runnerErr}
			applications, err := NewApplications(repository, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, applicationsDir, "status-page")
			if err := os.Mkdir(directory, 0o750); err != nil {
				t.Fatal(err)
			}
			composePath := filepath.Join(directory, "compose.yml")
			if err := os.WriteFile(composePath, []byte("services: {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			var stages []string
			if err := applications.DeleteApplicationWithProgress(context.Background(), 7, func(stage, _ string) {
				stages = append(stages, stage)
			}); err == nil {
				t.Fatal("DeleteApplicationWithProgress() error = nil, want failure")
			}
			if strings.Join(runner.actions, "\x00") != testCase.wantAction {
				t.Fatalf("application deletion actions = %v, want %q", runner.actions, testCase.wantAction)
			}
			if strings.Join(stages, "\x00") != testCase.wantStages {
				t.Fatalf("application deletion stages = %v, want %q", stages, testCase.wantStages)
			}
			if repository.deletedApplicationID != 0 {
				t.Fatalf("application metadata deleted after failed %s stage: %d", testCase.name, repository.deletedApplicationID)
			}
			if _, err := os.Stat(directory); err != nil {
				t.Fatalf("application directory stat error = %v, want directory to remain", err)
			}
		})
	}
}

func TestApplicationsResumesApplicationDeletionFromDurableIntent(t *testing.T) {
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "redlaunch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	item, err := database.Create(t.Context(), application.Application{Name: "Status page", FolderName: "status-page"})
	if err != nil {
		t.Fatal(err)
	}
	runner := &serviceRuntimeRunner{downErr: errors.New("Docker unavailable")}
	applications, err := NewApplications(database, filepath.Join(t.TempDir(), "projects"), runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(applications.applicationsDir, item.FolderName)
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteApplicationWithProgress(t.Context(), item.ID, nil); err == nil {
		t.Fatal("first application deletion error = nil, want Docker failure")
	}
	intent, err := database.GetApplicationDeletion(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if intent.Stage != applicationDeletionStageResources || intent.State != applicationDeletionStateFailed {
		t.Fatalf("failed deletion intent = %#v, want failed resources stage", intent)
	}

	runner.downErr = nil
	if err := applications.DeleteApplicationWithProgress(t.Context(), item.ID, nil); err != nil {
		t.Fatalf("resumed application deletion: %v", err)
	}
	intent, err = database.GetApplicationDeletion(t.Context(), item.ID)
	if err != nil || intent.State != "complete" || intent.Stage != applicationDeletionStageComplete {
		t.Fatalf("completed deletion intent = %#v, %v", intent, err)
	}
	if _, err := database.Get(t.Context(), item.ID); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("application after resumed deletion = %v, want not found", err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("application folder after resumed deletion = %v, want not found", err)
	}
}

func TestRemoveServiceFromComposePreservesOtherDefinitionsAndCleansOwnedVolume(t *testing.T) {
	contents := "# managed application\nservices:\n  web:\n    image: nginx:1.27\n    labels:\n      - keep=this\n    volumes:\n      - shared_data:/data\n\n  db:\n    image: postgres:17\n    volumes:\n      - db_data:/var/lib/postgresql/data\n\nnetworks:\n  default:\n    external: true\n\nvolumes:\n  db_data:\n    name: redbolt-7-db-data\n  shared_data:\n    name: redbolt-7-shared-data\n"

	got, err := removeServiceFromCompose(contents, "db")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "\n  db:\n") || strings.Contains(got, "image: postgres:17") || strings.Contains(got, "db_data") {
		t.Fatalf("removed service remains in Compose file:\n%s", got)
	}
	for _, expected := range []string{"# managed application", "\n  web:\n", "image: nginx:1.27", "keep=this", "shared_data", "networks:\n", "volumes:\n"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("Compose file after service removal does not contain %q:\n%s", expected, got)
		}
	}
}

func TestRemoveServiceFromComposeLeavesEmptyServicesMapping(t *testing.T) {
	contents := "services:\n  db:\n    image: postgres:17\n    volumes:\n      - db_data:/var/lib/postgresql/data\n\nnetworks:\n  default:\n    external: true\n\nvolumes:\n  db_data:\n    name: redbolt-7-db-data\n"

	got, err := removeServiceFromCompose(contents, "db")
	if err != nil {
		t.Fatal(err)
	}
	if got != "services: {}\n\nnetworks:\n  default:\n    external: true\n" {
		t.Fatalf("Compose file after removing last service and volume = %q, want cleaned Compose file", got)
	}
}

func TestRemoveServiceFromComposeCleansDependsOnMapping(t *testing.T) {
	contents := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on:\n      db:\n        condition: service_started\n      cache:\n        condition: service_healthy\n  db:\n    image: postgres:17\n  cache:\n    image: redis:7\n"

	got, err := removeServiceFromCompose(contents, "db")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "\n  db:\n") || strings.Contains(got, "image: postgres:17") {
		t.Fatalf("removed service remains in Compose file:\n%s", got)
	}
	if strings.Contains(got, "db:") {
		t.Fatalf("dangling depends_on reference remains in Compose file:\n%s", got)
	}
	for _, expected := range []string{"\n  migrate:\n", "depends_on:", "cache:\n        condition: service_healthy", "\n  cache:\n"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("Compose file after service removal does not contain %q:\n%s", expected, got)
		}
	}
}

func TestRemoveServiceFromComposeRemovesEmptyDependsOn(t *testing.T) {
	contents := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on:\n      db:\n        condition: service_started\n  db:\n    image: postgres:17\n"

	got, err := removeServiceFromCompose(contents, "db")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "depends_on") || strings.Contains(got, "db:") {
		t.Fatalf("emptied depends_on block remains in Compose file:\n%s", got)
	}
	if !strings.Contains(got, "\n  migrate:\n") || !strings.Contains(got, "image: example/migrate:latest") {
		t.Fatalf("dependent service was damaged by depends_on cleanup:\n%s", got)
	}
}

func TestRemoveServiceFromComposeCleansDependsOnList(t *testing.T) {
	contents := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on:\n      - db\n      - cache\n  db:\n    image: postgres:17\n  cache:\n    image: redis:7\n"

	got, err := removeServiceFromCompose(contents, "db")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "- db") {
		t.Fatalf("dangling list depends_on reference remains:\n%s", got)
	}
	if !strings.Contains(got, "- cache") {
		t.Fatalf("surviving list depends_on reference was removed:\n%s", got)
	}
}

func TestPruneDanglingComposeDependsOnRepairsBrokenProject(t *testing.T) {
	contents := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on:\n      db:\n        condition: service_started\n  web:\n    image: nginx:1.27\n"

	got, err := pruneDanglingComposeDependsOn(contents)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "depends_on") || strings.Contains(got, "db:") {
		t.Fatalf("dangling depends_on was not pruned:\n%s", got)
	}
	for _, expected := range []string{"\n  migrate:\n", "image: example/migrate:latest", "\n  web:\n"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("pruned Compose file does not contain %q:\n%s", expected, got)
		}
	}
}

func TestPruneDanglingComposeDependsOnHandlesInlineForms(t *testing.T) {
	for _, contents := range []string{
		"services:\n  migrate:\n    image: example/migrate:latest\n    depends_on: [db, cache]\n  cache:\n    image: redis:7\n",
		"services:\n  migrate:\n    image: example/migrate:latest\n    depends_on: db\n  web:\n    image: nginx:1.27\n",
	} {
		got, err := pruneDanglingComposeDependsOn(contents)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "depends_on") && strings.Contains(got, "db") {
			t.Fatalf("inline dangling depends_on was not pruned:\n%s", got)
		}
	}
	inlineKept := "services:\n  migrate:\n    image: example/migrate:latest\n    depends_on: [db, cache]\n  db:\n    image: postgres:17\n  cache:\n    image: redis:7\n"
	got, err := pruneDanglingComposeDependsOn(inlineKept)
	if err != nil {
		t.Fatal(err)
	}
	if got != inlineKept {
		t.Fatalf("valid inline depends_on was modified:\n%s", got)
	}
}

func TestApplicationsCreatePostgreSQLServiceWritesFilesPersistsMetadataAndStarts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	service, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db",
		PostgresVersion:  "17.2",
		DatabaseName:     "Status page",
		DatabaseUser:     "appuser",
		DatabasePassword: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if service.Type != application.ServiceTypePostgreSQL || service.PostgresVersion != "17.2" || service.DatabaseName != "Status page" || service.DatabaseUser != "appuser" {
		t.Fatalf("created service = %#v, want PostgreSQL metadata", service)
	}
	if repository.service.Type != application.ServiceTypePostgreSQL || repository.service.Name != "db" {
		t.Fatalf("persisted service = %#v, want PostgreSQL metadata", repository.service)
	}
	if len(runner.directories) != 1 || runner.directories[0] != filepath.Join(root, applicationsDir, "status-page") {
		t.Fatalf("started Compose directories = %v, want application directory", runner.directories)
	}
	if len(runner.services) != 1 || runner.services[0] != "db" {
		t.Fatalf("started Compose services = %v, want db", runner.services)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	for _, expected := range []string{
		"services:\n  db:",
		"image: postgres:17.2",
		"container_name: redbolt-1-db",
		"env_file:",
		"- vars.env",
		"- secrets.env",
		`test: ["CMD-SHELL", "pg_isready -U \"$$POSTGRES_USER\" -d \"$$POSTGRES_DB\""]`,
		"interval: 10s",
		"timeout: 5s",
		"retries: 5",
		"start_period: 30s",
		"db_data:/var/lib/postgresql/data",
		"redlaunch.managed=true",
		"name: redbolt-1-db-data",
	} {
		if !strings.Contains(composeContents, expected) {
			t.Errorf("Compose file does not contain %q:\n%s", expected, composeContents)
		}
	}
	varsContents := readServiceFile(t, filepath.Join(directory, varsEnvFile))
	for _, expected := range []string{"POSTGRES_DB=\"Status page\"", "POSTGRES_USER=appuser"} {
		if !strings.Contains(varsContents, expected) {
			t.Errorf("variables file does not contain %q: %s", expected, varsContents)
		}
	}
	if strings.Contains(varsContents, postgresEnvironmentPassword+"=") {
		t.Fatalf("variables file contains PostgreSQL password: %s", varsContents)
	}
	secretsContents := readServiceFile(t, filepath.Join(directory, secretsEnvFile))
	if !strings.Contains(secretsContents, "POSTGRES_PASSWORD=") {
		t.Fatalf("secrets file does not contain PostgreSQL password: %s", secretsContents)
	}
	passwordLine := ""
	for _, line := range strings.Split(secretsContents, "\n") {
		if strings.HasPrefix(line, "POSTGRES_PASSWORD=") {
			passwordLine = line
			break
		}
	}
	if passwordLine == "POSTGRES_PASSWORD=" || passwordLine == "POSTGRES_PASSWORD=\"\"" {
		t.Fatalf("generated password line = %q, want a non-empty secret", passwordLine)
	}
	if strings.Contains(varsContents, "Status page\n") {
		t.Fatalf("variables file contains an unquoted database name: %s", varsContents)
	}
	for _, name := range []string{varsEnvFile, secretsEnvFile} {
		if got := serviceFilePermissions(t, filepath.Join(directory, name)); got != envFileMode {
			t.Errorf("%s permissions = %o, want %o", name, got, envFileMode)
		}
	}
}

func TestApplicationsCreatePostgreSQLServiceStartsOnlyTheRequestedService(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.CreateApplicationService(t.Context(), created.ID, application.ApplicationServiceInput{
		ServiceName: "app",
		ImageName:   "localhost:5000/app:latest",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db",
		PostgresVersion:  "17",
		DatabaseName:     "status",
		DatabaseUser:     "appuser",
		DatabasePassword: "secret",
	}); err != nil {
		t.Fatal(err)
	}

	if len(runner.services) != 1 || runner.services[0] != "db" {
		t.Fatalf("started Compose services = %v, want only db", runner.services)
	}
	if len(runner.directories) != 1 {
		t.Fatalf("started Compose directories = %v, want one service start", runner.directories)
	}
	composeContents := readServiceFile(t, filepath.Join(root, applicationsDir, "status-page", "compose.yml"))
	for _, expected := range []string{"image: localhost:5000/app:latest", "image: postgres:17"} {
		if !strings.Contains(composeContents, expected) {
			t.Errorf("Compose file does not contain %q:\n%s", expected, composeContents)
		}
	}
}

func TestApplicationsCreatePostgreSQLServiceReportsProgressStages(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root, &recordingRunner{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	var stages []string
	_, err = applications.CreatePostgreSQLServiceWithProgress(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db",
		PostgresVersion:  "17",
		DatabaseName:     "status",
		DatabaseUser:     "appuser",
		DatabasePassword: "secret",
	}, func(stage, _ string) {
		stages = append(stages, stage)
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"configuration", "files", "metadata", "start"}
	if len(stages) != len(want) {
		t.Fatalf("PostgreSQL progress stages = %v, want %v", stages, want)
	}
	for index := range want {
		if stages[index] != want[index] {
			t.Errorf("PostgreSQL progress stage %d = %q, want %q", index, stages[index], want[index])
		}
	}
}

func TestApplicationsCreatePostgreSQLServicePreservesExistingEnvironmentAndPassword(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root, &recordingRunner{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	varsPath := filepath.Join(root, applicationsDir, "status-page", varsEnvFile)
	secretsPath := filepath.Join(root, applicationsDir, "status-page", secretsEnvFile)
	if err := os.WriteFile(varsPath, []byte("# keep this setting\nAPP_ENV=production\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte("# keep this secret\nEXISTING_SECRET=old\n"), envFileMode); err != nil {
		t.Fatal(err)
	}

	password := `pa$$ word "quoted"`
	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db",
		PostgresVersion:  "17",
		DatabaseName:     "status",
		DatabaseUser:     "appuser",
		DatabasePassword: password,
	}); err != nil {
		t.Fatal(err)
	}

	varsContents := readServiceFile(t, varsPath)
	if !strings.Contains(varsContents, "# keep this setting") || !strings.Contains(varsContents, "APP_ENV=production") {
		t.Fatalf("existing variables were not preserved: %s", varsContents)
	}
	secretsContents := readServiceFile(t, secretsPath)
	if !strings.Contains(secretsContents, "# keep this secret") || !strings.Contains(secretsContents, "EXISTING_SECRET=old") {
		t.Fatalf("existing secrets were not preserved: %s", secretsContents)
	}
	if !strings.Contains(secretsContents, `POSTGRES_PASSWORD="pa$$$$ word \"quoted\""`) {
		t.Fatalf("supplied password was not safely encoded: %s", secretsContents)
	}
}

func TestApplicationsCreateSecondPostgreSQLServiceKeepsCredentialsScoped(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	firstInput := application.PostgreSQLServiceInput{
		ServiceName:      "db-primary",
		PostgresVersion:  "17",
		DatabaseName:     "primary",
		DatabaseUser:     "primary_user",
		DatabasePassword: "first-password",
	}
	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, firstInput); err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	second, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db-secondary",
		PostgresVersion:  "17",
		DatabaseName:     "secondary",
		DatabaseUser:     "secondary_user",
		DatabasePassword: "second-password",
	})
	if err != nil {
		t.Fatalf("second CreatePostgreSQLService() error = %v", err)
	}
	if second.Name != "db-secondary" || len(repository.services) != 2 {
		t.Fatalf("services after PostgreSQL create = %#v, want two distinct services", repository.services)
	}
	if len(runner.services) != 2 {
		t.Fatalf("started services after PostgreSQL create = %v, want two", runner.services)
	}
	for _, name := range []string{"db-primary.vars.env", "db-primary.secrets.env", "db-secondary.vars.env", "db-secondary.secrets.env"} {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Fatalf("scoped environment file %s: %v", name, err)
		}
	}
	if got := readServiceFile(t, filepath.Join(directory, "db-primary.secrets.env")); !strings.Contains(got, "POSTGRES_PASSWORD=first-password") {
		t.Fatalf("primary PostgreSQL password = %q, want first password", got)
	}
	if got := readServiceFile(t, filepath.Join(directory, "db-secondary.secrets.env")); !strings.Contains(got, "POSTGRES_PASSWORD=second-password") {
		t.Fatalf("secondary PostgreSQL password = %q, want second password", got)
	}
	if got := readServiceFile(t, filepath.Join(directory, varsEnvFile)); !strings.Contains(got, "POSTGRES_DB=primary") {
		t.Fatalf("shared variables after scoped migration = %q, want legacy value preserved", got)
	}
}

func TestApplicationsCreatePostgreSQLServiceMigratesLegacyCredentialsWithoutRewritingTokens(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	legacyCompose := "services:\n  db-primary:\n    image: postgres:17\n    env_file:\n      - vars.env\n      - secrets.env\n    volumes:\n      - db-primary_data:/var/lib/postgresql/data\n\nvolumes:\n  db-primary_data:\n    name: redbolt-1-db-primary-data\n\nnetworks:\n  default:\n    external: true\n    name: redlaunch-common\n"
	if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte(legacyCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), []byte("POSTGRES_DB=\"${STATUS_DB:-status}\" # keep token\nPOSTGRES_USER=legacy_user\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile), []byte("POSTGRES_PASSWORD='legacy password'\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	repository.services = []application.Service{{ID: 11, ApplicationID: created.ID, Name: "db-primary", Type: application.ServiceTypePostgreSQL, DatabaseName: "status", DatabaseUser: "legacy_user"}}

	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:      "db-secondary",
		PostgresVersion:  "17",
		DatabaseName:     "secondary",
		DatabaseUser:     "secondary_user",
		DatabasePassword: "secondary-password",
	}); err != nil {
		t.Fatal(err)
	}
	if got := readServiceFile(t, filepath.Join(directory, "db-primary.vars.env")); got != "POSTGRES_DB=\"${STATUS_DB:-status}\"\nPOSTGRES_USER=legacy_user\n" {
		t.Fatalf("migrated PostgreSQL variables = %q, want raw interpolation and quotes preserved", got)
	}
	if got := readServiceFile(t, filepath.Join(directory, "db-primary.secrets.env")); got != "POSTGRES_PASSWORD='legacy password'\n" {
		t.Fatalf("migrated PostgreSQL secrets = %q, want raw quote preserved", got)
	}
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	if !strings.Contains(composeContents, "      - db-primary.vars.env\n") || !strings.Contains(composeContents, "      - db-primary.secrets.env\n") {
		t.Fatalf("legacy PostgreSQL service was not scoped in Compose:\n%s", composeContents)
	}
}

func TestApplicationsCreatePostgreSQLServiceRejectsAmbiguousLegacyCredentials(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root, &recordingRunner{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	composePath := filepath.Join(directory, "compose.yml")
	originalCompose := "services:\n  db-primary:\n    image: postgres:17\n  db-analytics:\n    image: postgres:16\n"
	if err := os.WriteFile(composePath, []byte(originalCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, varsEnvFile), []byte("POSTGRES_DB=status\nPOSTGRES_USER=app\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, secretsEnvFile), []byte("POSTGRES_PASSWORD=shared\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	repository.services = []application.Service{
		{ID: 11, ApplicationID: created.ID, Name: "db-primary", Type: application.ServiceTypePostgreSQL},
		{ID: 12, ApplicationID: created.ID, Name: "db-analytics", Type: application.ServiceTypePostgreSQL},
	}

	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:     "db-new",
		PostgresVersion: "17",
		DatabaseName:    "new",
		DatabaseUser:    "new_user",
	}); !errors.Is(err, application.ErrDatabaseCredentialsAmbiguous) {
		t.Fatalf("CreatePostgreSQLService() error = %v, want ambiguous legacy credentials", err)
	}
	if got := readServiceFile(t, composePath); got != originalCompose {
		t.Fatalf("Compose after ambiguous legacy rejection = %q, want original", got)
	}
	if _, err := os.Stat(filepath.Join(directory, "db-new.vars.env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new scoped variables file stat error = %v, want no file", err)
	}
}

func TestApplicationsCreatePostgreSQLServiceLeavesFilesWhenMetadataPersistenceFails(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(root, applicationsDir, "status-page", "compose.yml")
	varsPath := filepath.Join(root, applicationsDir, "status-page", varsEnvFile)
	secretsPath := filepath.Join(root, applicationsDir, "status-page", secretsEnvFile)
	originalCompose := readServiceFile(t, composePath)
	originalVars := readServiceFile(t, varsPath)
	originalSecrets := readServiceFile(t, secretsPath)
	repository.serviceErr = errors.New("database unavailable")

	if _, err := applications.CreatePostgreSQLService(t.Context(), created.ID, application.PostgreSQLServiceInput{
		ServiceName:     "db",
		PostgresVersion: "17",
		DatabaseName:    "status",
		DatabaseUser:    "appuser",
	}); err == nil {
		t.Fatal("CreatePostgreSQLService() error = nil, want persistence error")
	}
	if got := readServiceFile(t, composePath); got != originalCompose {
		t.Fatalf("Compose file after persistence failure = %q, want original %q", got, originalCompose)
	}
	if got := readServiceFile(t, varsPath); got != originalVars {
		t.Fatalf("variables file after persistence failure = %q, want original %q", got, originalVars)
	}
	if got := readServiceFile(t, secretsPath); got != originalSecrets {
		t.Fatalf("secrets file after persistence failure = %q, want original %q", got, originalSecrets)
	}
	for _, name := range []string{"db.vars.env", "db.secrets.env"} {
		if _, err := os.Stat(filepath.Join(root, applicationsDir, "status-page", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scoped environment file %s after persistence failure stat error = %v, want no file", name, err)
		}
	}
}

func TestApplicationsCreateRedisServiceWritesProductionComposeAndPersistsSettings(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	service, err := applications.CreateRedisService(t.Context(), created.ID, application.RedisServiceInput{
		ServiceName:   "cache",
		RedisVersion:  "7.2-alpine",
		Port:          "6380",
		Password:      `pa$$ word "quoted"`,
		PersistToDisk: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if service.Type != application.ServiceTypeRedis || service.RedisVersion != "7.2-alpine" || service.RedisPort != "6380" || !service.RedisPersistToDisk {
		t.Fatalf("created service = %#v, want Redis metadata", service)
	}
	if repository.service.Type != application.ServiceTypeRedis || repository.service.Name != "cache" {
		t.Fatalf("persisted service = %#v, want Redis metadata", repository.service)
	}
	if len(runner.services) != 1 || runner.services[0] != "cache" {
		t.Fatalf("started Compose services = %v, want cache", runner.services)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	composeContents := readServiceFile(t, filepath.Join(directory, "compose.yml"))
	for _, expected := range []string{
		"services:\n  cache:",
		"image: redis:7.2-alpine",
		"container_name: redbolt-1-cache",
		"- \"127.0.0.1:6380:6379\"",
		"env_file:",
		"- vars.env",
		"- secrets.env",
		`test: ["CMD-SHELL", "if [ -n \"$$REDIS_PASSWORD\" ]; then REDISCLI_AUTH=\"$$REDIS_PASSWORD\" redis-cli --no-auth-warning ping; else redis-cli ping; fi"]`,
		"interval: 10s",
		"timeout: 5s",
		"retries: 5",
		"start_period: 30s",
		"--appendonly yes --save 1 1",
		"cache_data:/data",
		"redlaunch.managed=true",
		"name: redbolt-1-cache-data",
	} {
		if !strings.Contains(composeContents, expected) {
			t.Errorf("Compose file does not contain %q:\n%s", expected, composeContents)
		}
	}
	if strings.Contains(composeContents, "pa$$") || strings.Contains(composeContents, "quoted") {
		t.Fatalf("Compose file contains Redis password: %s", composeContents)
	}
	secretsContents := readServiceFile(t, filepath.Join(directory, secretsEnvFile))
	if !strings.Contains(secretsContents, `REDIS_PASSWORD="pa$$$$ word \"quoted\""`) {
		t.Fatalf("Redis password was not safely encoded: %s", secretsContents)
	}
	if got := serviceFilePermissions(t, filepath.Join(directory, secretsEnvFile)); got != envFileMode {
		t.Errorf("secrets.env permissions = %o, want %o", got, envFileMode)
	}
}

func TestApplicationsCreateSecondRedisServiceKeepsCredentialsScoped(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	runner := &recordingRunner{}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}
	firstInput := application.RedisServiceInput{
		ServiceName:   "cache-primary",
		RedisVersion:  "7.2-alpine",
		Port:          "6380",
		Password:      "first-password",
		PersistToDisk: true,
	}
	if _, err := applications.CreateRedisService(t.Context(), created.ID, firstInput); err != nil {
		t.Fatal(err)
	}

	directory := filepath.Join(root, applicationsDir, "status-page")
	second, err := applications.CreateRedisService(t.Context(), created.ID, application.RedisServiceInput{
		ServiceName:  "cache-secondary",
		RedisVersion: "7.2-alpine",
		Port:         "6381",
		Password:     "second-password",
	})
	if err != nil {
		t.Fatalf("second CreateRedisService() error = %v", err)
	}
	if second.Name != "cache-secondary" || len(repository.services) != 2 {
		t.Fatalf("services after Redis create = %#v, want two distinct services", repository.services)
	}
	if len(runner.services) != 2 {
		t.Fatalf("started services after Redis create = %v, want two", runner.services)
	}
	if got := readServiceFile(t, filepath.Join(directory, "cache-primary.secrets.env")); !strings.Contains(got, "REDIS_PASSWORD=first-password") {
		t.Fatalf("primary Redis password = %q, want first password", got)
	}
	if got := readServiceFile(t, filepath.Join(directory, "cache-secondary.secrets.env")); !strings.Contains(got, "REDIS_PASSWORD=second-password") {
		t.Fatalf("secondary Redis password = %q, want second password", got)
	}
	if got := readServiceFile(t, filepath.Join(directory, secretsEnvFile)); !strings.Contains(got, "REDIS_PASSWORD=first-password") {
		t.Fatalf("shared Redis password after scoped migration = %q, want legacy value preserved", got)
	}
}

func TestApplicationsCreateRedisServiceWithoutPersistenceDoesNotCreateVolume(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root, &recordingRunner{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := applications.CreateRedisService(t.Context(), created.ID, application.RedisServiceInput{
		ServiceName:  "cache",
		RedisVersion: "7",
		Port:         "6379",
	}); err != nil {
		t.Fatal(err)
	}
	composeContents := readServiceFile(t, filepath.Join(root, applicationsDir, "status-page", "compose.yml"))
	if !strings.Contains(composeContents, `"--protected-mode","no"`) {
		t.Fatalf("passwordless Redis Compose does not disable protected mode for the application network:\n%s", composeContents)
	}
	if strings.Contains(composeContents, "appendonly") || strings.Contains(composeContents, "save 1 1") || strings.Contains(composeContents, "/data") || strings.Contains(composeContents, "volumes:") {
		t.Fatalf("non-persistent Redis Compose contains persistence settings:\n%s", composeContents)
	}
}

func TestApplicationsCreateRedisServiceReportsProgressStages(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{}
	applications, err := NewApplications(repository, root, &recordingRunner{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := applications.Create(t.Context(), "Status page", "status-page")
	if err != nil {
		t.Fatal(err)
	}

	var stages []string
	_, err = applications.CreateRedisServiceWithProgress(t.Context(), created.ID, application.RedisServiceInput{
		ServiceName:  "redis",
		RedisVersion: "7",
		Port:         "6379",
	}, func(stage, _ string) {
		stages = append(stages, stage)
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"configuration", "files", "metadata", "start"}
	if strings.Join(stages, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("Redis progress stages = %v, want %v", stages, want)
	}
}

func readServiceFile(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(contents)
}

func TestIsMissingDockerResourceError(t *testing.T) {
	for _, message := range []string{
		"remove Compose project: exit status 1: Error: No such container: redbolt-7-web",
		"Error: No such object: stale-container-id",
		`run compose stop for service "db": exit status 1: no such service: db`,
		`remove service container: exit status 1: service "db" not found`,
		`stop service: container "redbolt-7-db" not found`,
	} {
		if !isMissingDockerResourceError(errors.New(message)) {
			t.Fatalf("isMissingDockerResourceError(%q) = false, want true", message)
		}
	}
	for _, message := range []string{
		"remove Compose project: exit status 1: Docker unavailable",
		"application not found",
		"refusing to modify Compose project: existing container is not a Redlaunch-managed resource",
		"",
	} {
		if isMissingDockerResourceError(errors.New(message)) {
			t.Fatalf("isMissingDockerResourceError(%q) = true, want false", message)
		}
	}
	if isMissingDockerResourceError(nil) {
		t.Fatal("isMissingDockerResourceError(nil) = true, want false")
	}
}

func TestApplicationsTreatsMissingContainerAsDeletedDuringApplicationDeletion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "projects")
	repository := &applicationRepositoryStub{
		applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
	}
	runner := &serviceRuntimeRunner{downErr: errors.New("remove Compose project: exit status 1: Error: No such container: redbolt-7-web")}
	applications, err := NewApplications(repository, root, runner)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, applicationsDir, "status-page")
	if err := os.Mkdir(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applications.DeleteApplicationWithProgress(context.Background(), 7, nil); err != nil {
		t.Fatalf("DeleteApplicationWithProgress() with missing container = %v, want nil", err)
	}
	if repository.deletedApplicationID != 7 || len(repository.applications) != 0 {
		t.Fatalf("deleted application = %d, remaining = %#v; want application 7 and none", repository.deletedApplicationID, repository.applications)
	}
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("application directory stat error = %v, want not exist", err)
	}
}

func TestApplicationsTreatsMissingServiceAsDeletedDuringServiceDeletion(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		stopErr   error
		removeErr error
	}{
		{name: "stop", stopErr: errors.New(`run compose stop for service "db": exit status 1: service "db" not found`)},
		{name: "remove", removeErr: errors.New("remove service container: exit status 1: Error: No such container: redbolt-7-db")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "projects")
			repository := &applicationRepositoryStub{
				applications: []application.Application{{ID: 7, Name: "Status page", FolderName: "status-page"}},
				services:     []application.Service{{ID: 1, ApplicationID: 7, Name: "db"}},
			}
			runner := &serviceRuntimeRunner{stopErr: testCase.stopErr, removeErr: testCase.removeErr}
			applications, err := NewApplications(repository, root, runner)
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(root, applicationsDir, "status-page")
			if err := os.Mkdir(directory, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "compose.yml"), []byte("services:\n  db:\n    image: postgres:17\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := applications.DeleteService(context.Background(), 7, "db"); err != nil {
				t.Fatalf("DeleteService() with missing container = %v, want nil", err)
			}
			if repository.deletedName != "db" || len(repository.services) != 0 {
				t.Fatalf("deleted service = %q, remaining = %#v; want db and none", repository.deletedName, repository.services)
			}
		})
	}
}

func serviceFilePermissions(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}
