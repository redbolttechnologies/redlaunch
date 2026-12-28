// Package handler contains the server-rendered HTTP interface.
package handler

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
	redlaunchauth "redlaunch/internal/auth"
	"redlaunch/internal/httpsecurity"
	systemmetrics "redlaunch/internal/metrics"
	"redlaunch/internal/service"
	"redlaunch/internal/version"
	"redlaunch/internal/webassets"
)

//go:embed templates/*.html static/*
var embeddedFiles embed.FS

type Handler struct {
	templates                      *template.Template
	logger                         *slog.Logger
	server                         ServerInfo
	setupManager                   setupManager
	applicationManager             applicationService
	applicationCloner              applicationCloner
	applicationRenamer             applicationRenamer
	applicationImporter            applicationComposeImporter
	applicationEnvironmentImporter applicationEnvironmentFileImporter
	applicationDetails             applicationDetailsService
	applicationDomains             applicationDomainService
	applicationRoutings            applicationRoutingService
	redlaunchDomains               redlaunchDomainService
	applicationEnvironment         applicationEnvironmentService
	applicationEditor              applicationEnvironmentEditor
	serviceDetails                 serviceDetailsService
	serviceActions                 serviceActionService
	versionDeploys                 versionDeploymentService
	serviceDeletion                serviceDeletionService
	applicationDeletion            applicationDeletionService
	backupManager                  serviceBackupService
	postgresManager                postgresqlService
	redisManager                   redisService
	applicationContainerManager    applicationContainerService
	managedDatabases               managedDatabasesService
	serverSSHKeys                  serverSSHKeyService
	users                          userManagementService
	apiTokens                      apiTokenService
	oauth                          oauthService
	apiRunJobs                     *apiRunJobStore
	managementJobs                 *managementJobStore
	proxyManager                   proxyDetailsService
	proxyActions                   proxyActionService
	registryImages                 registryImageService
	registryMaintenanceJobs        *registryMaintenanceJobStore
	dashboardMetrics               dashboardMetricsService
	dashboardDocker                dashboardDockerService
	authentication                 authenticationService
	selfUpdater                    selfUpdateService
	managementAccess               managementAccessService
	setupJobs                      *setupJobStore
	postgresJobs                   *postgresJobStore
	redisJobs                      *redisServiceJobStore
	applicationContainerJobs       *applicationContainerJobStore
	serviceDeleteJobs              *serviceDeleteJobStore
	applicationDeleteJobs          *applicationDeleteJobStore
	backupJobs                     *backupJobStore
	managedDatabasesJobs           *managedDatabasesJobStore
	selfUpdateJobs                 *selfUpdateJobStore
	serviceActionJobs              *serviceActionJobStore
	applicationVersionJobs         *applicationVersionJobStore
	proxyActionJobs                *proxyActionJobStore
	jobs                           *trackedJobRuntime
	logDownloads                   chan struct{}
	csrfToken                      string
	accessMode                     string
	cookieSecure                   bool
}

// SecurityConfig describes how the management HTTP endpoint is deployed.
// SSH-only is the default; managed-https is intended for an explicitly
// configured TLS-terminating proxy such as the bundled Caddy component.
type SecurityConfig struct {
	AccessMode   string
	CookieSecure bool
}

const (
	accessModeSSHOnly      = "ssh-only"
	accessModeManagedHTTPS = "managed-https"
)

type setupManager interface {
	NeedsSetup() (bool, error)
	Setup(ctx context.Context, installProxy, installRegistry bool) error
}

type authenticationService interface {
	Enabled() bool
	AuthorizationURL(string) string
	CompleteLogin(context.Context, string) (redlaunchauth.User, error)
	NewSession(redlaunchauth.User) (string, error)
	ValidateSession(context.Context, string) (redlaunchauth.User, bool, error)
	CookieSecure() bool
	SessionDuration() time.Duration
}

type authenticationRedirectService interface {
	AuthorizationURLForRedirect(string, string) string
	CompleteLoginForRedirect(context.Context, string, string) (redlaunchauth.User, error)
}

type applicationService interface {
	List(context.Context) ([]application.Application, error)
	Create(context.Context, string, string) (application.Application, error)
}

type applicationComposeImporter interface {
	ImportDockerComposeProject(context.Context, int64, []byte) ([]application.Service, error)
	PreviewDockerComposeProject(context.Context, int64, []byte) (*application.ComposeImportPreview, error)
	ImportDockerComposeProjectWithSelection(context.Context, int64, []byte, application.ComposeImportSelection) ([]application.Service, error)
}

type applicationEnvironmentFileImporter interface {
	ImportEnvironmentFiles(context.Context, int64, application.EnvironmentFileImportInput) error
}

type applicationDeletionService interface {
	DeleteApplication(context.Context, int64) error
}

type applicationDeletionProgressService interface {
	DeleteApplicationWithProgress(context.Context, int64, func(stage, message string)) error
}

type applicationDeletionLister interface {
	ListIncompleteApplicationDeletions(context.Context) ([]application.ApplicationDeletionIntent, error)
}

type applicationDetailsService interface {
	Get(context.Context, int64) (application.Application, error)
	ListServices(context.Context, int64) ([]application.Service, error)
}

type applicationDomainService interface {
	ListDomains(context.Context, int64) ([]application.Domain, error)
	CreateDomain(context.Context, int64, string) (application.Domain, error)
	DeleteDomain(context.Context, int64, string) error
}

type applicationRoutingService interface {
	ListRoutings(context.Context, int64, int64) ([]application.Routing, error)
	CreateRouting(context.Context, int64, int64, application.RoutingInput) (application.Routing, error)
	UpdateRouting(context.Context, int64, int64, int64, application.RoutingInput) error
	DeleteRouting(context.Context, int64, int64, int64) error
}

type redlaunchDomainService interface {
	ListRedlaunchDomains(context.Context) ([]application.RedlaunchDomain, error)
	CreateRedlaunchDomain(context.Context, string) (application.RedlaunchDomain, error)
	DeleteRedlaunchDomain(context.Context, string) error
}

type applicationEnvironmentService interface {
	GetEnvironmentFiles(context.Context, int64) (application.EnvironmentFiles, error)
	GetEnvironmentSecretValue(context.Context, int64, string) (string, error)
}

type applicationEnvironmentEditor interface {
	AddEnvironmentVariable(context.Context, int64, string, string) error
	DeleteEnvironmentVariable(context.Context, int64, string) error
	MoveEnvironmentVariableToSecrets(context.Context, int64, string) error
	UpdateEnvironmentVariable(context.Context, int64, string, string, string) error
	AddEnvironmentSecret(context.Context, int64, string, string) error
	DeleteEnvironmentSecret(context.Context, int64, string) error
	MoveEnvironmentSecretToVariables(context.Context, int64, string) error
	UpdateEnvironmentSecret(context.Context, int64, string, string, string) error
}

type applicationEnvironmentSecretValueEditor interface {
	UpdateEnvironmentSecretValue(context.Context, int64, string, string, string, bool) error
}

type serviceDetailsService interface {
	GetServiceDetails(context.Context, int64, string) (application.ServiceDetails, error)
}

type serviceFullLogsService interface {
	GetServiceFullLogs(context.Context, int64, string) (string, error)
}

type serviceLogStreamService interface {
	OpenServiceLogs(context.Context, int64, string) (io.ReadCloser, error)
}

type serviceActionService interface {
	StartService(context.Context, int64, string) error
	StopService(context.Context, int64, string) error
	RestartService(context.Context, int64, string) error
	RunServiceOnce(context.Context, int64, string) error
	RunServiceOnceWithParameters(context.Context, int64, string, application.OneOffRunParameters) (application.OneOffRunResult, error)
	UpdatePostgreSQLCredentials(context.Context, int64, string, application.PostgreSQLCredentialsInput) (application.Service, error)
}

type serviceDeletionService interface {
	DeleteService(context.Context, int64, string) error
}

type serviceBackupService interface {
	GetBackupDetails(context.Context, int64, string) (application.BackupDetails, error)
	UpdateBackupSchedule(context.Context, int64, string, application.BackupScheduleInput) error
	RunBackupNow(context.Context, int64, string) (application.Backup, error)
	RestoreBackup(context.Context, int64, string, string) error
	DeleteBackup(context.Context, int64, string, string) error
	OpenBackup(context.Context, int64, string, string) (io.ReadCloser, application.Backup, error)
}

type postgresqlService interface {
	CreatePostgreSQLService(context.Context, int64, application.PostgreSQLServiceInput) (application.Service, error)
}

type postgresqlInputValidator interface {
	ValidatePostgreSQLServiceInput(application.PostgreSQLServiceInput) error
}

type redisService interface {
	CreateRedisService(context.Context, int64, application.RedisServiceInput) (application.Service, error)
}

type redisInputValidator interface {
	ValidateRedisServiceInput(application.RedisServiceInput) error
}

type applicationContainerService interface {
	CreateApplicationService(context.Context, int64, application.ApplicationServiceInput) (application.Service, error)
}

type proxyDetailsService interface {
	GetProxyDetails(context.Context) (application.ProxyDetails, error)
}

type proxyActionService interface {
	StartProxy(context.Context) error
	StopProxy(context.Context) error
	RestartProxy(context.Context) error
}

type dashboardDockerService interface {
	CollectDockerDashboard(context.Context) (service.DockerDashboard, error)
	PruneUnusedImages(context.Context) (uint64, error)
}

type dashboardMetricsService interface {
	Collect(context.Context) (systemmetrics.Snapshot, error)
}

type proxyFullLogsService interface {
	GetProxyFullLogs(context.Context) (string, error)
}

type proxyLogStreamService interface {
	OpenProxyLogs(context.Context) (io.ReadCloser, error)
}

type registryImageService interface {
	ListRegistryImages(context.Context) ([]application.RegistryImage, error)
}

type registryRetentionSettingsService interface {
	GetRetentionKeep(context.Context) (int, error)
	SetRetentionKeep(context.Context, int) error
	ListRetentionPolicies(context.Context) ([]application.RegistryRetentionPolicy, error)
	SetRepositoryRetention(context.Context, string, int) error
	DeleteRepositoryRetention(context.Context, string) error
}

type registryMaintenanceStateService interface {
	MaintenanceError() error
}

type registryMaintenanceRunner interface {
	RetainRegistryVersions(context.Context) (service.RegistryMaintenanceResult, error)
	CollectRegistryGarbage(context.Context) (service.RegistryMaintenanceResult, error)
}

type applicationContainerInputValidator interface {
	ValidateApplicationServiceInput(application.ApplicationServiceInput) error
}

type serverSSHKeyService interface {
	Username() string
	List(context.Context) ([]application.ServerSSHKey, error)
	Create(context.Context, application.ServerSSHKeyInput) (application.ServerSSHKeySetup, error)
	Revoke(context.Context, int64) error
}

type selfUpdateService interface {
	CurrentVersion() string
	CheckForUpdate(context.Context) (application.UpdateStatus, error)
	QueueReleaseUpdateWithProgress(context.Context, application.UpdateStatus, func(stage, message string)) error
	QueueReleaseUpdateWithOperationID(context.Context, string, application.UpdateStatus, func(stage, message string)) error
	UpdateState(context.Context) (application.UpdateState, bool, error)
	UpdateInProgress() bool
	HelperRunning(context.Context) (bool, error)
	ReconcileInterruptedUpdate(context.Context) error
}

type managementAccessService interface {
	QueueManagementAccessMode(context.Context, string) error
}

// ServerInfo contains the local machine identity shown in the application shell.
type ServerInfo struct {
	Hostname  string
	IPAddress string
}

// New constructs the HTTP handler for tests. Additional dependencies may provide the
// setup manager and application service used by the corresponding pages.
//
// Production code must use NewWithDependencies with an explicit Dependencies
// struct so required services (including authentication) fail fast.
func New(logger *slog.Logger, dependencies ...any) (*Handler, error) {
	if logger == nil {
		logger = slog.Default()
	}
	templates, err := template.New("redlaunch").Funcs(template.FuncMap{
		"applicationNameEditValue":    applicationNameEditValue,
		"serviceTypeClass":            serviceTypeClass,
		"serviceTypeLabel":            serviceTypeLabel,
		"servicePresetCategoryLabel":  servicePresetCategoryLabel,
		"serviceStatusClass":          serviceStatusClass,
		"serviceIsRunning":            serviceIsRunning,
		"serviceIsStopped":            serviceIsStopped,
		"serviceCreatedAt":            serviceCreatedAtText,
		"serviceCreatedAtISO":         serviceCreatedAtISO,
		"serviceCreatedAtTitle":       serviceCreatedAtTitle,
		"serviceSSHTunnelCommands":    serviceSSHTunnelCommands,
		"proxyCreatedAt":              proxyCreatedAtText,
		"proxyCreatedAtISO":           proxyCreatedAtISO,
		"proxyCreatedAtTitle":         proxyCreatedAtTitle,
		"serviceDetailsPath":          serviceDetailsPath,
		"serviceDeleteDialog":         serviceDeleteDialog,
		"backupDownloadPath":          backupDownloadPath,
		"backupTime":                  backupTimeText,
		"backupTimeISO":               backupTimeISO,
		"backupAt":                    backupAtText,
		"backupAtISO":                 backupAtISO,
		"backupSize":                  backupSizeText,
		"backupStatusClass":           backupStatusClass,
		"backupStatusIcon":            backupStatusIcon,
		"backupStatusText":            backupStatusText,
		"backupScheduleType":          backupScheduleTypeText,
		"backupWeekday":               backupWeekdayText,
		"serviceLogLines":             serviceLogLines,
		"proxyLogLines":               proxyLogLines,
		"serviceActionPresentTense":   serviceActionPresentTense,
		"oneOffRunEnvironmentKeys":    application.OneOffRunEnvironmentKeys,
		"routingHost":                 routingHost,
		"environmentSensitive":        environmentSensitive,
		"dashboardPercent":            dashboardPercent,
		"dashboardSize":               dashboardSize,
		"dashboardTime":               dashboardTime,
		"dashboardTimeISO":            dashboardTimeISO,
		"dashboardMetricsScope":       dashboardMetricsScope,
		"dashboardMetricsScopeDetail": dashboardMetricsScopeDetail,
		"dashboardMetricAge":          dashboardMetricAge,
		"registryPushedAt":            registryPushedAtText,
		"registryPushedAtISO":         registryPushedAtISO,
		"registryPushedAtTitle":       registryPushedAtTitle,
		"registryTime":                registryTimeText,
		"registryTimeISO":             registryTimeISO,
		"registryTimeTitle":           registryTimeTitle,
		"versionDigestShort":          versionDigestShort,
		"managedBackupDownloadPath":   managedDatabasesBackupDownloadPath,
		"databaseWorkspacePath":       managedDatabaseWorkspacePath,
		"engineName":                  application.ManagedDatabaseProviderName,
		"dashboardRatio":              dashboardRatio,
		"dashboardDiskTotal":          func(d systemmetrics.Disk) uint64 { return d.TotalBytes },
		"dashboardChartData": func(trends []service.ServiceTrend, memory bool) any {
			return struct {
				Trends []service.ServiceTrend
				Memory bool
			}{trends, memory}
		},
		"dashboardTrendMax":    dashboardTrendMax,
		"dashboardTrendScale":  dashboardTrendScale,
		"dashboardTrendColor":  func(i int) int { return i % 5 },
		"dashboardTrendPoints": dashboardTrendPoints,
	}).ParseFS(embeddedFiles, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	csrfToken, err := httpsecurity.NewCSRFToken()
	if err != nil {
		return nil, fmt.Errorf("create CSRF token: %w", err)
	}
	manager := setupManager(noSetupManager{})
	applications := applicationService(noApplicationService{})
	var appCloner applicationCloner
	var appRenamer applicationRenamer
	var applicationImporter applicationComposeImporter
	var applicationEnvironmentImporter applicationEnvironmentFileImporter
	details := applicationDetailsService(noApplicationService{})
	domains := applicationDomainService(noApplicationService{})
	routings := applicationRoutingService(noApplicationService{})
	redlaunchDomains := redlaunchDomainService(noApplicationService{})
	environment := applicationEnvironmentService(noApplicationService{})
	editor := applicationEnvironmentEditor(noApplicationService{})
	var serviceDetails serviceDetailsService
	serviceActions := serviceActionService(noApplicationService{})
	var versionDeploys versionDeploymentService
	serviceDeletion := serviceDeletionService(noApplicationService{})
	applicationDeletion := applicationDeletionService(noApplicationService{})
	var backupManager serviceBackupService
	postgres := postgresqlService(noApplicationService{})
	redis := redisService(noApplicationService{})
	applicationContainer := applicationContainerService(noApplicationService{})
	var managedDatabases managedDatabasesService
	var serverSSHKeys serverSSHKeyService
	var users userManagementService
	var apiTokens apiTokenService
	var oauth oauthService
	proxy := proxyDetailsService(noProxyService{})
	proxyActions := proxyActionService(noProxyService{})
	var registryImages registryImageService
	dashboardMetrics := dashboardMetricsService(systemmetrics.New())
	var dashboardDocker dashboardDockerService
	var authentication authenticationService
	var selfUpdater selfUpdateService
	var managementAccess managementAccessService
	security := SecurityConfig{AccessMode: accessModeSSHOnly}
	for _, dependency := range dependencies {
		switch dependency := dependency.(type) {
		case nil:
			continue
		case setupManager:
			if dependency != nil {
				manager = dependency
			}
		case applicationService:
			if dependency != nil {
				applications = dependency
				if cloner, ok := dependency.(applicationCloner); ok {
					appCloner = cloner
				}
				if renamer, ok := dependency.(applicationRenamer); ok {
					appRenamer = renamer
				}
				if importer, ok := dependency.(applicationComposeImporter); ok {
					applicationImporter = importer
				}
				if importer, ok := dependency.(applicationEnvironmentFileImporter); ok {
					applicationEnvironmentImporter = importer
				}
				if proxyDependency, ok := dependency.(proxyDetailsService); ok {
					proxy = proxyDependency
				}
				if proxyActionDependency, ok := dependency.(proxyActionService); ok {
					proxyActions = proxyActionDependency
				}
				if registryDependency, ok := dependency.(registryImageService); ok {
					registryImages = registryDependency
				}
				if applicationDeletionDependency, ok := dependency.(applicationDeletionService); ok {
					applicationDeletion = applicationDeletionDependency
				}
				if applicationContainerDependency, ok := dependency.(applicationContainerService); ok {
					applicationContainer = applicationContainerDependency
				}
				if detailsDependency, ok := dependency.(applicationDetailsService); ok {
					details = detailsDependency
				}
				if serviceDetailsDependency, ok := dependency.(serviceDetailsService); ok {
					serviceDetails = serviceDetailsDependency
				}
				if postgresDependency, ok := dependency.(postgresqlService); ok {
					postgres = postgresDependency
				}
				if redisDependency, ok := dependency.(redisService); ok {
					redis = redisDependency
				}
				if serviceActionsDependency, ok := dependency.(serviceActionService); ok {
					serviceActions = serviceActionsDependency
				}
				if versionDeployDependency, ok := dependency.(versionDeploymentService); ok {
					versionDeploys = versionDeployDependency
				}
				if serviceDeletionDependency, ok := dependency.(serviceDeletionService); ok {
					serviceDeletion = serviceDeletionDependency
				}
				if backupDependency, ok := dependency.(serviceBackupService); ok {
					backupManager = backupDependency
				}
				if environmentDependency, ok := dependency.(applicationEnvironmentService); ok {
					environment = environmentDependency
				}
				if editorDependency, ok := dependency.(applicationEnvironmentEditor); ok {
					editor = editorDependency
				}
				if domainsDependency, ok := dependency.(applicationDomainService); ok {
					domains = domainsDependency
				}
				if routingsDependency, ok := dependency.(applicationRoutingService); ok {
					routings = routingsDependency
				}
				if redlaunchDependency, ok := dependency.(redlaunchDomainService); ok {
					redlaunchDomains = redlaunchDependency
				}
			}
		case applicationDetailsService:
			if dependency != nil {
				details = dependency
				if renamer, ok := dependency.(applicationRenamer); ok {
					appRenamer = renamer
				}
				if importer, ok := dependency.(applicationComposeImporter); ok {
					applicationImporter = importer
				}
				if importer, ok := dependency.(applicationEnvironmentFileImporter); ok {
					applicationEnvironmentImporter = importer
				}
				if applicationDeletionDependency, ok := dependency.(applicationDeletionService); ok {
					applicationDeletion = applicationDeletionDependency
				}
				if serviceDetailsDependency, ok := dependency.(serviceDetailsService); ok {
					serviceDetails = serviceDetailsDependency
				}
				if serviceDeletionDependency, ok := dependency.(serviceDeletionService); ok {
					serviceDeletion = serviceDeletionDependency
				}
				if backupDependency, ok := dependency.(serviceBackupService); ok {
					backupManager = backupDependency
				}
				if environmentDependency, ok := dependency.(applicationEnvironmentService); ok {
					environment = environmentDependency
				}
				if editorDependency, ok := dependency.(applicationEnvironmentEditor); ok {
					editor = editorDependency
				}
				if domainsDependency, ok := dependency.(applicationDomainService); ok {
					domains = domainsDependency
				}
				if routingsDependency, ok := dependency.(applicationRoutingService); ok {
					routings = routingsDependency
				}
			}
		case applicationDomainService:
			if dependency != nil {
				domains = dependency
			}
		case applicationRoutingService:
			if dependency != nil {
				routings = dependency
			}
		case redlaunchDomainService:
			if dependency != nil {
				redlaunchDomains = dependency
			}
		case applicationEnvironmentService:
			if dependency != nil {
				environment = dependency
				if importer, ok := dependency.(applicationEnvironmentFileImporter); ok {
					applicationEnvironmentImporter = importer
				}
				if editorDependency, ok := dependency.(applicationEnvironmentEditor); ok {
					editor = editorDependency
				}
			}
		case applicationEnvironmentEditor:
			if dependency != nil {
				editor = dependency
				if importer, ok := dependency.(applicationEnvironmentFileImporter); ok {
					applicationEnvironmentImporter = importer
				}
			}
		case serviceDetailsService:
			if dependency != nil {
				serviceDetails = dependency
				if serviceDeletionDependency, ok := dependency.(serviceDeletionService); ok {
					serviceDeletion = serviceDeletionDependency
				}
			}
		case serviceActionService:
			if dependency != nil {
				serviceActions = dependency
				if serviceDeletionDependency, ok := dependency.(serviceDeletionService); ok {
					serviceDeletion = serviceDeletionDependency
				}
			}
		case versionDeploymentService:
			if dependency != nil {
				versionDeploys = dependency
			}
		case serviceDeletionService:
			if dependency != nil {
				serviceDeletion = dependency
			}
		case applicationDeletionService:
			if dependency != nil {
				applicationDeletion = dependency
			}
		case applicationCloner:
			if dependency != nil {
				appCloner = dependency
			}
		case applicationRenamer:
			if dependency != nil {
				appRenamer = dependency
			}
		case applicationComposeImporter:
			if dependency != nil {
				applicationImporter = dependency
				if importer, ok := dependency.(applicationEnvironmentFileImporter); ok {
					applicationEnvironmentImporter = importer
				}
			}
		case applicationEnvironmentFileImporter:
			if dependency != nil {
				applicationEnvironmentImporter = dependency
			}
		case serviceBackupService:
			if dependency != nil {
				backupManager = dependency
			}
		case managedDatabasesService:
			if dependency != nil {
				managedDatabases = dependency
			}
		case postgresqlService:
			if dependency != nil {
				postgres = dependency
			}
		case redisService:
			if dependency != nil {
				redis = dependency
			}
		case applicationContainerService:
			if dependency != nil {
				applicationContainer = dependency
			}
		case serverSSHKeyService:
			if dependency != nil {
				serverSSHKeys = dependency
			}
		case userManagementService:
			users = dependency
		case apiTokenService:
			if dependency != nil {
				apiTokens = dependency
			}
		case oauthService:
			if dependency != nil {
				oauth = dependency
			}
		case proxyDetailsService:
			if dependency != nil {
				proxy = dependency
				if proxyActionDependency, ok := dependency.(proxyActionService); ok {
					proxyActions = proxyActionDependency
				}
			}
		case proxyActionService:
			if dependency != nil {
				proxyActions = dependency
			}
		case registryImageService:
			if dependency != nil {
				registryImages = dependency
			}
		case dashboardDockerService:
			dashboardDocker = dependency
		case dashboardMetricsService:
			if dependency != nil {
				dashboardMetrics = dependency
			}
		case selfUpdateService:
			if dependency != nil {
				selfUpdater = dependency
			}
		case managementAccessService:
			if dependency != nil {
				managementAccess = dependency
			}
		case authenticationService:
			if dependency != nil {
				authentication = dependency
			}
		case SecurityConfig:
			security = dependency
		default:
			return nil, fmt.Errorf("unsupported handler dependency %T", dependency)
		}
	}
	security.AccessMode = strings.ToLower(strings.TrimSpace(security.AccessMode))
	if security.AccessMode == "" {
		security.AccessMode = accessModeSSHOnly
	}
	if security.AccessMode != accessModeSSHOnly && security.AccessMode != accessModeManagedHTTPS {
		return nil, fmt.Errorf("unsupported management access mode %q", security.AccessMode)
	}
	setupJobs := newSetupJobStore()
	postgresJobs := newPostgresJobStore()
	redisJobs := newRedisServiceJobStore()
	applicationContainerJobs := newApplicationContainerJobStore()
	serviceDeleteJobs := newServiceDeleteJobStore()
	applicationDeleteJobs := newApplicationDeleteJobStore()
	backupJobs := newBackupJobStore()
	managedDatabasesJobs := newManagedDatabasesJobStore()
	selfUpdateJobs := newSelfUpdateJobStore()
	apiRunJobs := newAPIRunJobStore()
	managementJobs := &managementJobStore{jobs: make(map[string]*managementJob)}
	serviceActionJobs := newServiceActionJobStore()
	applicationVersionJobs := newApplicationVersionJobStore()
	proxyActionJobs := newProxyActionJobStore()
	registryMaintenanceJobs := newRegistryMaintenanceJobStore()
	jobs := newTrackedJobRuntime(context.Background(), defaultTrackedJobWorkers, defaultTrackedJobTimeout)
	jobs.registerCleanup(setupJobs.expire)
	jobs.registerCleanup(postgresJobs.expire)
	jobs.registerCleanup(redisJobs.expire)
	jobs.registerCleanup(applicationContainerJobs.expire)
	jobs.registerCleanup(serviceDeleteJobs.expire)
	jobs.registerCleanup(applicationDeleteJobs.expire)
	jobs.registerCleanup(backupJobs.expire)
	jobs.registerCleanup(managedDatabasesJobs.expire)
	jobs.registerCleanup(selfUpdateJobs.expire)
	jobs.registerCleanup(apiRunJobs.expire)
	jobs.registerCleanup(managementJobs.expire)
	jobs.registerCleanup(serviceActionJobs.expire)
	jobs.registerCleanup(applicationVersionJobs.expire)
	jobs.registerCleanup(proxyActionJobs.expire)
	jobs.registerCleanup(registryMaintenanceJobs.expire)
	return &Handler{
		templates:                      templates,
		logger:                         logger,
		server:                         discoverServerInfo(),
		setupManager:                   manager,
		applicationManager:             applications,
		applicationCloner:              appCloner,
		applicationRenamer:             appRenamer,
		applicationImporter:            applicationImporter,
		applicationEnvironmentImporter: applicationEnvironmentImporter,
		applicationDetails:             details,
		applicationDomains:             domains,
		applicationRoutings:            routings,
		redlaunchDomains:               redlaunchDomains,
		applicationEnvironment:         environment,
		applicationEditor:              editor,
		serviceDetails:                 serviceDetails,
		serviceActions:                 serviceActions,
		versionDeploys:                 versionDeploys,
		serviceDeletion:                serviceDeletion,
		applicationDeletion:            applicationDeletion,
		backupManager:                  backupManager,
		postgresManager:                postgres,
		redisManager:                   redis,
		applicationContainerManager:    applicationContainer,
		managedDatabases:               managedDatabases,
		serverSSHKeys:                  serverSSHKeys,
		users:                          users,
		apiTokens:                      apiTokens,
		oauth:                          oauth,
		apiRunJobs:                     apiRunJobs,
		managementJobs:                 managementJobs,
		proxyManager:                   proxy,
		proxyActions:                   proxyActions,
		registryImages:                 registryImages,
		registryMaintenanceJobs:        registryMaintenanceJobs,
		dashboardMetrics:               dashboardMetrics,
		dashboardDocker:                dashboardDocker,
		authentication:                 authentication,
		selfUpdater:                    selfUpdater,
		managementAccess:               managementAccess,
		setupJobs:                      setupJobs,
		postgresJobs:                   postgresJobs,
		redisJobs:                      redisJobs,
		applicationContainerJobs:       applicationContainerJobs,
		serviceDeleteJobs:              serviceDeleteJobs,
		applicationDeleteJobs:          applicationDeleteJobs,
		backupJobs:                     backupJobs,
		managedDatabasesJobs:           managedDatabasesJobs,
		selfUpdateJobs:                 selfUpdateJobs,
		serviceActionJobs:              serviceActionJobs,
		applicationVersionJobs:         applicationVersionJobs,
		proxyActionJobs:                proxyActionJobs,
		jobs:                           jobs,
		logDownloads:                   make(chan struct{}, maxConcurrentLogDownloads),
		csrfToken:                      csrfToken,
		accessMode:                     security.AccessMode,
		cookieSecure:                   security.CookieSecure,
	}, nil
}

// Routes returns the complete application HTTP handler.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.index)
	mux.HandleFunc("GET /login", h.login)
	mux.HandleFunc("POST /login", h.passwordLogin)
	mux.HandleFunc("GET /auth/google", h.googleLogin)
	mux.HandleFunc("GET /auth/google/callback", h.googleCallback)
	mux.HandleFunc("POST /logout", h.logout)
	mux.HandleFunc("POST /setup", h.setup)
	mux.HandleFunc("GET /setup/status", h.setupStatus)
	mux.HandleFunc("GET /applications", h.applications)
	mux.HandleFunc("GET /dashboard", h.dashboard)
	mux.HandleFunc("GET /dashboard/metrics", h.dashboardMetricsFragment)
	mux.HandleFunc("POST /dashboard/images/prune", h.dashboardPruneImages)
	mux.HandleFunc("GET /dashboard/images/prune", h.dashboard)
	mux.HandleFunc("GET /proxy", h.proxyPage)
	mux.HandleFunc("GET /proxy/settings", h.proxySettingsPage)
	mux.HandleFunc("POST /proxy/settings", h.proxySettingsPage)
	mux.HandleFunc("GET /applications/{id}/proxy-settings", h.proxySettingsPage)
	mux.HandleFunc("POST /applications/{id}/proxy-settings", h.proxySettingsPage)
	mux.HandleFunc("POST /proxy/start", h.startProxy)
	mux.HandleFunc("POST /proxy/stop", h.stopProxy)
	mux.HandleFunc("POST /proxy/restart", h.restartProxy)
	mux.HandleFunc("GET /proxy/action/status", h.proxyActionStatus)
	mux.HandleFunc("GET /proxy/logs/download", h.downloadProxyLogs)
	mux.HandleFunc("GET /registry", h.registryPage)
	mux.HandleFunc("POST /registry/retention/default", h.setRegistryDefaultRetention)
	mux.HandleFunc("POST /registry/retention/repository", h.setRegistryRepositoryRetention)
	mux.HandleFunc("POST /registry/purge", h.purgeRegistryImages)
	mux.HandleFunc("POST /registry/garbage-collect", h.garbageCollectRegistry)
	mux.HandleFunc("GET /registry/maintenance/status", h.registryMaintenanceStatus)
	mux.HandleFunc("GET /databases", h.databasesPage)
	mux.HandleFunc("POST /databases/enable", h.enableManagedDatabases)
	mux.HandleFunc("GET /databases/enable/status", h.managedDatabasesEnableStatus)
	mux.HandleFunc("POST /databases/disable", h.disableManagedDatabases)
	mux.HandleFunc("POST /databases/start", h.managedDatabasesClusterAction("start"))
	mux.HandleFunc("POST /databases/stop", h.managedDatabasesClusterAction("stop"))
	mux.HandleFunc("POST /databases/restart", h.managedDatabasesClusterAction("restart"))
	mux.HandleFunc("POST /databases/create", h.createManagedDatabase)
	mux.HandleFunc("GET /databases/{name}", h.databaseWorkspace)
	mux.HandleFunc("POST /databases/{name}/query", h.databaseWorkspace)
	mux.HandleFunc("POST /databases/{name}/import", h.importDatabaseDump)
	mux.HandleFunc("POST /databases/drop", h.dropManagedDatabase)
	mux.HandleFunc("POST /databases/users/create", h.createManagedDatabaseUser)
	mux.HandleFunc("POST /databases/users/password", h.updateManagedDatabaseUserPassword)
	mux.HandleFunc("POST /databases/users/permissions", h.setManagedDatabaseUserPermissions)
	mux.HandleFunc("POST /databases/users/delete", h.deleteManagedDatabaseUser)
	mux.HandleFunc("POST /databases/backups/schedule", h.updateManagedBackupSchedule)
	mux.HandleFunc("POST /databases/backups/run", h.runManagedBackupNow)
	mux.HandleFunc("POST /databases/backups/restore", h.restoreManagedBackup)
	mux.HandleFunc("POST /databases/backups/delete", h.deleteManagedBackup)
	mux.HandleFunc("GET /databases/backups/download", h.downloadManagedBackup)
	mux.HandleFunc("GET /databases/backups/status", h.managedBackupStatus)
	mux.HandleFunc("GET /databases/logs/download", h.downloadManagedLogs)
	mux.HandleFunc("GET /applications/{id}", h.applicationDetailsPage)
	mux.HandleFunc("POST /applications/{id}/import", h.importDockerComposeProject)
	mux.HandleFunc("POST /applications/{id}/import/preview", h.previewDockerComposeProject)
	mux.HandleFunc("POST /applications/{id}/environment/import", h.importApplicationEnvironmentFiles)
	mux.HandleFunc("POST /applications/{id}/delete", h.deleteApplication)
	mux.HandleFunc("POST /applications/{id}/clone", h.cloneApplication)
	mux.HandleFunc("POST /applications/{id}/rename", h.renameApplication)
	mux.HandleFunc("GET /applications/{id}/delete/status", h.applicationDeleteStatus)
	mux.HandleFunc("POST /applications/{id}/variables", h.updateApplicationVariable)
	mux.HandleFunc("POST /applications/{id}/variables/delete", h.deleteApplicationVariable)
	mux.HandleFunc("POST /applications/{id}/variables/move-to-secrets", h.moveApplicationVariableToSecrets)
	mux.HandleFunc("POST /applications/{id}/secrets", h.updateApplicationSecret)
	mux.HandleFunc("GET /applications/{id}/secrets/value", h.revealApplicationSecret)
	mux.HandleFunc("POST /applications/{id}/secrets/delete", h.deleteApplicationSecret)
	mux.HandleFunc("POST /applications/{id}/secrets/move-to-variables", h.moveApplicationSecretToVariables)
	mux.HandleFunc("POST /applications/{id}/domains", h.createApplicationDomain)
	mux.HandleFunc("POST /applications/{id}/domains/delete", h.deleteApplicationDomain)
	mux.HandleFunc("GET /applications/{id}/domains/{domainID}/routing", h.applicationRoutingPage)
	mux.HandleFunc("POST /applications/{id}/domains/{domainID}/routing", h.saveApplicationRouting)
	mux.HandleFunc("POST /applications/{id}/domains/{domainID}/routing/delete", h.deleteApplicationRouting)
	mux.HandleFunc("GET /settings", h.settingsPage)
	mux.HandleFunc("POST /settings/users", h.createUser)
	mux.HandleFunc("POST /settings/users/password", h.changeUserPassword)
	mux.HandleFunc("POST /settings/users/delete", h.deleteUser)
	mux.HandleFunc("POST /settings/users/email", h.assignUserEmail)
	mux.HandleFunc("GET /help", h.helpPage)
	mux.HandleFunc("GET /help/{guide}", h.helpPage)
	mux.HandleFunc("POST /settings/domains", h.createRedlaunchDomain)
	mux.HandleFunc("POST /settings/domains/delete", h.deleteRedlaunchDomain)
	mux.HandleFunc("POST /settings/ssh-keys", h.createServerSSHKey)
	mux.HandleFunc("POST /settings/ssh-keys/delete", h.revokeServerSSHKey)
	mux.HandleFunc("POST /settings/api-tokens", h.createAPIToken)
	mux.HandleFunc("POST /settings/api-tokens/delete", h.revokeAPIToken)
	mux.HandleFunc("POST /settings/mcp-connections/delete", h.revokeMCPConnection)
	mux.HandleFunc("POST /settings/update", h.updateRedlaunch)
	mux.HandleFunc("GET /settings/update/check", h.checkRedlaunchUpdate)
	mux.HandleFunc("POST /settings/management-access", h.saveManagementAccess)
	mux.HandleFunc("GET /settings/update/status", h.selfUpdateStatus)
	mux.HandleFunc("GET /applications/{id}/services/{service}", h.serviceDetailsPage)
	mux.HandleFunc("POST /applications/{id}/services/{service}/start", h.startService)
	mux.HandleFunc("POST /applications/{id}/services/{service}/stop", h.stopService)
	mux.HandleFunc("POST /applications/{id}/services/{service}/restart", h.restartService)
	mux.HandleFunc("POST /applications/{id}/services/{service}/run", h.runServiceOnce)
	mux.HandleFunc("POST /applications/{id}/services/{service}/run-with-parameters", h.runServiceWithParameters)
	mux.HandleFunc("GET /applications/{id}/services/{service}/action/output", h.serviceActionOutput)
	mux.HandleFunc("GET /applications/{id}/services/{service}/action/output/dialog", h.serviceActionOutputDialog)
	mux.HandleFunc("POST /applications/{id}/services/{service}/credentials", h.updatePostgresCredentials)
	mux.HandleFunc("POST /applications/{id}/services/{service}/delete", h.deleteService)
	mux.HandleFunc("GET /applications/{id}/services/{service}/delete/volumes", h.serviceDeletionVolumes)
	mux.HandleFunc("GET /applications/{id}/services/{service}/delete/status", h.serviceDeleteStatus)
	mux.HandleFunc("GET /applications/{id}/services/{service}/action/status", h.serviceActionStatus)
	mux.HandleFunc("POST /applications/{id}/services/{service}/versions/deploy", h.deployServiceVersion)
	mux.HandleFunc("POST /applications/{id}/versions/deploy", h.deployApplicationVersion)
	mux.HandleFunc("GET /applications/{id}/versions/deploy/status", h.applicationVersionStatus)
	mux.HandleFunc("GET /applications/{id}/services/{service}/logs/download", h.downloadServiceLogs)
	mux.HandleFunc("POST /applications/{id}/services/{service}/backups/schedule", h.updateBackupSchedule)
	mux.HandleFunc("POST /applications/{id}/services/{service}/backups/run", h.runBackupNow)
	mux.HandleFunc("POST /applications/{id}/services/{service}/backups/restore", h.restoreBackup)
	mux.HandleFunc("POST /applications/{id}/services/{service}/backups/delete", h.deleteBackup)
	mux.HandleFunc("GET /applications/{id}/services/{service}/backups/status", h.backupStatus)
	mux.HandleFunc("GET /applications/{id}/services/{service}/backups/download", h.downloadBackup)
	mux.HandleFunc("GET /applications/{id}/services/postgresql/new", h.postgreSQLServicePage)
	mux.HandleFunc("GET /applications/{id}/services/postgresql/status", h.postgreSQLServiceStatus)
	mux.HandleFunc("POST /applications/{id}/services/postgresql/new", h.createPostgreSQLService)
	mux.HandleFunc("GET /applications/{id}/services/redis/new", h.redisServicePage)
	mux.HandleFunc("GET /applications/{id}/services/redis/status", h.redisServiceStatus)
	mux.HandleFunc("POST /applications/{id}/services/redis/new", h.createRedisService)
	mux.HandleFunc("GET /applications/{id}/services/application/new", h.applicationContainerPage)
	mux.HandleFunc("GET /applications/{id}/services/application/status", h.applicationContainerStatus)
	mux.HandleFunc("POST /applications/{id}/services/application/new", h.createApplicationContainer)
	mux.HandleFunc("GET /applications/{id}/services/{service}/edit", h.editApplicationContainerPage)
	mux.HandleFunc("POST /applications/{id}/services/{service}/edit", h.updateApplicationContainer)
	mux.HandleFunc("POST /applications", h.createApplication)
	mux.HandleFunc("GET /healthz", h.health)
	h.registerMachineAPIRoutes(mux)
	mux.HandleFunc("/mcp/manage", h.mcpHTTP)
	mux.HandleFunc("/mcp/apps/{id}", h.mcpHTTP)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp/manage", h.mcpProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp/apps/{id}", h.mcpProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", h.oauthMetadata)
	mux.HandleFunc("POST /oauth/register", h.oauthRegister)
	mux.HandleFunc("GET /oauth/authorize", h.oauthAuthorize)
	mux.HandleFunc("POST /oauth/authorize", h.oauthAuthorizeDecision)
	mux.HandleFunc("POST /oauth/token", h.oauthToken)
	mux.HandleFunc("POST /oauth/revoke", h.oauthRevoke)
	static, err := fs.Sub(embeddedFiles, "static")
	if err == nil {
		mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	} else {
		h.logger.Error("mount static files", "error", err)
	}
	if err := webassets.Register(mux); err != nil {
		h.logger.Error("mount shared static files", "error", err)
	}
	return httpsecurity.Headers(h.withOriginCheck(h.withCSRFProtection(h.withAuthentication(mux))))
}

func (h *Handler) index(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	progress, ok := h.setupProgress(r)
	if !ok && r.URL.Query().Get("setup_job") != "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{}, progress)
		return
	}
	h.writeDashboardPage(w, r, http.StatusOK, h.dashboardData(r.Context()), progress)
}

func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if !needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "The setup request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		h.writeSetupPage(w, r, http.StatusForbidden, setupPageData{
			Error:           "This setup page expired. Submit the refreshed form to continue.",
			InstallProxy:    r.Form.Get("proxy") == "on",
			InstallRegistry: r.Form.Get("registry") == "on",
		})
		return
	}

	setupData := setupPageData{
		InstallProxy:    r.Form.Get("proxy") == "on",
		InstallRegistry: r.Form.Get("registry") == "on",
	}
	job, created, err := h.setupJobs.createUnique(setupData.InstallProxy, setupData.InstallRegistry)
	if err != nil {
		h.logger.Error("create setup job", "error", err)
		http.Error(w, "The setup job could not be created.", http.StatusInternalServerError)
		return
	}
	if created {
		if err := h.startTrackedJob("setup", func(ctx context.Context) {
			h.runSetupJob(ctx, job, setupData.InstallProxy, setupData.InstallRegistry)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit setup job", "error", err)
			http.Error(w, "The setup system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
	}

	location := "/?setup_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) setupStatus(w http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The setup job ID is required.", http.StatusBadRequest)
		return
	}
	job := h.setupJobs.get(jobID)
	if job == nil {
		http.Error(w, "The setup job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	progress := job.snapshot()
	h.writeTemplateStatus(w, "setup-progress.html", pageData{SetupProgress: &progress}, http.StatusOK)
}

func (h *Handler) applications(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}
	items, err := h.applicationManager.List(r.Context())
	if err != nil {
		h.logger.Error("list applications", "error", err)
		http.Error(w, "The applications could not be read.", http.StatusInternalServerError)
		return
	}
	h.writeApplicationPage(w, r, http.StatusOK, applicationPageData{
		Applications:     items,
		PendingDeletions: h.pendingApplicationDeletions(r.Context()),
	})
}

func (h *Handler) applicationDetailsPage(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	postgresProgress, ok := h.postgreSQLProgress(id, r.URL.Query().Get("postgres_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	redisProgress, ok := h.redisProgress(id, r.URL.Query().Get("redis_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	applicationProgress, ok := h.applicationContainerProgress(id, r.URL.Query().Get("application_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	serviceDeleteProgress, ok := h.serviceDeleteProgress(id, r.URL.Query().Get("service_delete_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	applicationDeleteProgress, ok := h.applicationDeleteProgress(r.Context(), id, r.URL.Query().Get("application_delete_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	versionDeployProgress, ok := h.applicationVersionProgress(id, r.URL.Query().Get("version_deploy_job"))
	if !ok {
		http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}

	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		if applicationDeleteProgress != nil {
			h.writeApplicationDeleteProgressPage(w, r, http.StatusOK, applicationDeleteProgress)
			return
		}
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get application details", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.ServiceDeleteProgress = serviceDeleteProgress
	data.ApplicationDeleteProgress = applicationDeleteProgress
	data.VersionDeployProgress = versionDeployProgress
	data.ClonedFrom = clonedFromSourceID(r)
	h.writeApplicationDetailsPage(w, r, http.StatusOK, data, postgresProgress, redisProgress, applicationProgress)
}

const maxComposeImportBody = application.MaxComposeFileSize + 256*1024

func (h *Handler) importDockerComposeProject(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if h.applicationImporter == nil {
		h.logger.Error("import Docker Compose project without an importer", "application_id", id)
		http.Error(w, "The Docker Compose importer is not configured.", http.StatusInternalServerError)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxComposeImportBody)
	parseErr := r.ParseMultipartForm(application.MaxComposeFileSize)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if parseErr != nil {
		h.renderApplicationImportError(w, r, id, "Choose a Docker Compose file no larger than 4 MB.", http.StatusBadRequest)
		return
	}

	if !h.validRequestCSRF(r) {
		http.Error(w, "This application page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	file, _, err := r.FormFile("compose_file")
	if err != nil {
		h.renderApplicationImportError(w, r, id, "Choose a Docker Compose file.", http.StatusBadRequest)
		return
	}
	contents, readErr := io.ReadAll(io.LimitReader(file, application.MaxComposeFileSize+1))
	_ = file.Close()
	if readErr != nil {
		h.renderApplicationImportError(w, r, id, "The Docker Compose file could not be read.", http.StatusBadRequest)
		return
	}
	if len(contents) > application.MaxComposeFileSize {
		h.renderApplicationImportError(w, r, id, "Compose files must be 4 MB or smaller.", http.StatusBadRequest)
		return
	}

	_, err = h.importDockerComposeProjectWithSelection(r, id, contents)
	if err != nil {
		status := http.StatusInternalServerError
		if composeImportUserError(err) {
			status = http.StatusBadRequest
		}
		h.renderApplicationImportError(w, r, id, composeImportUserMessage(err), status)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (h *Handler) importDockerComposeProjectWithSelection(r *http.Request, id int64, contents []byte) ([]application.Service, error) {
	if r.Form.Get("import_selective") != "1" {
		return h.applicationImporter.ImportDockerComposeProject(r.Context(), id, contents)
	}
	selection := application.ComposeImportSelection{
		Services:  append([]string(nil), r.Form["import_service"]...),
		Volumes:   append([]string(nil), r.Form["import_volume"]...),
		Networks:  append([]string(nil), r.Form["import_network"]...),
		Selective: true,
	}
	return h.applicationImporter.ImportDockerComposeProjectWithSelection(r.Context(), id, contents, selection)
}

func (h *Handler) previewDockerComposeProject(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Error(w, "Setup is not complete.", http.StatusForbidden)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if h.applicationImporter == nil {
		h.logger.Error("preview Docker Compose project without an importer", "application_id", id)
		http.Error(w, "The Docker Compose importer is not configured.", http.StatusInternalServerError)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxComposeImportBody)
	parseErr := r.ParseMultipartForm(application.MaxComposeFileSize)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if parseErr != nil {
		h.writeComposeImportPreviewError(w, "Choose a Docker Compose file no larger than 4 MB.", http.StatusBadRequest)
		return
	}

	if !h.validRequestCSRF(r) {
		http.Error(w, "This application page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	file, _, err := r.FormFile("compose_file")
	if err != nil {
		h.writeComposeImportPreviewError(w, "Choose a Docker Compose file.", http.StatusBadRequest)
		return
	}
	contents, readErr := io.ReadAll(io.LimitReader(file, application.MaxComposeFileSize+1))
	_ = file.Close()
	if readErr != nil {
		h.writeComposeImportPreviewError(w, "The Docker Compose file could not be read.", http.StatusBadRequest)
		return
	}
	if len(contents) > application.MaxComposeFileSize {
		h.writeComposeImportPreviewError(w, "Compose files must be 4 MB or smaller.", http.StatusBadRequest)
		return
	}

	preview, err := h.applicationImporter.PreviewDockerComposeProject(r.Context(), id, contents)
	if err != nil {
		if preview != nil {
			// Parsing succeeded but policy rejects the file. Show what was
			// found alongside the reason so the dialog explains the block.
			h.writeComposeImportPreview(w, preview, composeImportUserMessage(err), false)
			return
		}
		status := http.StatusInternalServerError
		if composeImportUserError(err) {
			status = http.StatusBadRequest
		}
		h.writeComposeImportPreviewError(w, composeImportUserMessage(err), status)
		return
	}
	h.writeComposeImportPreview(w, preview, "", true)
}

type composeImportPreviewPageData struct {
	Preview     *application.ComposeImportPreview
	Error       string
	Importable  bool
	HasServices bool
	HasVolumes  bool
	HasNetworks bool
}

func (h *Handler) writeComposeImportPreview(w http.ResponseWriter, preview *application.ComposeImportPreview, previewError string, importable bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	data := composeImportPreviewPageData{
		Preview:     preview,
		Error:       previewError,
		Importable:  importable && preview != nil && len(preview.Services) > 0,
		HasServices: preview != nil && len(preview.Services) > 0,
		HasVolumes:  preview != nil && len(preview.Volumes) > 0,
		HasNetworks: preview != nil && len(preview.Networks) > 0,
	}
	if err := h.templates.ExecuteTemplate(w, "compose-import-preview.html", data); err != nil {
		h.logger.Error("render Compose import preview", "error", err)
	}
}

func (h *Handler) writeComposeImportPreviewError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	data := composeImportPreviewPageData{Error: message}
	if err := h.templates.ExecuteTemplate(w, "compose-import-preview.html", data); err != nil {
		h.logger.Error("render Compose import preview error", "error", err)
	}
}

const maxEnvironmentImportBody = 2*application.MaxEnvironmentFileSize + 256*1024

func (h *Handler) importApplicationEnvironmentFiles(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if h.applicationEnvironmentImporter == nil {
		h.logger.Error("import application environment files without an importer", "application_id", id)
		http.Error(w, "The environment file importer is not configured.", http.StatusInternalServerError)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxEnvironmentImportBody)
	parseErr := r.ParseMultipartForm(application.MaxEnvironmentFileSize)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if parseErr != nil {
		h.renderApplicationEnvironmentImportError(w, r, id, "Choose an environment file no larger than 1 MB.", environmentImportKind(r.Form.Get("environment_import_kind")), "", http.StatusBadRequest)
		return
	}

	if !h.validRequestCSRF(r) {
		http.Error(w, "This application page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}
	importKind := environmentImportKind(r.Form.Get("environment_import_kind"))

	variables, variablesProvided, readErr := resolveEnvironmentImportContents(r, "variables_content", "variables_file")
	if readErr != nil {
		h.renderApplicationEnvironmentImportError(w, r, id, environmentImportMessage(readErr), importKind, variablesReopenContent(r, importKind), http.StatusBadRequest)
		return
	}
	secrets, secretsProvided, readErr := resolveEnvironmentImportContents(r, "secrets_content", "secrets_file")
	if readErr != nil {
		h.renderApplicationEnvironmentImportError(w, r, id, environmentImportMessage(readErr), importKind, variablesContentForReopen(importKind, variables), http.StatusBadRequest)
		return
	}
	if !variablesProvided && !secretsProvided {
		h.renderApplicationEnvironmentImportError(w, r, id, environmentImportMessage(application.ErrEnvironmentImportFileRequired), importKind, "", http.StatusBadRequest)
		return
	}

	input := application.EnvironmentFileImportInput{
		Variables:         variables,
		VariablesProvided: variablesProvided,
		Secrets:           secrets,
		SecretsProvided:   secretsProvided,
	}
	if err := h.applicationEnvironmentImporter.ImportEnvironmentFiles(r.Context(), id, input); err != nil {
		status := http.StatusInternalServerError
		if environmentImportUserError(err) {
			status = http.StatusBadRequest
		} else {
			h.logger.Error("import application environment files", "application_id", id, "error", err)
		}
		h.renderApplicationEnvironmentImportError(w, r, id, environmentImportMessage(err), importKind, variablesContentForReopen(importKind, variables), status)
		return
	}

	tab := "variables"
	if !variablesProvided {
		tab = "secrets"
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab="+tab, http.StatusSeeOther)
}

func readUploadedEnvironmentFile(r *http.Request, fieldName string) ([]byte, bool, error) {
	file, _, err := r.FormFile(fieldName)
	if errors.Is(err, http.ErrMissingFile) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer file.Close()

	contents, err := io.ReadAll(io.LimitReader(file, application.MaxEnvironmentFileSize+1))
	if err != nil {
		return nil, true, err
	}
	if len(contents) > application.MaxEnvironmentFileSize {
		return nil, true, application.ErrEnvironmentImportFileTooLarge
	}
	return contents, true, nil
}

// environmentImportFormField returns the submitted textarea value and whether
// the field was present in the request body. Presence matters because an empty
// textbox merges nothing into the managed file, while a missing
// field means an older client that only uploads files.
func environmentImportFormField(r *http.Request, fieldName string) (string, bool) {
	if r.MultipartForm != nil {
		if values, ok := r.MultipartForm.Value[fieldName]; ok {
			if len(values) == 0 {
				return "", true
			}
			return values[0], true
		}
	}
	if r.PostForm != nil {
		if values, ok := r.PostForm[fieldName]; ok {
			if len(values) == 0 {
				return "", true
			}
			return values[0], true
		}
	}
	if r.Form != nil {
		if values, ok := r.Form[fieldName]; ok {
			if len(values) == 0 {
				return "", true
			}
			return values[0], true
		}
	}
	return "", false
}

// resolveEnvironmentImportContents prefers the editable textbox content and
// falls back to an uploaded file. The file input exists so users can load a
// dotenv file into the textbox for review; JavaScript clears the file input
// after loading, so a non-empty textbox always wins. Without JavaScript an
// empty textbox with a chosen file still imports the file, while an empty
// textbox without a file merges nothing into the managed file.
func resolveEnvironmentImportContents(r *http.Request, contentField, fileField string) ([]byte, bool, error) {
	content, contentPresent := environmentImportFormField(r, contentField)
	fileContents, fileProvided, fileErr := readUploadedEnvironmentFile(r, fileField)
	if fileErr != nil {
		return nil, true, fileErr
	}
	if contentPresent {
		if len(content) > application.MaxEnvironmentFileSize {
			return nil, true, application.ErrEnvironmentImportFileTooLarge
		}
		if content != "" {
			return []byte(content), true, nil
		}
		if fileProvided {
			return fileContents, true, nil
		}
		return []byte{}, true, nil
	}
	if fileProvided {
		return fileContents, true, nil
	}
	return nil, false, nil
}

// variablesContentForReopen preserves non-secret variables content when the
// variables dialog is reopened after a validation failure. Secrets are never
// echoed back to the browser.
func variablesContentForReopen(importKind string, variables []byte) string {
	if importKind != "variables" {
		return ""
	}
	return string(variables)
}

// variablesReopenContent reads the raw variables textbox for reopening the
// dialog after the content itself failed to resolve (for example, it was too
// large). Oversized content is not echoed back.
func variablesReopenContent(r *http.Request, importKind string) string {
	if importKind != "variables" {
		return ""
	}
	content, present := environmentImportFormField(r, "variables_content")
	if !present || len(content) > application.MaxEnvironmentFileSize {
		return ""
	}
	return content
}

func (h *Handler) loadApplicationDetailsPageData(ctx context.Context, id int64) (applicationDetailsPageData, error) {
	item, err := h.applicationDetails.Get(ctx, id)
	if err != nil {
		return applicationDetailsPageData{}, err
	}
	services, err := h.applicationDetails.ListServices(ctx, id)
	if err != nil {
		return applicationDetailsPageData{}, fmt.Errorf("list application services: %w", err)
	}

	var domains []application.Domain
	if h.applicationDomains != nil {
		domains, err = h.applicationDomains.ListDomains(ctx, id)
		if err != nil {
			return applicationDetailsPageData{}, fmt.Errorf("list application domains: %w", err)
		}
	}

	environmentFiles := application.EnvironmentFiles{}
	if h.applicationEnvironment != nil {
		environmentFiles, err = h.applicationEnvironment.GetEnvironmentFiles(ctx, id)
		if err != nil {
			h.logger.Error("read application environment files", "application_id", id, "error", err)
			environmentFiles = application.EnvironmentFiles{}
		}
	}
	return applicationDetailsPageData{
		Application:             item,
		Services:                services,
		ServicePresets:          application.AllServicePresets(),
		ServicePresetCategories: application.ServicePresetCategories(),
		Versions:                h.applicationVersions(ctx, id),
		Domains:                 domains,
		Variables: environmentFilePageData{
			ID:              "variables",
			ApplicationID:   item.ID,
			Title:           "Variables",
			Description:     "Non-secret values from vars.env.",
			ApplicationName: item.Name,
			Entries:         environmentEntriesForPage(environmentFiles.Variables, false),
			Available:       environmentFiles.VariablesAvailable,
			Editable:        true,
		},
		Secrets: environmentFilePageData{
			ID:              "secrets",
			ApplicationID:   item.ID,
			Title:           "Secrets",
			Description:     "Sensitive values from secrets.env are masked.",
			ApplicationName: item.Name,
			Entries:         environmentEntriesForPage(environmentFiles.Secrets, true),
			Available:       environmentFiles.SecretsAvailable,
			Editable:        true,
			MaskValues:      true,
		},
	}, nil
}

func (h *Handler) updateApplicationVariable(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The variable save request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This variables page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	edit := &variableEditPageData{
		Open:         true,
		Add:          r.Form.Get("operation") == "add",
		OriginalName: r.Form.Get("original_name"),
		Name:         r.Form.Get("name"),
		Value:        r.Form.Get("value"),
	}
	if h.applicationEditor == nil {
		h.logger.Error("update application variable without an editor", "application_id", id)
		edit.Error = "The variable could not be saved right now."
		h.renderApplicationVariableEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	var updateErr error
	if edit.Add {
		updateErr = h.applicationEditor.AddEnvironmentVariable(r.Context(), id, edit.Name, edit.Value)
	} else {
		updateErr = h.applicationEditor.UpdateEnvironmentVariable(r.Context(), id, edit.OriginalName, edit.Name, edit.Value)
	}
	if updateErr != nil {
		if environmentVariableUpdateUserError(updateErr) {
			edit.Error = environmentVariableUpdateMessage(updateErr)
			h.renderApplicationVariableEditError(w, r, id, edit, http.StatusBadRequest)
			return
		}
		h.logger.Error("save application variable", "application_id", id, "error", updateErr)
		edit.Error = "The variable could not be saved right now."
		h.renderApplicationVariableEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=variables", http.StatusSeeOther)
}

func (h *Handler) deleteApplicationVariable(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The variable delete request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This variables page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	name := r.Form.Get("name")
	if h.applicationEditor == nil {
		h.logger.Error("delete application variable without an editor", "application_id", id)
		h.renderApplicationVariableDeleteError(w, r, id, &variableDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The variable could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	if err := h.applicationEditor.DeleteEnvironmentVariable(r.Context(), id, name); err != nil {
		if environmentVariableUpdateUserError(err) {
			h.renderApplicationVariableDeleteError(w, r, id, &variableDeletePageData{
				Open:  true,
				Name:  name,
				Error: environmentVariableDeleteMessage(err),
			}, http.StatusBadRequest)
			return
		}
		h.logger.Error("delete application variable", "application_id", id, "error", err)
		h.renderApplicationVariableDeleteError(w, r, id, &variableDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The variable could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=variables", http.StatusSeeOther)
}

func (h *Handler) moveApplicationVariableToSecrets(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The move variable request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This variables page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	name := r.Form.Get("name")
	if h.applicationEditor == nil {
		h.logger.Error("move application variable without an editor", "application_id", id)
		h.renderApplicationVariableMoveError(w, r, id, "The variable could not be moved right now.", http.StatusInternalServerError)
		return
	}
	if err := h.applicationEditor.MoveEnvironmentVariableToSecrets(r.Context(), id, name); err != nil {
		if environmentVariableMoveUserError(err) {
			h.renderApplicationVariableMoveError(w, r, id, environmentVariableMoveMessage(err), http.StatusBadRequest)
			return
		}
		h.logger.Error("move application variable to secrets", "application_id", id, "error", err)
		h.renderApplicationVariableMoveError(w, r, id, "The variable could not be moved right now.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=variables", http.StatusSeeOther)
}

func (h *Handler) updateApplicationSecret(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The secret save request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This secrets page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	edit := &secretEditPageData{
		Open:         true,
		Add:          r.Form.Get("operation") == "add",
		OriginalName: r.Form.Get("original_name"),
		Name:         r.Form.Get("name"),
	}
	submittedValue := r.Form.Get("value")
	edit.ReplaceValue = edit.Add || submittedValue != ""
	if h.applicationEditor == nil {
		h.logger.Error("update application secret without an editor", "application_id", id)
		edit.Error = "The secret could not be saved right now."
		h.renderApplicationSecretEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	var updateErr error
	if edit.Add {
		updateErr = h.applicationEditor.AddEnvironmentSecret(r.Context(), id, edit.Name, submittedValue)
	} else {
		if editor, ok := h.applicationEditor.(applicationEnvironmentSecretValueEditor); ok {
			updateErr = editor.UpdateEnvironmentSecretValue(r.Context(), id, edit.OriginalName, edit.Name, submittedValue, edit.ReplaceValue)
		} else if edit.ReplaceValue {
			updateErr = h.applicationEditor.UpdateEnvironmentSecret(r.Context(), id, edit.OriginalName, edit.Name, submittedValue)
		} else {
			updateErr = errors.New("secret editor does not support unchanged values")
		}
	}
	if updateErr != nil {
		if environmentVariableUpdateUserError(updateErr) {
			edit.Error = environmentSecretUpdateMessage(updateErr)
			h.renderApplicationSecretEditError(w, r, id, edit, http.StatusBadRequest)
			return
		}
		h.logger.Error("save application secret", "application_id", id, "error", updateErr)
		edit.Error = "The secret could not be saved right now."
		h.renderApplicationSecretEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=secrets", http.StatusSeeOther)
}

// revealApplicationSecret returns a single secret value as JSON so the edit
// dialog can reveal or copy it only after an explicit user action. Secrets
// are never baked into the details page; this endpoint requires the same
// authenticated session as the page and never logs or echoes values beyond
// the JSON body.
func (h *Handler) revealApplicationSecret(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if h.applicationEnvironment == nil {
		h.logger.Error("reveal application secret without an environment service", "application_id", id)
		http.Error(w, "The secret could not be read right now.", http.StatusInternalServerError)
		return
	}

	value, err := h.applicationEnvironment.GetEnvironmentSecretValue(r.Context(), id, r.URL.Query().Get("name"))
	if err != nil {
		switch {
		case errors.Is(err, application.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, application.ErrEnvironmentVariableNameRequired),
			errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
			http.Error(w, "The secret name is invalid.", http.StatusBadRequest)
		case errors.Is(err, application.ErrEnvironmentVariableNotFound):
			http.Error(w, "The secret could not be found. Refresh the page and try again.", http.StatusNotFound)
		case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
			http.Error(w, "The secret appears more than once in secrets.env.", http.StatusBadRequest)
		case errors.Is(err, application.ErrEnvironmentFileNotFound):
			http.Error(w, "The secrets.env file is unavailable.", http.StatusNotFound)
		default:
			h.logger.Error("reveal application secret", "application_id", id, "error", err)
			http.Error(w, "The secret could not be read right now.", http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{"value": value}); err != nil {
		h.logger.Error("encode application secret", "application_id", id, "error", err)
	}
}

func (h *Handler) deleteApplicationSecret(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The secret delete request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This secrets page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	name := r.Form.Get("name")
	if h.applicationEditor == nil {
		h.logger.Error("delete application secret without an editor", "application_id", id)
		h.renderApplicationSecretDeleteError(w, r, id, &secretDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The secret could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	if err := h.applicationEditor.DeleteEnvironmentSecret(r.Context(), id, name); err != nil {
		if environmentVariableUpdateUserError(err) {
			h.renderApplicationSecretDeleteError(w, r, id, &secretDeletePageData{
				Open:  true,
				Name:  name,
				Error: environmentSecretDeleteMessage(err),
			}, http.StatusBadRequest)
			return
		}
		h.logger.Error("delete application secret", "application_id", id, "error", err)
		h.renderApplicationSecretDeleteError(w, r, id, &secretDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The secret could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=secrets", http.StatusSeeOther)
}

func (h *Handler) moveApplicationSecretToVariables(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The move secret request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This secrets page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	name := r.Form.Get("name")
	if h.applicationEditor == nil {
		h.logger.Error("move application secret without an editor", "application_id", id)
		h.renderApplicationSecretMoveError(w, r, id, "The secret could not be moved right now.", http.StatusInternalServerError)
		return
	}
	if err := h.applicationEditor.MoveEnvironmentSecretToVariables(r.Context(), id, name); err != nil {
		if environmentVariableMoveUserError(err) {
			h.renderApplicationSecretMoveError(w, r, id, environmentSecretMoveMessage(err), http.StatusBadRequest)
			return
		}
		h.logger.Error("move application secret to variables", "application_id", id, "error", err)
		h.renderApplicationSecretMoveError(w, r, id, "The secret could not be moved right now.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=secrets", http.StatusSeeOther)
}

func (h *Handler) createApplicationDomain(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The domain save request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This domains page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	edit := &domainEditPageData{
		Open: true,
		Name: r.Form.Get("name"),
	}
	if h.applicationDomains == nil {
		h.logger.Error("create application domain without a domain service", "application_id", id)
		edit.Error = "The domain could not be saved right now."
		h.renderApplicationDomainEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	if _, err := h.applicationDomains.CreateDomain(r.Context(), id, edit.Name); err != nil {
		if domainCreateUserError(err) {
			edit.Error = domainCreateMessage(err)
			h.renderApplicationDomainEditError(w, r, id, edit, http.StatusBadRequest)
			return
		}
		h.logger.Error("create application domain", "application_id", id, "error", err)
		edit.Error = "The domain could not be saved right now."
		h.renderApplicationDomainEditError(w, r, id, edit, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=domains", http.StatusSeeOther)
}

func (h *Handler) deleteApplicationDomain(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The domain delete request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This domains page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	name := r.Form.Get("name")
	if h.applicationDomains == nil {
		h.logger.Error("delete application domain without a domain service", "application_id", id)
		h.renderApplicationDomainDeleteError(w, r, id, &domainDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The domain could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	if err := h.applicationDomains.DeleteDomain(r.Context(), id, name); err != nil {
		if domainDeleteUserError(err) {
			h.renderApplicationDomainDeleteError(w, r, id, &domainDeletePageData{
				Open:  true,
				Name:  name,
				Error: domainDeleteMessage(err),
			}, http.StatusBadRequest)
			return
		}
		h.logger.Error("delete application domain", "application_id", id, "error", err)
		h.renderApplicationDomainDeleteError(w, r, id, &domainDeletePageData{
			Open:  true,
			Name:  name,
			Error: "The domain could not be deleted right now.",
		}, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/applications/"+strconv.FormatInt(id, 10)+"?tab=domains", http.StatusSeeOther)
}

func (h *Handler) renderApplicationDomainEditError(w http.ResponseWriter, r *http.Request, id int64, edit *domainEditPageData, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after domain create failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.DomainEdit = edit
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationImportError(w http.ResponseWriter, r *http.Request, id int64, message string, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after Compose import failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.ImportError = message
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationEnvironmentImportError(w http.ResponseWriter, r *http.Request, id int64, message, importKind, variablesContent string, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after environment file import failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.EnvironmentImportError = message
	data.EnvironmentImportKind = importKind
	data.EnvironmentImportVariablesContent = variablesContent
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationDomainDeleteError(w http.ResponseWriter, r *http.Request, id int64, deleteData *domainDeletePageData, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after domain delete failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.DomainDelete = deleteData
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func domainCreateUserError(err error) bool {
	return errors.Is(err, application.ErrDomainNameRequired) ||
		errors.Is(err, application.ErrDomainNameTooLong) ||
		errors.Is(err, application.ErrDomainNameInvalid) ||
		errors.Is(err, application.ErrDomainAlreadyExists)
}

func domainCreateMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrDomainNameRequired):
		return "Enter a domain name."
	case errors.Is(err, application.ErrDomainNameTooLong):
		return "The domain name is too long."
	case errors.Is(err, application.ErrDomainNameInvalid):
		return "Enter a valid domain name."
	case errors.Is(err, application.ErrDomainAlreadyExists):
		return "This domain is already associated with the application."
	default:
		return "The domain could not be saved."
	}
}

func domainDeleteUserError(err error) bool {
	return errors.Is(err, application.ErrDomainNameRequired) ||
		errors.Is(err, application.ErrDomainNameTooLong) ||
		errors.Is(err, application.ErrDomainNameInvalid) ||
		errors.Is(err, application.ErrDomainNotFound)
}

func domainDeleteMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrDomainNameRequired):
		return "The domain name is required."
	case errors.Is(err, application.ErrDomainNameTooLong), errors.Is(err, application.ErrDomainNameInvalid):
		return "The domain name is invalid."
	case errors.Is(err, application.ErrDomainNotFound):
		return "The domain could not be found. Refresh the page and try again."
	default:
		return "The domain could not be deleted."
	}
}

func (h *Handler) renderApplicationVariableEditError(w http.ResponseWriter, r *http.Request, id int64, edit *variableEditPageData, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after variable update failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.VariableEdit = edit
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationSecretEditError(w http.ResponseWriter, r *http.Request, id int64, edit *secretEditPageData, status int) {
	// A submitted secret must not be reflected into the response. The name and
	// validation state are retained, while the replacement value is re-entered.
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after secret update failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.SecretEdit = edit
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationVariableDeleteError(w http.ResponseWriter, r *http.Request, id int64, deleteData *variableDeletePageData, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after variable delete failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.VariableDelete = deleteData
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationVariableMoveError(w http.ResponseWriter, r *http.Request, id int64, message string, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after variable move failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.Variables.Error = message
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationSecretMoveError(w http.ResponseWriter, r *http.Request, id int64, message string, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after secret move failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.Secrets.Error = message
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func (h *Handler) renderApplicationSecretDeleteError(w http.ResponseWriter, r *http.Request, id int64, deleteData *secretDeletePageData, status int) {
	data, err := h.loadApplicationDetailsPageData(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("load application details after secret delete failure", "application_id", id, "error", err)
		http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
		return
	}
	data.SecretDelete = deleteData
	h.writeApplicationDetailsPage(w, r, status, data, nil, nil)
}

func environmentVariableUpdateUserError(err error) bool {
	return errors.Is(err, application.ErrEnvironmentVariableNameRequired) ||
		errors.Is(err, application.ErrEnvironmentVariableNameInvalid) ||
		errors.Is(err, application.ErrEnvironmentVariableValueInvalid) ||
		errors.Is(err, application.ErrEnvironmentVariableNotFound) ||
		errors.Is(err, application.ErrEnvironmentVariableAlreadyExists) ||
		errors.Is(err, application.ErrEnvironmentVariableDuplicate) ||
		errors.Is(err, application.ErrEnvironmentFileNotFound)
}

func environmentVariableUpdateMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "Enter a variable name."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "Variable names may contain only letters, numbers, and underscores, and must start with a letter or underscore."
	case errors.Is(err, application.ErrEnvironmentVariableValueInvalid):
		return "Variable values cannot contain control characters."
	case errors.Is(err, application.ErrEnvironmentVariableAlreadyExists):
		return "A variable with that name already exists."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The variable appears more than once in vars.env."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The vars.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The variable could not be found. Refresh the page and try again."
	default:
		return "The variable could not be saved."
	}
}

func environmentVariableDeleteMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "The variable name is required."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "The variable name is invalid."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The variable could not be found. Refresh the page and try again."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The vars.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The variable appears more than once in vars.env."
	default:
		return "The variable could not be deleted."
	}
}

func environmentVariableMoveUserError(err error) bool {
	return errors.Is(err, application.ErrEnvironmentVariableNameRequired) ||
		errors.Is(err, application.ErrEnvironmentVariableNameInvalid) ||
		errors.Is(err, application.ErrEnvironmentVariableValueInvalid) ||
		errors.Is(err, application.ErrEnvironmentVariableNotFound) ||
		errors.Is(err, application.ErrEnvironmentVariableAlreadyExists) ||
		errors.Is(err, application.ErrEnvironmentVariableDuplicate) ||
		errors.Is(err, application.ErrEnvironmentFileNotFound)
}

func environmentVariableMoveMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "The variable name is required."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "The variable name is invalid."
	case errors.Is(err, application.ErrEnvironmentVariableValueInvalid):
		return "The variable value contains unsupported control characters."
	case errors.Is(err, application.ErrEnvironmentVariableAlreadyExists):
		return "A secret with that name already exists."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The variable appears more than once in vars.env."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The vars.env or secrets.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The variable could not be found. Refresh the page and try again."
	default:
		return "The variable could not be moved."
	}
}

func environmentSecretMoveMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "The secret name is required."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "The secret name is invalid."
	case errors.Is(err, application.ErrEnvironmentVariableValueInvalid):
		return "The secret value contains unsupported control characters."
	case errors.Is(err, application.ErrEnvironmentVariableAlreadyExists):
		return "A variable with that name already exists."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The secret appears more than once in secrets.env."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The vars.env or secrets.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The secret could not be found. Refresh the page and try again."
	default:
		return "The secret could not be moved."
	}
}

func environmentSecretUpdateMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "Enter a secret name."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "Secret names may contain only letters, numbers, and underscores, and must start with a letter or underscore."
	case errors.Is(err, application.ErrEnvironmentVariableValueInvalid):
		return "Secret values cannot contain control characters."
	case errors.Is(err, application.ErrEnvironmentVariableAlreadyExists):
		return "A secret with that name already exists."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The secret appears more than once in secrets.env."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The secrets.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The secret could not be found. Refresh the page and try again."
	default:
		return "The secret could not be saved."
	}
}

func environmentSecretDeleteMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentVariableNameRequired):
		return "The secret name is required."
	case errors.Is(err, application.ErrEnvironmentVariableNameInvalid):
		return "The secret name is invalid."
	case errors.Is(err, application.ErrEnvironmentVariableNotFound):
		return "The secret could not be found. Refresh the page and try again."
	case errors.Is(err, application.ErrEnvironmentFileNotFound):
		return "The secrets.env file is unavailable."
	case errors.Is(err, application.ErrEnvironmentVariableDuplicate):
		return "The secret appears more than once in secrets.env."
	default:
		return "The secret could not be deleted."
	}
}

func (h *Handler) serviceDetailsPage(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return
	}

	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get application for service details", "id", id, "error", err)
		http.Error(w, "The application could not be read.", http.StatusInternalServerError)
		return
	}

	details, err := h.getServiceDetails(r.Context(), id, serviceName)
	if errors.Is(err, application.ErrNotFound) || errors.Is(err, application.ErrServiceNotFound) || errors.Is(err, application.ErrServiceNameRequired) || errors.Is(err, application.ErrServiceNameTooLong) || errors.Is(err, application.ErrServiceNameInvalid) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get service details", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The service details could not be read.", http.StatusInternalServerError)
		return
	}
	backupProgress, backupProgressOK := h.backupProgress(id, serviceName, r.URL.Query().Get("backup_job"))
	if !backupProgressOK {
		http.Redirect(w, r, serviceDetailsPath(id, serviceName)+"?tab=backups", http.StatusSeeOther)
		return
	}
	if h.backupManager != nil && application.IsDatabaseServiceType(details.Service.Type) {
		backupDetails, backupErr := h.backupManager.GetBackupDetails(r.Context(), id, serviceName)
		if backupErr != nil {
			h.logger.Error("get service backup details", "application_id", id, "service", serviceName, "error", backupErr)
		} else {
			details.Backup = &backupDetails
		}
	}

	h.writeServiceDetailsPage(w, r, http.StatusOK, serviceDetailsPageData{
		Application:    item,
		Details:        details,
		Versions:       h.serviceVersions(r.Context(), id, serviceName),
		BackupProgress: backupProgress,
	})
}

func (h *Handler) downloadServiceLogs(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	logsService, hasLegacyLogs := h.serviceDetails.(serviceFullLogsService)
	streamer, hasStream := h.serviceDetails.(serviceLogStreamService)
	if !hasLegacyLogs && !hasStream {
		http.Error(w, "Service log downloads are not configured.", http.StatusInternalServerError)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return
	}
	release, err := h.acquireLogDownload(r.Context())
	if err != nil {
		http.Error(w, "Too many log downloads are active. Try again shortly.", http.StatusTooManyRequests)
		return
	}
	defer release()

	if hasStream {
		stream, err := streamer.OpenServiceLogs(r.Context(), id, serviceName)
		if err != nil {
			if errors.Is(err, application.ErrNotFound) || errors.Is(err, application.ErrServiceNotFound) {
				http.NotFound(w, r)
				return
			}
			h.logger.Error("open full service log stream", "application_id", id, "service", serviceName, "error", err)
			http.Error(w, "The service logs could not be read.", http.StatusInternalServerError)
			return
		}
		h.writeLogDownload(w, stream, "service-logs.txt", "service")
		return
	}

	logs, err := logsService.GetServiceFullLogs(r.Context(), id, serviceName)
	if err != nil {
		if errors.Is(err, application.ErrNotFound) || errors.Is(err, application.ErrServiceNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get full service logs", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The service logs could not be read.", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="service-logs.txt"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(logs)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.WriteString(w, logs); err != nil {
		h.logger.Error("download full service logs", "application_id", id, "service", serviceName, "error", err)
	}
}

func (h *Handler) getServiceDetails(ctx context.Context, applicationID int64, serviceName string) (application.ServiceDetails, error) {
	if h.serviceDetails != nil {
		return h.serviceDetails.GetServiceDetails(ctx, applicationID, serviceName)
	}

	services, err := h.applicationDetails.ListServices(ctx, applicationID)
	if err != nil {
		return application.ServiceDetails{}, err
	}
	for _, service := range services {
		if service.Name == serviceName {
			return application.ServiceDetails{Service: service}, nil
		}
	}
	return application.ServiceDetails{}, application.ErrServiceNotFound
}

func (h *Handler) updateBackupSchedule(w http.ResponseWriter, r *http.Request) {
	if h.backupManager == nil {
		http.Error(w, "Scheduled backups are not configured.", http.StatusInternalServerError)
		return
	}
	id, serviceName, ok := h.prepareBackupRequest(w, r)
	if !ok {
		return
	}
	input := application.BackupScheduleInput{
		Enabled:       formValueOn(r.Form, "enabled"),
		ScheduleType:  r.Form.Get("schedule_type"),
		Hour:          backupFormInt(r.Form.Get("hour")),
		Minute:        backupFormInt(r.Form.Get("minute")),
		Weekday:       r.Form.Get("weekday"),
		RetentionDays: backupFormInt(r.Form.Get("retention_days")),
	}
	if err := h.backupManager.UpdateBackupSchedule(r.Context(), id, serviceName, input); err != nil {
		h.writeBackupError(w, r, "update scheduled backups", err)
		return
	}
	http.Redirect(w, r, serviceDetailsPath(id, serviceName)+"?tab=backups", http.StatusSeeOther)
}

func (h *Handler) runBackupNow(w http.ResponseWriter, r *http.Request) {
	if h.backupManager == nil {
		http.Error(w, "Backups are not configured.", http.StatusInternalServerError)
		return
	}
	id, serviceName, ok := h.prepareBackupRequest(w, r)
	if !ok {
		return
	}
	job, created, err := h.backupJobs.createUnique(id, serviceName, backupJobOperationRun)
	if err != nil {
		h.logger.Error("create backup job", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The backup job could not be created.", http.StatusInternalServerError)
		return
	}
	if created {
		if err := h.startTrackedJob("backup:"+strconv.FormatInt(id, 10)+":"+serviceName, func(ctx context.Context) {
			h.runBackupJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit backup job", "application_id", id, "service", serviceName, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
		if finished, operationErr := job.wait(25 * time.Millisecond); finished {
			if operationErr != nil {
				h.writeBackupError(w, r, "run backup", operationErr)
				return
			}
			http.Redirect(w, r, serviceDetailsPath(id, serviceName)+"?tab=backups", http.StatusSeeOther)
			return
		}
	}
	location := serviceDetailsPath(id, serviceName) + "?tab=backups&backup_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) restoreBackup(w http.ResponseWriter, r *http.Request) {
	if h.backupManager == nil {
		http.Error(w, "Backups are not configured.", http.StatusInternalServerError)
		return
	}
	id, serviceName, ok := h.prepareBackupRequest(w, r)
	if !ok {
		return
	}
	fileName, err := application.ValidateBackupFileName(r.Form.Get("backup_file"))
	if err != nil {
		h.writeBackupError(w, r, "restore backup", err)
		return
	}
	job, created, err := h.backupJobs.createUnique(id, serviceName, backupJobOperationRestore)
	if err != nil {
		h.logger.Error("create restore job", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The restore job could not be created.", http.StatusInternalServerError)
		return
	}
	if created {
		job.setRestoreFile(fileName)
		if err := h.startTrackedJob("backup:"+strconv.FormatInt(id, 10)+":"+serviceName, func(ctx context.Context) {
			h.runBackupJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit restore job", "application_id", id, "service", serviceName, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
		if finished, operationErr := job.wait(25 * time.Millisecond); finished {
			if operationErr != nil {
				h.writeBackupError(w, r, "restore backup", operationErr)
				return
			}
			http.Redirect(w, r, serviceDetailsPath(id, serviceName), http.StatusSeeOther)
			return
		}
	}
	location := serviceDetailsPath(id, serviceName) + "?tab=backups&backup_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) backupStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The backup job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.backupProgress(id, serviceName, jobID)
	if !ok {
		http.Error(w, "The backup job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "backup-progress.html", pageData{BackupProgress: progress}, http.StatusOK)
}

func (h *Handler) deleteBackup(w http.ResponseWriter, r *http.Request) {
	if h.backupManager == nil {
		http.Error(w, "Backups are not configured.", http.StatusInternalServerError)
		return
	}
	id, serviceName, ok := h.prepareBackupRequest(w, r)
	if !ok {
		return
	}
	if err := h.backupManager.DeleteBackup(r.Context(), id, serviceName, r.Form.Get("backup_file")); err != nil {
		h.writeBackupError(w, r, "delete backup", err)
		return
	}
	http.Redirect(w, r, serviceDetailsPath(id, serviceName), http.StatusSeeOther)
}

func (h *Handler) downloadBackup(w http.ResponseWriter, r *http.Request) {
	if h.backupManager == nil {
		http.Error(w, "Backups are not configured.", http.StatusInternalServerError)
		return
	}
	id, serviceName, ok := h.prepareBackupDownloadRequest(w, r)
	if !ok {
		return
	}
	reader, backup, err := h.backupManager.OpenBackup(r.Context(), id, serviceName, r.URL.Query().Get("backup_file"))
	if err != nil {
		h.writeBackupError(w, r, "download backup", err)
		return
	}
	defer reader.Close()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/sql")
	w.Header().Set("Content-Disposition", `attachment; filename="`+backup.FileName+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(backup.SizeBytes, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(backupDownloadWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.logger.Error("set backup download deadline", "application_id", id, "service", serviceName, "error", err)
	}
	if _, err := io.Copy(w, reader); err != nil {
		h.logger.Error("download backup", "application_id", id, "service", serviceName, "backup_file", backup.FileName, "error", err)
	}
}

func (h *Handler) prepareBackupRequest(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return 0, "", false
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return 0, "", false
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return 0, "", false
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.Error(w, "The service name is invalid.", http.StatusBadRequest)
		return 0, "", false
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The backup request was invalid.", http.StatusBadRequest)
		return 0, "", false
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This backup page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return 0, "", false
	}
	return id, serviceName, true
}

func (h *Handler) prepareBackupDownloadRequest(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return 0, "", false
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return 0, "", false
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return 0, "", false
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.Error(w, "The service name is invalid.", http.StatusBadRequest)
		return 0, "", false
	}
	return id, serviceName, true
}

func (h *Handler) writeBackupError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	switch {
	case errors.Is(err, application.ErrServiceNotFound), errors.Is(err, application.ErrNotFound), errors.Is(err, application.ErrBackupNotFound), errors.Is(err, application.ErrBackupUnsupported):
		http.NotFound(w, r)
	case errors.Is(err, application.ErrBackupServiceNotRunning):
		http.Error(w, "The database service must be running before a manual backup can be created.", http.StatusConflict)
	case errors.Is(err, application.ErrBackupOperationInProgress), errors.Is(err, application.ErrApplicationDeletionInProgress):
		http.Error(w, "Another operation is already using this database service. Try again shortly.", http.StatusConflict)
	case errors.Is(err, application.ErrBackupScheduleTypeInvalid), errors.Is(err, application.ErrBackupHourInvalid), errors.Is(err, application.ErrBackupMinuteInvalid), errors.Is(err, application.ErrBackupWeekdayInvalid), errors.Is(err, application.ErrBackupRetentionInvalid), errors.Is(err, application.ErrBackupFileNameInvalid):
		http.Error(w, backupValidationMessage(err), http.StatusBadRequest)
	case errors.Is(err, application.ErrBackupSchedulerUnavailable):
		h.logger.Error(operation, "application_id", r.PathValue("id"), "service", r.PathValue("service"), "error", err)
		http.Error(w, "Scheduled backups are unavailable right now. Check the systemd controller configuration and host mounts, then try again.", http.StatusServiceUnavailable)
	default:
		h.logger.Error(operation, "application_id", r.PathValue("id"), "service", r.PathValue("service"), "error", err)
		http.Error(w, "The "+operation+" could not be completed.", http.StatusInternalServerError)
	}
}

func backupFormInt(value string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return -1
	}
	return parsed
}

func formValueOn(values url.Values, key string) bool {
	for _, value := range values[key] {
		if value == "on" || value == "true" || value == "1" {
			return true
		}
	}
	return false
}

func (h *Handler) startService(w http.ResponseWriter, r *http.Request) {
	h.serviceAction(w, r, "start")
}

func (h *Handler) stopService(w http.ResponseWriter, r *http.Request) {
	h.serviceAction(w, r, "stop")
}

func (h *Handler) restartService(w http.ResponseWriter, r *http.Request) {
	h.serviceAction(w, r, "restart")
}

func (h *Handler) runServiceOnce(w http.ResponseWriter, r *http.Request) {
	h.serviceAction(w, r, "run")
}

// runServiceWithParameters starts a one-off run with ordered positional
// arguments and allowlisted environment overrides. The values live only on the
// in-memory job; they never modify the service's Compose definition.
func (h *Handler) runServiceWithParameters(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.Error(w, "The service name is invalid.", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, application.MaxOneOffRunRequestBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "The run parameters request was invalid or too large.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This run parameters page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}
	confirmed := formValueOn(r.Form, "confirm_run") || formValueOn(r.Form, "confirmation") || formValueOn(r.Form, "confirm")
	if !confirmed {
		http.Error(w, "Confirm that you want to run the service with these parameters.", http.StatusBadRequest)
		return
	}
	parameters, err := oneOffRunParametersFromForm(r.PostForm)
	if err != nil {
		http.Error(w, "The run parameters are invalid. "+err.Error(), http.StatusBadRequest)
		return
	}
	parameters, err = application.ValidateOneOffRunParameters(parameters)
	if err != nil {
		http.Error(w, "The run parameters are invalid. "+err.Error(), http.StatusBadRequest)
		return
	}

	job, created, err := h.serviceActionJobs.createUnique(id, serviceName, "run")
	if err != nil {
		if errors.Is(err, ErrServiceActionBusy) {
			http.Error(w, "Another operation is already running for this service. Try again shortly.", http.StatusConflict)
			return
		}
		h.logger.Error("create parameterized service action job", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The service operation could not be started.", http.StatusInternalServerError)
		return
	}
	if created {
		job.setParameters(parameters)
		if err := h.startTrackedJob("service-action:"+strconv.FormatInt(id, 10)+":"+serviceName, func(ctx context.Context) {
			h.runServiceActionJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit parameterized service action job", "application_id", id, "service", serviceName, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
	}
	base := "/applications/" + strconv.FormatInt(id, 10)
	if r.Form.Get("return_to") == "service-details" {
		base = serviceDetailsPath(id, serviceName)
	}
	location := base + "?service_action_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func oneOffRunParametersFromForm(values url.Values) (application.OneOffRunParameters, error) {
	args := make([]string, 0, len(values["arg"]))
	for _, argument := range values["arg"] {
		if argument == "" {
			continue
		}
		args = append(args, argument)
	}
	keys := values["env_key"]
	envValues := values["env_value"]
	if len(keys) != len(envValues) {
		return application.OneOffRunParameters{}, errors.New("Each environment value must have a matching key.")
	}
	env := make(map[string]string, len(keys))
	for index, key := range keys {
		value := envValues[index]
		if key == "" && value == "" {
			continue
		}
		if key == "" {
			return application.OneOffRunParameters{}, errors.New("Each environment value must have a key.")
		}
		if _, exists := env[key]; exists {
			return application.OneOffRunParameters{}, fmt.Errorf("Environment key %q is specified more than once.", key)
		}
		env[key] = value
	}
	return application.OneOffRunParameters{Args: args, Env: env}, nil
}

func serviceActionOutputPath(applicationID int64, serviceName, jobID string) string {
	return "/applications/" + strconv.FormatInt(applicationID, 10) +
		"/services/" + url.PathEscape(serviceName) +
		"/action/output?id=" + url.QueryEscape(jobID)
}

func serviceActionOutputDialogPath(applicationID int64, serviceName, jobID string) string {
	return "/applications/" + strconv.FormatInt(applicationID, 10) +
		"/services/" + url.PathEscape(serviceName) +
		"/action/output/dialog?id=" + url.QueryEscape(jobID)
}

// serviceActionOutput returns the already-redacted captured output as text.
// The browser uses the dialog endpoint for rendering; this endpoint is suitable
// for downloads and copy actions.
func (h *Handler) serviceActionOutput(w http.ResponseWriter, r *http.Request) {
	job, result, ok := h.serviceActionOutputResult(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Get("download") == "1" {
		filename := job.serviceName + "-run-output.txt"
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	}
	_, _ = w.Write([]byte(serviceActionOutputText(result)))
}

// serviceActionOutputDialog renders the output inside the shared application
// dialog component so stdout and stderr stay separately readable.
func (h *Handler) serviceActionOutputDialog(w http.ResponseWriter, r *http.Request) {
	job, result, ok := h.serviceActionOutputResult(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "service-action-output.html", pageData{ServiceActionOutput: &serviceActionOutputData{
		JobID:       job.id,
		ServiceName: job.serviceName,
		Result:      result,
		DownloadURL: serviceActionOutputPath(job.applicationID, job.serviceName, job.id) + "&download=1",
	}}, http.StatusOK)
}

func (h *Handler) serviceActionOutputResult(w http.ResponseWriter, r *http.Request) (*serviceActionJob, application.OneOffRunResult, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return nil, application.OneOffRunResult{}, false
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return nil, application.OneOffRunResult{}, false
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The service operation job ID is required.", http.StatusBadRequest)
		return nil, application.OneOffRunResult{}, false
	}
	job := h.serviceActionJobs.get(id, serviceName, jobID)
	if job == nil {
		http.Error(w, "The service operation job was not found.", http.StatusNotFound)
		return nil, application.OneOffRunResult{}, false
	}
	result, available := job.runResultSnapshot()
	if !available {
		http.Error(w, "The service operation has no captured output.", http.StatusNotFound)
		return nil, application.OneOffRunResult{}, false
	}
	return job, result, true
}

func serviceActionOutputText(result application.OneOffRunResult) string {
	var output strings.Builder
	if result.Stdout != "" {
		output.WriteString(result.Stdout)
	}
	if result.Stderr != "" {
		if output.Len() > 0 && !strings.HasSuffix(output.String(), "\n") {
			output.WriteByte('\n')
		}
		if result.Stdout != "" {
			output.WriteString("--- stderr ---\n")
		}
		output.WriteString(result.Stderr)
	}
	return output.String()
}

func (h *Handler) deleteApplication(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The application deletion request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This application deletion page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}

	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		recovery, ok := h.applicationDeletion.(interface {
			GetApplicationDeletion(context.Context, int64) (application.ApplicationDeletionIntent, error)
		})
		if !ok {
			http.NotFound(w, r)
			return
		}
		intent, intentErr := recovery.GetApplicationDeletion(r.Context(), id)
		if intentErr != nil {
			http.NotFound(w, r)
			return
		}
		item = application.Application{ID: intent.ApplicationID, Name: intent.Name, FolderName: intent.FolderName}
		err = nil
	}
	if err != nil {
		h.logger.Error("get application for deletion", "application_id", id, "error", err)
		http.Error(w, "The application could not be deleted right now.", http.StatusInternalServerError)
		return
	}
	if firstFormValue(r.Form, "confirmation", "application_name_confirmation", "confirm_application_name") != item.Name {
		http.Error(w, "Type the application name exactly to confirm deletion.", http.StatusBadRequest)
		return
	}

	job, created, err := h.applicationDeleteJobs.createUnique(id, item.Name)
	if err != nil {
		h.logger.Error("create application deletion job", "application_id", id, "error", err)
		http.Error(w, "The application deletion job could not be created.", http.StatusInternalServerError)
		return
	}
	if created {
		if err := h.startTrackedJob("application-delete:"+strconv.FormatInt(id, 10), func(ctx context.Context) {
			h.runApplicationDeleteJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit application deletion job", "application_id", id, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
	}
	location := "/applications/" + strconv.FormatInt(id, 10) + "?application_delete_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) deleteService(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.Error(w, "The service name is invalid.", http.StatusBadRequest)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The service deletion request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This service deletion page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}
	if firstFormValue(r.Form, "confirmation", "service_name_confirmation", "confirm_service_name") != serviceName {
		http.Error(w, "Type the service name exactly to confirm deletion.", http.StatusBadRequest)
		return
	}

	volumes := r.PostForm["delete_volumes"]
	if len(volumes) > 128 {
		http.Error(w, "Too many selected volumes.", http.StatusBadRequest)
		return
	}
	if len(volumes) > 0 {
		if _, ok := h.serviceDeletion.(serviceVolumeDeletionService); !ok {
			http.Error(w, "Volume deletion is unavailable.", http.StatusBadRequest)
			return
		}
	}
	job, created, err := h.serviceDeleteJobs.createUnique(id, serviceName)
	if err != nil {
		h.logger.Error("create service deletion job", "application_id", id, "service", serviceName, "error", err)
		http.Error(w, "The service deletion job could not be created.", http.StatusInternalServerError)
		return
	}
	if created {
		job.volumes = append([]string(nil), volumes...)
		if err := h.startTrackedJob("service-delete:"+strconv.FormatInt(id, 10)+":"+serviceName, func(ctx context.Context) {
			h.runServiceDeleteJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit service deletion job", "application_id", id, "service", serviceName, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
	}
	location := "/applications/" + strconv.FormatInt(id, 10) + "?service_delete_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) serviceAction(w http.ResponseWriter, r *http.Request, action string) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.Error(w, "The service name is invalid.", http.StatusBadRequest)
		return
	}
	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The service action request was invalid.", http.StatusBadRequest)
		return
	}
	if !h.validRequestCSRF(r) {
		http.Error(w, "This service action page expired. Submit the refreshed page to continue.", http.StatusForbidden)
		return
	}
	switch action {
	case "start", "stop", "restart", "run":
	default:
		http.NotFound(w, r)
		return
	}

	job, created, err := h.serviceActionJobs.createUnique(id, serviceName, action)
	if err != nil {
		if errors.Is(err, ErrServiceActionBusy) {
			http.Error(w, "Another operation is already running for this service. Try again shortly.", http.StatusConflict)
			return
		}
		h.logger.Error("create service action job", "application_id", id, "service", serviceName, "action", action, "error", err)
		http.Error(w, "The service operation could not be started.", http.StatusInternalServerError)
		return
	}
	if created {
		if err := h.startTrackedJob("service-action:"+strconv.FormatInt(id, 10)+":"+serviceName, func(ctx context.Context) {
			h.runServiceActionJob(ctx, job)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit service action job", "application_id", id, "service", serviceName, "action", action, "error", err)
			http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
	}
	base := "/applications/" + strconv.FormatInt(id, 10)
	if r.Form.Get("return_to") == "service-details" {
		base = serviceDetailsPath(id, serviceName)
	}
	location := base + "?service_action_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) serviceActionStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The service operation job ID is required.", http.StatusBadRequest)
		return
	}
	closeURL := sanitizeToastCloseURL(r.URL.Query().Get("close"), id, serviceName)
	progress, ok := h.serviceActionProgress(id, serviceName, jobID, closeURL)
	if !ok {
		http.Error(w, "The service operation job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "service-action-toast.html", pageData{ServiceActionProgress: progress}, http.StatusOK)
}

func (h *Handler) serviceActionProgress(applicationID int64, serviceName, jobID, closeURL string) (*serviceActionProgressData, bool) {
	if jobID == "" {
		return nil, true
	}
	job := h.serviceActionJobs.get(applicationID, serviceName, jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	if closeURL == "" {
		closeURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	}
	progress.CloseURL = closeURL
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/" + url.PathEscape(serviceName) + "/action/status?id=" + url.QueryEscape(jobID) + "&close=" + url.QueryEscape(closeURL)
	if progress.OutputAvailable {
		progress.OutputURL = serviceActionOutputPath(applicationID, serviceName, jobID)
		progress.OutputDialogURL = serviceActionOutputDialogPath(applicationID, serviceName, jobID)
	}
	return &progress, true
}

// serviceActionToastsForPage collects running jobs plus an explicit finished
// job so toasts persist across navigation and still show the final result.
func (h *Handler) serviceActionToastsForPage(applicationID int64, explicitJobID, closeURL string) []*serviceActionProgressData {
	if closeURL == "" {
		closeURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	}
	seen := make(map[string]struct{})
	var toasts []*serviceActionProgressData
	if explicitJobID != "" {
		if job := h.serviceActionJobs.getByID(applicationID, explicitJobID); job != nil {
			snapshot := job.snapshot()
			snapshot.CloseURL = closeURL
			snapshot.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/" + url.PathEscape(snapshot.ServiceName) + "/action/status?id=" + url.QueryEscape(snapshot.JobID) + "&close=" + url.QueryEscape(closeURL)
			if snapshot.OutputAvailable {
				snapshot.OutputURL = serviceActionOutputPath(applicationID, snapshot.ServiceName, snapshot.JobID)
				snapshot.OutputDialogURL = serviceActionOutputDialogPath(applicationID, snapshot.ServiceName, snapshot.JobID)
			}
			toasts = append(toasts, &snapshot)
			seen[snapshot.JobID] = struct{}{}
		}
	}
	for _, job := range h.serviceActionJobs.active(applicationID) {
		snapshot := job.snapshot()
		if _, ok := seen[snapshot.JobID]; ok {
			continue
		}
		snapshot.CloseURL = closeURL
		snapshot.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/" + url.PathEscape(snapshot.ServiceName) + "/action/status?id=" + url.QueryEscape(snapshot.JobID) + "&close=" + url.QueryEscape(closeURL)
		if snapshot.OutputAvailable {
			snapshot.OutputURL = serviceActionOutputPath(applicationID, snapshot.ServiceName, snapshot.JobID)
			snapshot.OutputDialogURL = serviceActionOutputDialogPath(applicationID, snapshot.ServiceName, snapshot.JobID)
		}
		toasts = append(toasts, &snapshot)
	}
	return toasts
}

// sanitizeToastCloseURL keeps toast dismissal on the same application scope
// and falls back to a safe default instead of following an open redirect.
func sanitizeToastCloseURL(raw string, applicationID int64, serviceName string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "/applications/" + strconv.FormatInt(applicationID, 10)
	}
	if strings.HasPrefix(raw, "/applications/"+strconv.FormatInt(applicationID, 10)) {
		return raw
	}
	if serviceName != "" && raw == serviceDetailsPath(applicationID, serviceName) {
		return raw
	}
	return "/applications/" + strconv.FormatInt(applicationID, 10)
}

func serviceActionPastTense(action string) string {
	switch action {
	case "start":
		return "started"
	case "stop":
		return "stopped"
	case "restart":
		return "restarted"
	case "run":
		return "run"
	case "deploy":
		return "deployed"
	case "credentials":
		return "updated"
	default:
		return "changed"
	}
}

func serviceActionPresentTense(action string) string {
	switch action {
	case "start":
		return "Starting"
	case "stop":
		return "Stopping"
	case "restart":
		return "Restarting"
	case "run":
		return "Running"
	case "deploy":
		return "Deploying version to"
	case "credentials":
		return "Updating credentials"
	default:
		return "Updating"
	}
}

func newServiceActionError(action, serviceName string, err error) *serviceActionErrorData {
	pastTense := serviceActionPastTense(action)
	title := "The service could not be " + pastTense
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = "service"
	}
	message := "Service \"" + name + "\" could not be " + pastTense + "."
	if serviceActionIsPortConflict(err) {
		message += " A required port is already in use. See the Docker Compose output below."
	} else {
		message += " See the Docker Compose output below."
	}
	return &serviceActionErrorData{
		Open:        true,
		Action:      action,
		ServiceName: serviceName,
		Title:       title,
		Message:     message,
		Detail:      serviceActionErrorDetail(err),
	}
}

func serviceActionIsPortConflict(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(lower, "port is already allocated") ||
		strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "failed to bind") ||
		strings.Contains(lower, "bind for ")
}

const maxServiceActionDiagnosticLength = 2048

func truncateDiagnosticTail(detail string, maxLength int) string {
	// Docker Compose failures report the cause at the end of the output
	// (after image-pull progress and layer downloads). Keeping the head
	// hides that cause behind truncated progress logs, so retain the tail.
	runes := []rune(detail)
	if len(runes) > maxLength {
		return "…" + string(runes[len(runes)-maxLength:])
	}
	return detail
}

func stripComposeOperationPrefix(detail string) string {
	// Compose runner operations embed the service name
	// (for example: run compose service "api": ... or
	// run compose restart for service "db": ...). Strip any such
	// operation prefix so the dialog shows the exit status and output.
	for strings.HasPrefix(detail, "run compose ") {
		separator := strings.Index(detail, ": ")
		if separator < 0 {
			break
		}
		next := strings.TrimSpace(detail[separator+2:])
		if next == "" || next == detail {
			break
		}
		detail = next
	}
	return detail
}

func serviceActionErrorDetail(err error) string {
	if err == nil {
		return "no additional details were provided"
	}
	detail := strings.TrimSpace(err.Error())
	prefixes := []string{
		"start service: ",
		"stop service: ",
		"restart service: ",
		"run service: ",
		"get application for service action: ",
		"list services for service action: ",
		"resolve application directory for service action: ",
		"run compose project: ",
	}
	for {
		previous := detail
		for _, prefix := range prefixes {
			if strings.HasPrefix(detail, prefix) {
				detail = strings.TrimSpace(strings.TrimPrefix(detail, prefix))
				break
			}
		}
		if detail == previous {
			break
		}
	}
	detail = redactServiceActionDiagnostics(detail)
	detail = stripComposeOperationPrefix(detail)
	if detail == "" {
		return "no additional details were provided"
	}
	return truncateDiagnosticTail(detail, maxServiceActionDiagnosticLength)
}

func redactServiceActionDiagnostics(detail string) string {
	lines := strings.Split(detail, "\n")
	for index, line := range lines {
		lower := strings.ToLower(line)
		markerIndex := -1
		for _, marker := range []string{"postgres_password", "redis_password", "password=", "password:", "secret=", "token="} {
			if candidate := strings.Index(lower, marker); candidate >= 0 && (markerIndex < 0 || candidate < markerIndex) {
				markerIndex = candidate
			}
		}
		if markerIndex >= 0 {
			lines[index] = line[:markerIndex] + "[sensitive details redacted]"
		}
	}
	return strings.Join(lines, "\n")
}

func (h *Handler) postgreSQLServiceStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The PostgreSQL service job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.postgreSQLProgress(id, jobID)
	if !ok {
		http.Error(w, "The PostgreSQL service job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "postgresql-progress.html", pageData{PostgreSQLProgress: progress}, http.StatusOK)
}

func (h *Handler) redisServiceStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The Redis service job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.redisProgress(id, jobID)
	if !ok {
		http.Error(w, "The Redis service job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "redis-progress.html", pageData{RedisProgress: progress}, http.StatusOK)
}

func (h *Handler) applicationContainerStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The application container job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.applicationContainerProgress(id, jobID)
	if !ok {
		http.Error(w, "The application container job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "application-container-progress.html", pageData{ApplicationContainerProgress: progress}, http.StatusOK)
}

func (h *Handler) serviceDeleteStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	serviceName := r.PathValue("service")
	validatedServiceName, err := application.ValidateServiceName(serviceName)
	if err != nil || validatedServiceName != serviceName {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The service deletion job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.serviceDeleteProgress(id, jobID)
	if !ok || progress.ServiceName != serviceName {
		http.Error(w, "The service deletion job was not found.", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "service-delete-progress.html", pageData{ServiceDeleteProgress: progress}, http.StatusOK)
}

func (h *Handler) applicationDeleteStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	jobID := r.URL.Query().Get("id")
	if jobID == "" {
		http.Error(w, "The application deletion job ID is required.", http.StatusBadRequest)
		return
	}
	progress, ok := h.applicationDeleteProgress(r.Context(), id, jobID)
	if !ok {
		http.Error(w, "The application deletion job was not found.", http.StatusNotFound)
		return
	}
	csrfToken := h.setCSRFCookie(w, r)
	if progress.DeleteURL == "" {
		progress.DeleteURL = "/applications/" + strconv.FormatInt(id, 10) + "/delete"
	}
	progress.CSRFToken = csrfToken
	w.Header().Set("Cache-Control", "no-store")
	h.writeTemplateStatus(w, "application-delete-progress.html", pageData{CSRFToken: csrfToken, ApplicationDeleteProgress: progress}, http.StatusOK)
}

func (h *Handler) postgreSQLProgress(applicationID int64, jobID string) (*postgresProgressData, bool) {
	if jobID == "" {
		return nil, true
	}
	job := h.postgresJobs.get(applicationID, jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/postgresql/status?id=" + url.QueryEscape(jobID)
	progress.CloseURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	return &progress, true
}

func (h *Handler) redisProgress(applicationID int64, jobID string) (*redisProgressData, bool) {
	if jobID == "" {
		return nil, true
	}
	job := h.redisJobs.get(applicationID, jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/redis/status?id=" + url.QueryEscape(jobID)
	progress.CloseURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	return &progress, true
}

func (h *Handler) applicationContainerProgress(applicationID int64, jobID string) (*applicationContainerProgressData, bool) {
	if jobID == "" {
		return nil, true
	}
	job := h.applicationContainerJobs.get(applicationID, jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/application/status?id=" + url.QueryEscape(jobID)
	progress.CloseURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	return &progress, true
}

func (h *Handler) serviceDeleteProgress(applicationID int64, jobID string) (*serviceDeleteProgressData, bool) {
	if jobID == "" {
		return nil, true
	}
	job := h.serviceDeleteJobs.get(applicationID, jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/" + url.PathEscape(progress.ServiceName) + "/delete/status?id=" + url.QueryEscape(jobID)
	progress.CloseURL = "/applications/" + strconv.FormatInt(applicationID, 10)
	return &progress, true
}

func (h *Handler) applicationDeleteProgress(ctx context.Context, applicationID int64, jobID string) (*applicationDeleteProgressData, bool) {
	if jobID != "" {
		if job := h.applicationDeleteJobs.get(applicationID, jobID); job != nil {
			progress := job.snapshot()
			progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/delete/status?id=" + url.QueryEscape(jobID)
			progress.CloseURL = "/applications"
			progress.DeleteURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/delete"
			return &progress, true
		}
	}

	recovery, ok := h.applicationDeletion.(interface {
		GetApplicationDeletion(context.Context, int64) (application.ApplicationDeletionIntent, error)
	})
	if !ok {
		return nil, jobID == ""
	}
	intent, err := recovery.GetApplicationDeletion(ctx, applicationID)
	if errors.Is(err, application.ErrNotFound) {
		return nil, jobID == ""
	}
	if err != nil {
		h.logger.Error("get application deletion recovery state", "application_id", applicationID, "error", err)
		return nil, false
	}
	if jobID == "" && intent.State == "complete" {
		return nil, true
	}
	progress := applicationDeleteProgressFromIntent(intent)
	progress.JobID = "recovery"
	progress.StatusURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/delete/status?id=recovery"
	progress.CloseURL = "/applications"
	if progress.DeleteURL == "" {
		progress.DeleteURL = "/applications/" + strconv.FormatInt(applicationID, 10) + "/delete"
	}
	return progress, true
}

func (h *Handler) postgreSQLServicePage(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}

	item, ok := h.applicationForServicePage(w, r)
	if !ok {
		return
	}
	h.writePostgreSQLServicePage(w, r, http.StatusOK, newPostgreSQLServicePageData(item))
}

func (h *Handler) redisServicePage(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}

	item, ok := h.applicationForServicePage(w, r)
	if !ok {
		return
	}
	h.writeRedisServicePage(w, r, http.StatusOK, newRedisServicePageData(item))
}

func (h *Handler) applicationContainerPage(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		h.writeSetupPage(w, r, http.StatusOK, setupPageData{})
		return
	}

	item, ok := h.applicationForServicePage(w, r)
	if !ok {
		return
	}
	services, err := h.applicationDetails.ListServices(r.Context(), item.ID)
	if err != nil {
		h.logger.Error("list application services for application container", "application_id", item.ID, "error", err)
		http.Error(w, "The application services could not be read.", http.StatusInternalServerError)
		return
	}
	data := newApplicationContainerPageData(item)
	data.Services = services
	if preset, ok := application.FindServicePreset(r.URL.Query().Get("preset")); ok {
		applyServicePresetToContainerData(&data, preset)
	}
	h.writeApplicationContainerPage(w, r, http.StatusOK, data)
}

func (h *Handler) createPostgreSQLService(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get application for PostgreSQL service", "id", id, "error", err)
		http.Error(w, "The application could not be read.", http.StatusInternalServerError)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The PostgreSQL service request was invalid.", http.StatusBadRequest)
		return
	}
	data := postgresqlServicePageData{
		Application:     item,
		ServiceName:     firstFormValue(r.Form, "service_name", "name"),
		PostgresVersion: firstFormValue(r.Form, "postgres_version", "version"),
		DatabaseName:    firstFormValue(r.Form, "database_name", "db_name"),
		DatabaseUser:    firstFormValue(r.Form, "database_user", "username", "user"),
	}
	if !h.validRequestCSRF(r) {
		data.Error = "This database page expired. Submit the refreshed form to continue."
		h.writePostgreSQLServicePage(w, r, http.StatusForbidden, data)
		return
	}

	input := application.PostgreSQLServiceInput{
		ServiceName:      data.ServiceName,
		PostgresVersion:  data.PostgresVersion,
		DatabaseName:     data.DatabaseName,
		DatabaseUser:     data.DatabaseUser,
		DatabasePassword: firstFormValue(r.Form, "database_password", "password"),
	}
	if validator, ok := h.postgresManager.(postgresqlInputValidator); ok {
		if err := validator.ValidatePostgreSQLServiceInput(input); err != nil {
			message := postgresUserMessage(err)
			h.logger.Info("create PostgreSQL service rejected", "application_id", id, "reason", message)
			data.Error = message
			h.writePostgreSQLServicePage(w, r, http.StatusBadRequest, data)
			return
		}
	}
	job, created, err := h.postgresJobs.createUnique(id)
	if err != nil {
		h.logger.Error("create PostgreSQL service job", "application_id", id, "error", err)
		h.writePostgreSQLServicePage(w, r, http.StatusInternalServerError, data)
		return
	}
	if created {
		if err := h.startTrackedJob("postgres-create:"+strconv.FormatInt(id, 10), func(ctx context.Context) {
			h.runPostgresJob(ctx, job, input)
		}); err != nil {
			job.fail(err)
			input.DatabasePassword = ""
			h.logger.Error("admit PostgreSQL service job", "application_id", id, "error", err)
			h.writePostgreSQLServicePage(w, r, http.StatusServiceUnavailable, data)
			return
		}
	}
	location := "/applications/" + strconv.FormatInt(id, 10) + "?postgres_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) createRedisService(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get application for Redis service", "id", id, "error", err)
		http.Error(w, "The application could not be read.", http.StatusInternalServerError)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The Redis service request was invalid.", http.StatusBadRequest)
		return
	}
	data := redisServicePageData{
		Application:   item,
		ServiceName:   firstFormValue(r.Form, "service_name", "name"),
		RedisVersion:  firstFormValue(r.Form, "redis_version", "version"),
		Port:          firstFormValue(r.Form, "port"),
		PersistToDisk: r.Form.Get("persist_to_disk") == "on",
	}
	if !h.validRequestCSRF(r) {
		data.Error = "This Redis page expired. Submit the refreshed form to continue."
		h.writeRedisServicePage(w, r, http.StatusForbidden, data)
		return
	}

	input := application.RedisServiceInput{
		ServiceName:   data.ServiceName,
		RedisVersion:  data.RedisVersion,
		Port:          data.Port,
		Password:      firstFormValue(r.Form, "password", "redis_password"),
		PersistToDisk: data.PersistToDisk,
	}
	if validator, ok := h.redisManager.(redisInputValidator); ok {
		if err := validator.ValidateRedisServiceInput(input); err != nil {
			message := redisUserMessage(err)
			h.logger.Info("create Redis service rejected", "application_id", id, "reason", message)
			data.Error = message
			h.writeRedisServicePage(w, r, http.StatusBadRequest, data)
			return
		}
	}
	job, created, err := h.redisJobs.createUnique(id)
	if err != nil {
		h.logger.Error("create Redis service job", "application_id", id, "error", err)
		h.writeRedisServicePage(w, r, http.StatusInternalServerError, data)
		return
	}
	if created {
		if err := h.startTrackedJob("redis-create:"+strconv.FormatInt(id, 10), func(ctx context.Context) {
			h.runRedisJob(ctx, job, input)
		}); err != nil {
			job.fail(err)
			input.Password = ""
			h.logger.Error("admit Redis service job", "application_id", id, "error", err)
			h.writeRedisServicePage(w, r, http.StatusServiceUnavailable, data)
			return
		}
	}
	location := "/applications/" + strconv.FormatInt(id, 10) + "?redis_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) createApplicationContainer(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.logger.Error("get application for application container", "id", id, "error", err)
		http.Error(w, "The application could not be read.", http.StatusInternalServerError)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The application container request was invalid.", http.StatusBadRequest)
		return
	}
	data := applicationContainerPageData{
		Application:       item,
		ServiceName:       firstFormValue(r.Form, "service_name", "name"),
		ImageName:         firstFormValue(r.Form, "image_name", "image"),
		UseDockerRegistry: r.Form.Get("use_docker_registry") == "on",
		AutoStart:         r.Form.Get("auto_start") == "on",
		Entrypoint:        firstFormValue(r.Form, "entrypoint", "entrypoint_command"),
		Healthcheck: application.ApplicationHealthcheck{
			Command:     firstFormValue(r.Form, "healthcheck_command", "healthcheck_test"),
			Interval:    firstFormValue(r.Form, "healthcheck_interval"),
			Timeout:     firstFormValue(r.Form, "healthcheck_timeout"),
			Retries:     firstFormValue(r.Form, "healthcheck_retries"),
			StartPeriod: firstFormValue(r.Form, "healthcheck_start_period"),
		},
		DependsOn:      applicationContainerDependenciesFromForm(r.Form),
		RestartPolicy:  firstFormValue(r.Form, "restart_policy", "restart"),
		PortMappings:   applicationContainerPortsFromForm(r.Form),
		VolumeMappings: applicationContainerVolumesFromForm(r.Form),
	}
	services, err := h.applicationDetails.ListServices(r.Context(), item.ID)
	if err != nil {
		h.logger.Error("list application services for application container", "application_id", id, "error", err)
		http.Error(w, "The application services could not be read.", http.StatusInternalServerError)
		return
	}
	data.Services = services
	if strings.TrimSpace(data.ServiceName) == "" {
		data.ServiceName = "app"
	}
	if strings.TrimSpace(data.ImageName) == "" {
		data.ImageName = defaultApplicationContainerImageName(data.ServiceName)
	}
	if strings.TrimSpace(data.RestartPolicy) == "" {
		data.RestartPolicy = application.ApplicationRestartPolicyUnlessStopped
	}
	if !h.validRequestCSRF(r) {
		data.Error = "This application container page expired. Submit the refreshed form to continue."
		h.writeApplicationContainerPage(w, r, http.StatusForbidden, data)
		return
	}

	input := application.ApplicationServiceInput{
		ServiceName:    data.ServiceName,
		ImageName:      applicationContainerImageName(data.ImageName, data.UseDockerRegistry),
		AutoStart:      data.AutoStart,
		Entrypoint:     data.Entrypoint,
		Healthcheck:    data.Healthcheck,
		DependsOn:      applicationContainerNonEmptyDependencies(data.DependsOn),
		RestartPolicy:  data.RestartPolicy,
		PortMappings:   applicationContainerNonEmptyPorts(data.PortMappings),
		VolumeMappings: applicationContainerNonEmptyVolumes(data.VolumeMappings),
	}
	if validator, ok := h.applicationContainerManager.(applicationContainerInputValidator); ok {
		if err := validator.ValidateApplicationServiceInput(input); err != nil {
			message := applicationContainerUserMessage(err)
			h.logger.Info("create application container rejected", "application_id", id, "reason", message)
			data.Error = message
			h.writeApplicationContainerPage(w, r, http.StatusBadRequest, data)
			return
		}
	}
	job, created, err := h.applicationContainerJobs.createUnique(id, input.AutoStart)
	if err != nil {
		h.logger.Error("create application container job", "application_id", id, "error", err)
		h.writeApplicationContainerPage(w, r, http.StatusInternalServerError, data)
		return
	}
	if created {
		if err := h.startTrackedJob("application-create:"+strconv.FormatInt(id, 10), func(ctx context.Context) {
			h.runApplicationContainerJob(ctx, job, input)
		}); err != nil {
			job.fail(err)
			h.logger.Error("admit application container job", "application_id", id, "error", err)
			h.writeApplicationContainerPage(w, r, http.StatusServiceUnavailable, data)
			return
		}
	}
	location := "/applications/" + strconv.FormatInt(id, 10) + "?application_job=" + url.QueryEscape(job.id)
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (h *Handler) applicationForServicePage(w http.ResponseWriter, r *http.Request) (application.Application, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return application.Application{}, false
	}
	item, err := h.applicationDetails.Get(r.Context(), id)
	if errors.Is(err, application.ErrNotFound) {
		http.NotFound(w, r)
		return application.Application{}, false
	}
	if err != nil {
		h.logger.Error("get application for PostgreSQL service", "id", id, "error", err)
		http.Error(w, "The application could not be read.", http.StatusInternalServerError)
		return application.Application{}, false
	}
	return item, true
}

func newPostgreSQLServicePageData(item application.Application) postgresqlServicePageData {
	return postgresqlServicePageData{
		Application:     item,
		ServiceName:     "db",
		PostgresVersion: "17",
		DatabaseName:    item.Name,
		DatabaseUser:    "appuser",
	}
}

func (h *Handler) createApplication(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := h.setupManager.NeedsSetup()
	if err != nil {
		h.logger.Error("inspect setup state", "error", err)
		http.Error(w, "The setup state could not be read.", http.StatusInternalServerError)
		return
	}
	if needsSetup {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	if err := parseBoundedForm(w, r); err != nil {
		http.Error(w, "The application request was invalid.", http.StatusBadRequest)
		return
	}
	data := applicationPageData{
		Name:       firstFormValue(r.Form, "name", "application_name"),
		FolderName: firstFormValue(r.Form, "folder_name", "folder"),
		ModalOpen:  true,
	}
	if !h.validRequestCSRF(r) {
		data.Error = "This applications page expired. Submit the refreshed form to continue."
		data.Applications = h.currentApplications(r.Context())
		data.PendingDeletions = h.pendingApplicationDeletions(r.Context())
		h.writeApplicationPage(w, r, http.StatusForbidden, data)
		return
	}

	if _, err := h.applicationManager.Create(r.Context(), data.Name, data.FolderName); err != nil {
		h.logger.Info("create application rejected", "reason", userMessage(err))
		data.Error = userMessage(err)
		data.Applications = h.currentApplications(r.Context())
		data.PendingDeletions = h.pendingApplicationDeletions(r.Context())
		h.writeApplicationPage(w, r, http.StatusBadRequest, data)
		return
	}
	http.Redirect(w, r, "/applications", http.StatusSeeOther)
}

func (h *Handler) currentApplications(ctx context.Context) []application.Application {
	items, err := h.applicationManager.List(ctx)
	if err != nil {
		h.logger.Error("list applications after create failure", "error", err)
		return nil
	}
	return items
}

// pendingApplicationDeletions returns incomplete deletion tombstones for the
// Applications page banner. It uses an optional interface so handlers built
// with partial test fakes keep working; a list failure hides the banner
// rather than breaking the page.
func (h *Handler) pendingApplicationDeletions(ctx context.Context) []application.ApplicationDeletionIntent {
	lister, ok := h.applicationManager.(applicationDeletionLister)
	if !ok {
		return nil
	}
	intents, err := lister.ListIncompleteApplicationDeletions(ctx)
	if err != nil {
		h.logger.Error("list incomplete application deletions", "error", err)
		return nil
	}
	return intents
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		info := version.Current()
		_ = json.NewEncoder(w).Encode(struct {
			Status  string `json:"status"`
			Version string `json:"version"`
			Commit  string `json:"commit"`
		}{Status: "ok", Version: info.Version, Commit: info.Commit})
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (h *Handler) writeTemplate(w http.ResponseWriter, name string, data pageData) {
	h.writeTemplateStatus(w, name, data, http.StatusOK)
}

func (h *Handler) writeTemplateStatus(w http.ResponseWriter, name string, data pageData, status int) {
	var body bytes.Buffer
	if err := h.templates.ExecuteTemplate(&body, name, data); err != nil {
		h.logger.Error("render template", "template", name, "error", err)
		http.Error(w, "The page could not be rendered.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func (h *Handler) writeLoginPage(w http.ResponseWriter, status int, data loginPageData) {
	data.LocalEnabled = h.localAuthenticationEnabled()
	data.GoogleEnabled = h.googleAuthenticationEnabled()
	if data.Next == "" {
		data.Next = "/"
	}

	var body bytes.Buffer
	if err := h.templates.ExecuteTemplate(&body, "login.html", data); err != nil {
		h.logger.Error("render login template", "error", err)
		http.Error(w, "The page could not be rendered.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func userMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrNameRequired):
		return "Enter an application name."
	case errors.Is(err, application.ErrNameTooLong):
		return "Application names must be 64 characters or fewer."
	case errors.Is(err, application.ErrNameInvalid):
		return "Application names cannot contain control characters."
	case errors.Is(err, application.ErrFolderNameRequired):
		return "Enter a folder name."
	case errors.Is(err, application.ErrFolderNameTooLong):
		return "Folder names must be 64 characters or fewer."
	case errors.Is(err, application.ErrFolderNameInvalid):
		return "Folder names must be a single, valid directory name."
	case errors.Is(err, application.ErrAlreadyExists):
		return "An application with that name or folder already exists."
	case errors.Is(err, application.ErrApplicationDeletionInProgress):
		return "An application deletion is still in progress for that folder. Retry after deletion finishes."
	default:
		return "The application could not be created."
	}
}

func backupValidationMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrBackupScheduleTypeInvalid):
		return "Choose hourly, daily, or weekly backups."
	case errors.Is(err, application.ErrBackupHourInvalid):
		return "The backup hour must be between 00 and 23."
	case errors.Is(err, application.ErrBackupMinuteInvalid):
		return "The backup minute must be between 00 and 59."
	case errors.Is(err, application.ErrBackupWeekdayInvalid):
		return "Choose a valid weekday for weekly backups."
	case errors.Is(err, application.ErrBackupRetentionInvalid):
		return "Retention must be between 1 and 3650 days."
	case errors.Is(err, application.ErrBackupFileNameInvalid):
		return "The selected backup file is invalid."
	default:
		return "The backup request is invalid."
	}
}

func serviceTypeClass(serviceType string) string {
	switch strings.ToLower(strings.TrimSpace(serviceType)) {
	case application.ServiceTypePostgreSQL, "postgres", "database", "db":
		return "database"
	case "redis", "cache":
		return "cache"
	default:
		return "app"
	}
}

func serviceDetailsPath(applicationID int64, serviceName string) string {
	return "/applications/" + strconv.FormatInt(applicationID, 10) + "/services/" + url.PathEscape(serviceName)
}

func backupDownloadPath(applicationID int64, serviceName, fileName string) string {
	return serviceDetailsPath(applicationID, serviceName) + "/backups/download?backup_file=" + url.QueryEscape(fileName)
}

func applicationRoutingPath(applicationID, domainID int64) string {
	return "/applications/" + strconv.FormatInt(applicationID, 10) + "/domains/" + strconv.FormatInt(domainID, 10) + "/routing"
}

func routingHost(domainName, subdomain string) string {
	if subdomain == "" {
		return domainName
	}
	return subdomain + "." + domainName
}

func environmentSensitive(variable application.EnvironmentVariable) bool {
	return variable.Sensitive || application.IsSensitiveEnvironmentKey(variable.Key)
}

func serviceTypeLabel(serviceType string) string {
	if strings.EqualFold(strings.TrimSpace(serviceType), application.ServiceTypeApplication) {
		return "Application"
	}
	switch serviceTypeClass(serviceType) {
	case "database":
		return "Database"
	case "cache":
		return "Cache"
	default:
		return "App"
	}
}

func servicePresetCategoryLabel(category string) string {
	return application.ServicePresetCategoryLabel(category)
}

func serviceStatusClass(status string) string {
	lower := strings.ToLower(strings.TrimSpace(status))
	switch {
	case serviceIsRunning(lower):
		return "service-status-running"
	case strings.Contains(lower, "restarting"), strings.Contains(lower, "paused"), strings.HasPrefix(lower, "created"):
		return "service-status-warning"
	case strings.HasPrefix(lower, "stopped"), strings.Contains(lower, "exited"), strings.Contains(lower, "dead"), strings.Contains(lower, "removing"):
		return "service-status-failed"
	default:
		return "service-status-neutral"
	}
}

func serviceIsRunning(status string) bool {
	lower := strings.ToLower(strings.TrimSpace(status))
	return strings.HasPrefix(lower, "up") || strings.HasPrefix(lower, "running") || strings.HasPrefix(lower, "started")
}

func serviceIsStopped(status string) bool {
	lower := strings.ToLower(strings.TrimSpace(status))
	return strings.HasPrefix(lower, "stopped") || strings.HasPrefix(lower, "exited") || strings.HasPrefix(lower, "dead")
}

func backupTimeText(backup application.Backup) string {
	if backup.CreatedAt.IsZero() {
		return "—"
	}
	return backup.CreatedAt.Local().Format("2006-01-02 15:04")
}

func backupTimeISO(backup application.Backup) string {
	if backup.CreatedAt.IsZero() {
		return ""
	}
	return backup.CreatedAt.Format(time.RFC3339)
}

func backupAtText(at time.Time) string {
	if at.IsZero() {
		return "—"
	}
	return at.Local().Format("2006-01-02 15:04")
}

func backupAtISO(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Format(time.RFC3339)
}

func backupSizeText(size int64) string {
	if size < 0 {
		return "—"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	value := float64(size)
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return strconv.FormatInt(size, 10) + " " + units[unit]
	}
	if value >= 10 {
		return fmt.Sprintf("%.0f %s", value, units[unit])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

func backupStatusClass(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "successful", "success":
		return "backup-status-success"
	case "failed", "failure":
		return "backup-status-failed"
	default:
		return "backup-status-neutral"
	}
}

func backupStatusText(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "successful", "success":
		return "Successful"
	case "failed", "failure":
		return "Failed"
	default:
		return "Not run"
	}
}

func backupScheduleTypeText(scheduleType string) string {
	switch strings.ToLower(strings.TrimSpace(scheduleType)) {
	case application.BackupScheduleHourly:
		return "Hourly"
	case application.BackupScheduleDaily:
		return "Daily"
	case application.BackupScheduleWeekly:
		return "Weekly"
	default:
		return "Unknown"
	}
}

func backupWeekdayText(weekday string) string {
	switch strings.ToLower(strings.TrimSpace(weekday)) {
	case "monday":
		return "Monday"
	case "tuesday":
		return "Tuesday"
	case "wednesday":
		return "Wednesday"
	case "thursday":
		return "Thursday"
	case "friday":
		return "Friday"
	case "saturday":
		return "Saturday"
	case "sunday":
		return "Sunday"
	default:
		return "Unknown"
	}
}

func backupStatusIcon(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "successful", "success":
		return "✓"
	case "failed", "failure":
		return "!"
	default:
		return "·"
	}
}

func serviceLogLines(logs string) []string {
	logs = strings.Trim(logs, "\r\n")
	if logs == "" {
		return nil
	}
	return strings.Split(logs, "\n")
}

func proxyLogLines(logs string) []string {
	lines := serviceLogLines(logs)
	if len(lines) <= application.ProxyLogLineLimit {
		return lines
	}
	return lines[len(lines)-application.ProxyLogLineLimit:]
}

func serviceCreatedAt(service application.Service) time.Time {
	if !service.ContainerCreatedAt.IsZero() {
		return service.ContainerCreatedAt
	}
	return service.CreatedAt
}

func serviceCreatedAtText(service application.Service) string {
	createdAt := serviceCreatedAt(service)
	if createdAt.IsZero() {
		return "—"
	}
	return createdAt.Format("2006-01-02 15:04")
}

func serviceCreatedAtISO(service application.Service) string {
	createdAt := serviceCreatedAt(service)
	if createdAt.IsZero() {
		return ""
	}
	return createdAt.Format(time.RFC3339)
}

func serviceCreatedAtTitle(service application.Service) string {
	createdAt := serviceCreatedAt(service)
	if createdAt.IsZero() {
		return "Creation date unavailable"
	}
	return createdAt.Format("2006-01-02 15:04:05 MST")
}

func servicePublishedHostPorts(ports string) []string {
	trimmed := strings.TrimSpace(ports)
	if trimmed == "" {
		return nil
	}
	var result []string
	seen := make(map[string]struct{})
	for _, part := range strings.Split(trimmed, ",") {
		binding := strings.TrimSpace(part)
		if binding == "" {
			continue
		}
		arrow := strings.Index(binding, "->")
		if arrow < 0 {
			continue
		}
		published := strings.TrimSpace(binding[:arrow])
		if published == "" {
			continue
		}
		hostPort := published
		if index := strings.LastIndex(published, ":"); index >= 0 {
			hostPort = strings.TrimSpace(published[index+1:])
		}
		hostPort = strings.TrimSpace(hostPort)
		if hostPort == "" {
			continue
		}
		portNumber, err := strconv.Atoi(hostPort)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			continue
		}
		normalized := strconv.Itoa(portNumber)
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		result = append(result, normalized)
	}
	return result
}

func serviceSSHTunnelCommands(ports, ipAddress string) []string {
	ipAddress = strings.TrimSpace(ipAddress)
	if ipAddress == "" {
		return nil
	}
	hostPorts := servicePublishedHostPorts(ports)
	if len(hostPorts) == 0 {
		return nil
	}
	commands := make([]string, 0, len(hostPorts))
	for _, hostPort := range hostPorts {
		commands = append(commands, "ssh -N -L "+hostPort+":localhost:"+hostPort+" root@"+ipAddress)
	}
	return commands
}

func registryPushedAtText(image application.RegistryImage) string {
	return registryTimeText(image.PushedAt)
}

func registryPushedAtISO(image application.RegistryImage) string {
	return registryTimeISO(image.PushedAt)
}

func registryPushedAtTitle(image application.RegistryImage) string {
	return registryTimeTitle(image.PushedAt)
}

func registryTimeText(pushedAt time.Time) string {
	if pushedAt.IsZero() {
		return "—"
	}
	return pushedAt.Format("2006-01-02 15:04")
}

func registryTimeISO(pushedAt time.Time) string {
	if pushedAt.IsZero() {
		return ""
	}
	return pushedAt.Format(time.RFC3339)
}

func registryTimeTitle(pushedAt time.Time) string {
	if pushedAt.IsZero() {
		return "Push date unavailable"
	}
	return pushedAt.Format("2006-01-02 15:04:05 MST")
}

func postgresUserMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrServiceNameRequired):
		return "Enter a service name."
	case errors.Is(err, application.ErrServiceNameTooLong):
		return "Service names must be 64 characters or fewer."
	case errors.Is(err, application.ErrServiceNameInvalid):
		return "Service names may contain only letters, numbers, dots, hyphens, and underscores."
	case errors.Is(err, application.ErrPostgresVersionRequired):
		return "Enter a PostgreSQL version."
	case errors.Is(err, application.ErrPostgresVersionTooLong):
		return "PostgreSQL versions must be 64 characters or fewer."
	case errors.Is(err, application.ErrPostgresVersionInvalid):
		return "PostgreSQL versions may contain only Docker image tag characters."
	case errors.Is(err, application.ErrDatabaseNameRequired):
		return "Enter a database name."
	case errors.Is(err, application.ErrDatabaseNameTooLong):
		return "Database names must be 63 characters or fewer."
	case errors.Is(err, application.ErrDatabaseNameInvalid):
		return "Database names may contain only letters, numbers, spaces, dots, hyphens, and underscores."
	case errors.Is(err, application.ErrDatabaseUserRequired):
		return "Enter a database user."
	case errors.Is(err, application.ErrDatabaseUserTooLong):
		return "Database users must be 63 characters or fewer."
	case errors.Is(err, application.ErrDatabaseUserInvalid):
		return "Database users may contain only letters, numbers, and underscores."
	case errors.Is(err, application.ErrDatabasePasswordTooLong):
		return "Database passwords must be 256 characters or fewer."
	case errors.Is(err, application.ErrDatabasePasswordInvalid):
		return "Database passwords cannot contain control characters."
	case errors.Is(err, application.ErrServiceAlreadyExists):
		return "A service with that name already exists."
	default:
		return postgresOperationalUserMessage(err)
	}
}

func redisUserMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrServiceNameRequired):
		return "Enter a service name."
	case errors.Is(err, application.ErrServiceNameTooLong):
		return "Service names must be 64 characters or fewer."
	case errors.Is(err, application.ErrServiceNameInvalid):
		return "Service names may contain only letters, numbers, dots, hyphens, and underscores."
	case errors.Is(err, application.ErrRedisVersionRequired):
		return "Enter a Redis version."
	case errors.Is(err, application.ErrRedisVersionTooLong):
		return "Redis versions must be 64 characters or fewer."
	case errors.Is(err, application.ErrRedisVersionInvalid):
		return "Redis versions may contain only Docker image tag characters."
	case errors.Is(err, application.ErrRedisPortRequired):
		return "Enter a Redis port."
	case errors.Is(err, application.ErrRedisPortTooLong), errors.Is(err, application.ErrRedisPortInvalid):
		return "Redis ports must be numbers from 1 to 65535."
	case errors.Is(err, application.ErrRedisPasswordTooLong):
		return "Redis passwords must be 256 characters or fewer."
	case errors.Is(err, application.ErrRedisPasswordInvalid):
		return "Redis passwords cannot contain control characters."
	case errors.Is(err, application.ErrServiceAlreadyExists):
		return "A service with that name already exists."
	default:
		return redisOperationalUserMessage(err)
	}
}

func applicationContainerUserMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrServiceNameRequired):
		return "Enter a service name."
	case errors.Is(err, application.ErrServiceNameTooLong):
		return "Service names must be 64 characters or fewer."
	case errors.Is(err, application.ErrServiceNameInvalid):
		return "Service names may contain only letters, numbers, dots, hyphens, and underscores."
	case errors.Is(err, application.ErrImageNameRequired):
		return "Enter an image name or leave it empty to use the local registry default."
	case errors.Is(err, application.ErrImageNameTooLong):
		return "Image names must be 255 characters or fewer."
	case errors.Is(err, application.ErrImageNameInvalid):
		return "Enter a valid Docker image reference."
	case errors.Is(err, application.ErrApplicationEntrypointTooLong):
		return "Entrypoint commands must be 4096 characters or fewer."
	case errors.Is(err, application.ErrApplicationEntrypointInvalid):
		return "Entrypoint commands cannot contain control characters."
	case errors.Is(err, application.ErrApplicationHealthcheckCommandTooLong):
		return "Healthcheck commands must be 4096 characters or fewer."
	case errors.Is(err, application.ErrApplicationHealthcheckCommandInvalid):
		return "Healthcheck commands cannot contain control characters."
	case errors.Is(err, application.ErrApplicationHealthcheckIntervalInvalid):
		return "Enter a valid positive healthcheck interval, such as 30s."
	case errors.Is(err, application.ErrApplicationHealthcheckTimeoutInvalid):
		return "Enter a valid positive healthcheck timeout, such as 5s."
	case errors.Is(err, application.ErrApplicationHealthcheckRetriesInvalid):
		return "Healthcheck retries must be a number from 1 to 1000."
	case errors.Is(err, application.ErrApplicationHealthcheckStartPeriodInvalid):
		return "Enter a valid non-negative healthcheck start period, such as 0s."
	case errors.Is(err, application.ErrApplicationDependencyServiceRequired):
		return "Choose a service for each dependency."
	case errors.Is(err, application.ErrApplicationDependencyServiceInvalid):
		return "Choose a valid dependency service."
	case errors.Is(err, application.ErrApplicationDependencyServiceNotFound):
		return "Dependencies must use services already registered in this application."
	case errors.Is(err, application.ErrApplicationDependencyConditionInvalid):
		return "Choose a valid dependency condition."
	case errors.Is(err, application.ErrApplicationDependencyDuplicate):
		return "Each dependency service can be selected only once."
	case errors.Is(err, application.ErrApplicationDependencySelf):
		return "A container cannot depend on itself."
	case errors.Is(err, application.ErrApplicationRestartPolicyInvalid):
		return "Choose a valid restart policy."
	case errors.Is(err, application.ErrApplicationPortMappingInvalid):
		return "Port mappings must use ports from 1 to 65535 and a valid protocol."
	case errors.Is(err, application.ErrApplicationVolumeSourceRequired):
		return "Enter a volume source."
	case errors.Is(err, application.ErrApplicationVolumeSourceInvalid):
		return "Volume sources must be named volumes or paths inside the application directory."
	case errors.Is(err, application.ErrApplicationVolumeTargetRequired):
		return "Enter a container path for each volume."
	case errors.Is(err, application.ErrApplicationVolumeTargetInvalid):
		return "Volume container paths must be absolute paths without parent traversal."
	case errors.Is(err, application.ErrApplicationVolumeOptionsInvalid):
		return "Mount options may contain comma-separated Compose options such as rw or ro,z."
	case errors.Is(err, application.ErrServiceAlreadyExists):
		return "A service with that name already exists."
	default:
		return applicationContainerOperationalUserMessage(err)
	}
}

func composeImportUserError(err error) bool {
	return errors.Is(err, application.ErrComposeFileRequired) ||
		errors.Is(err, application.ErrComposeFileTooLarge) ||
		errors.Is(err, application.ErrComposeFileInvalid) ||
		errors.Is(err, application.ErrComposeProjectHasNoServices) ||
		errors.Is(err, application.ErrComposeServicesAlreadyExist)
}

func environmentImportUserError(err error) bool {
	return errors.Is(err, application.ErrEnvironmentImportFileRequired) ||
		errors.Is(err, application.ErrEnvironmentImportFileTooLarge) ||
		errors.Is(err, application.ErrEnvironmentImportInvalid)
}

func environmentImportKind(value string) string {
	if value == "secrets" {
		return "secrets"
	}
	return "variables"
}

func environmentImportMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrEnvironmentImportFileRequired):
		return "Choose a vars.env or secrets.env file."
	case errors.Is(err, application.ErrEnvironmentImportFileTooLarge):
		return "Environment files must be 1 MB or smaller."
	case errors.Is(err, application.ErrEnvironmentImportInvalid):
		return "The uploaded environment file is invalid. Use KEY=value entries and try again."
	default:
		return "The environment file could not be imported right now."
	}
}

func composeImportUserMessage(err error) string {
	switch {
	case errors.Is(err, application.ErrComposeFileRequired):
		return "Choose a Docker Compose file."
	case errors.Is(err, application.ErrComposeFileTooLarge):
		return "Compose files must be 4 MB or smaller."
	case errors.Is(err, application.ErrComposeProjectHasNoServices):
		return "The Docker Compose file must define at least one service."
	case errors.Is(err, application.ErrComposeServicesAlreadyExist):
		return "Import is available only before services have been added to this application."
	case errors.Is(err, application.ErrComposeFileInvalid):
		return "The Docker Compose file is invalid or could not be validated. Check the file and try again."
	default:
		return "The Docker Compose project could not be imported right now."
	}
}

const maxApplicationContainerDiagnosticLength = 2048

func applicationContainerOperationalUserMessage(err error) string {
	raw := ""
	if err != nil {
		raw = strings.TrimSpace(err.Error())
	}
	lower := strings.ToLower(raw)
	detail := applicationContainerErrorDetail(err)
	portConflict := strings.Contains(lower, "port is already allocated") ||
		strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "failed to bind") ||
		strings.Contains(lower, "bind for ")

	switch {
	case strings.HasPrefix(lower, "start application service:") && portConflict:
		return "The application container was configured, but it could not be started because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "start application service:"):
		return "The application container was configured, but it could not be started: " + detail
	case portConflict:
		return "The application container could not be created because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "persist application service metadata:"):
		return "The application container could not be created because its metadata could not be saved: " + detail
	case strings.HasPrefix(lower, "add application service to compose file:"):
		return "The application container could not be created because the Compose file could not be updated: " + detail
	case strings.HasPrefix(lower, "write application compose file:"):
		return "The application container could not be created because the Compose file could not be written: " + detail
	case strings.HasPrefix(lower, "write application variables file:") || strings.HasPrefix(lower, "write application secrets file:"):
		return "The application container could not be created because its environment files could not be written: " + detail
	default:
		return "The application container could not be created: " + detail
	}
}

func applicationContainerErrorDetail(err error) string {
	if err == nil {
		return "no additional details were provided"
	}

	detail := strings.TrimSpace(err.Error())
	prefixes := []string{
		"start application service: ",
		"persist application service metadata: ",
		"add application service to Compose file: ",
		"write application Compose file: ",
		"write application variables file: ",
		"write application secrets file: ",
		"read application Compose file: ",
		"read application variables file: ",
		"read application secrets file: ",
		"run compose project: ",
	}
	for {
		previous := detail
		for _, prefix := range prefixes {
			if strings.HasPrefix(detail, prefix) {
				detail = strings.TrimSpace(strings.TrimPrefix(detail, prefix))
				break
			}
		}
		if detail == previous {
			break
		}
	}
	detail = stripComposeOperationPrefix(detail)
	if detail == "" {
		return "no additional details were provided"
	}
	return truncateDiagnosticTail(detail, maxApplicationContainerDiagnosticLength)
}

const maxPostgreSQLDiagnosticLength = 2048

func postgresOperationalUserMessage(err error) string {
	raw := ""
	if err != nil {
		raw = strings.TrimSpace(err.Error())
	}
	lower := strings.ToLower(raw)
	detail := postgresErrorDetail(err)
	portConflict := strings.Contains(lower, "port is already allocated") ||
		strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "failed to bind") ||
		strings.Contains(lower, "bind for ")

	switch {
	case strings.HasPrefix(lower, "start postgresql service:") && portConflict:
		return "The PostgreSQL database was configured, but the container could not be started because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "start postgresql service:"):
		return "The PostgreSQL database was configured, but the container could not be started: " + detail
	case portConflict:
		return "The PostgreSQL database could not be created because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "persist postgresql service metadata:"):
		return "The PostgreSQL database could not be created because its metadata could not be saved: " + detail
	case strings.HasPrefix(lower, "add postgresql service to compose file:"):
		return "The PostgreSQL database could not be created because the Compose file could not be updated: " + detail
	case strings.HasPrefix(lower, "write application compose file:"):
		return "The PostgreSQL database could not be created because the Compose file could not be written: " + detail
	case strings.HasPrefix(lower, "write application environment file:"):
		return "The PostgreSQL database could not be created because its environment file could not be written: " + detail
	case strings.HasPrefix(lower, "generate postgresql password:"):
		return "The PostgreSQL database could not be created because a secure password could not be generated: " + detail
	default:
		return "The PostgreSQL database could not be created: " + detail
	}
}

const maxRedisDiagnosticLength = 2048

func redisOperationalUserMessage(err error) string {
	raw := ""
	if err != nil {
		raw = strings.TrimSpace(err.Error())
	}
	lower := strings.ToLower(raw)
	detail := redisErrorDetail(err)
	portConflict := strings.Contains(lower, "port is already allocated") ||
		strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "failed to bind") ||
		strings.Contains(lower, "bind for ")

	switch {
	case strings.HasPrefix(lower, "start redis service:") && portConflict:
		return "The Redis service was configured, but the container could not be started because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "start redis service:"):
		return "The Redis service was configured, but the container could not be started: " + detail
	case portConflict:
		return "The Redis service could not be created because a required port is already in use. Docker Compose reported: " + detail
	case strings.HasPrefix(lower, "persist redis service metadata:"):
		return "The Redis service could not be created because its metadata could not be saved: " + detail
	case strings.HasPrefix(lower, "add redis service to compose file:"):
		return "The Redis service could not be created because the Compose file could not be updated: " + detail
	case strings.HasPrefix(lower, "write application compose file:"):
		return "The Redis service could not be created because the Compose file could not be written: " + detail
	case strings.HasPrefix(lower, "write application environment file:"):
		return "The Redis service could not be created because its environment file could not be written: " + detail
	default:
		return "The Redis service could not be created: " + detail
	}
}

func redisErrorDetail(err error) string {
	if err == nil {
		return "no additional details were provided"
	}

	detail := strings.TrimSpace(err.Error())
	prefixes := []string{
		"start Redis service: ",
		"persist Redis service metadata: ",
		"add Redis service to Compose file: ",
		"write application Compose file: ",
		"write application environment file: ",
		"read application Compose file: ",
		"read application environment file: ",
		"run compose project: ",
	}
	for {
		previous := detail
		for _, prefix := range prefixes {
			if strings.HasPrefix(detail, prefix) {
				detail = strings.TrimSpace(strings.TrimPrefix(detail, prefix))
				break
			}
		}
		if detail == previous {
			break
		}
	}

	detail = redactRedisDiagnostics(detail)
	detail = stripComposeOperationPrefix(detail)
	if detail == "" {
		return "no additional details were provided"
	}
	return truncateDiagnosticTail(detail, maxRedisDiagnosticLength)
}

func redactRedisDiagnostics(detail string) string {
	lines := strings.Split(detail, "\n")
	for index, line := range lines {
		lower := strings.ToLower(line)
		markerIndex := -1
		for _, marker := range []string{"redis_password", "password=", "password:"} {
			if candidate := strings.Index(lower, marker); candidate >= 0 && (markerIndex < 0 || candidate < markerIndex) {
				markerIndex = candidate
			}
		}
		if markerIndex >= 0 {
			lines[index] = line[:markerIndex] + "[Redis password details redacted]"
		}
	}
	return strings.Join(lines, "\n")
}

func postgresErrorDetail(err error) string {
	if err == nil {
		return "no additional details were provided"
	}

	detail := strings.TrimSpace(err.Error())
	prefixes := []string{
		"start PostgreSQL service: ",
		"persist PostgreSQL service metadata: ",
		"add PostgreSQL service to Compose file: ",
		"write application Compose file: ",
		"write application environment file: ",
		"read application Compose file: ",
		"read application environment file: ",
		"generate PostgreSQL password: ",
		"run compose project: ",
	}
	for {
		previous := detail
		for _, prefix := range prefixes {
			if strings.HasPrefix(detail, prefix) {
				detail = strings.TrimSpace(strings.TrimPrefix(detail, prefix))
				break
			}
		}
		if detail == previous {
			break
		}
	}

	detail = redactPostgreSQLDiagnostics(detail)
	detail = stripComposeOperationPrefix(detail)
	if detail == "" {
		return "no additional details were provided"
	}
	return truncateDiagnosticTail(detail, maxPostgreSQLDiagnosticLength)
}

func redactPostgreSQLDiagnostics(detail string) string {
	lines := strings.Split(detail, "\n")
	for index, line := range lines {
		lower := strings.ToLower(line)
		markerIndex := -1
		for _, marker := range []string{"postgres_password", "password=", "password:"} {
			if candidate := strings.Index(lower, marker); candidate >= 0 && (markerIndex < 0 || candidate < markerIndex) {
				markerIndex = candidate
			}
		}
		if markerIndex >= 0 {
			lines[index] = line[:markerIndex] + "[PostgreSQL password details redacted]"
		}
	}
	return strings.Join(lines, "\n")
}

func firstFormValue(values url.Values, names ...string) string {
	for _, name := range names {
		if value := values.Get(name); value != "" {
			return value
		}
	}
	return ""
}

func defaultApplicationContainerImageName(serviceName string) string {
	return strings.TrimPrefix(application.DefaultApplicationImageName(serviceName), application.LocalRegistryAddress+"/")
}

func applicationContainerImageName(imageName string, useDockerRegistry bool) string {
	imageName = strings.TrimSpace(imageName)
	if useDockerRegistry || imageName == "" {
		return imageName
	}
	// A whole-image placeholder (for example ${FULL_IMAGE}) already resolves
	// to a complete reference; prefixing it with the local registry would
	// produce an unusable repository interpolation.
	if strings.HasPrefix(imageName, "$") {
		return imageName
	}

	localRegistryPrefix := application.LocalRegistryAddress + "/"
	if strings.HasPrefix(imageName, localRegistryPrefix) {
		return imageName
	}
	return localRegistryPrefix + imageName
}

func applicationContainerFormValues(values url.Values, names ...string) []string {
	for _, name := range names {
		if value, ok := values[name]; ok {
			return value
		}
	}
	return nil
}

func applicationContainerDependenciesFromForm(values url.Values) []application.ApplicationServiceDependency {
	services := applicationContainerFormValues(values, "depends_on_service", "depends_on_service[]")
	conditions := applicationContainerFormValues(values, "depends_on_condition", "depends_on_condition[]")
	count := maxApplicationContainerFormValues(len(services), len(conditions))
	if count == 0 {
		return nil
	}
	dependencies := make([]application.ApplicationServiceDependency, count)
	for index := range dependencies {
		if index < len(services) {
			dependencies[index].ServiceName = services[index]
		}
		if index < len(conditions) {
			dependencies[index].Condition = conditions[index]
		}
		if strings.TrimSpace(dependencies[index].ServiceName) != "" && strings.TrimSpace(dependencies[index].Condition) == "" {
			dependencies[index].Condition = application.ApplicationDependencyConditionStarted
		}
	}
	return dependencies
}

func applicationContainerPortsFromForm(values url.Values) []application.ApplicationPortMapping {
	hostPorts := applicationContainerFormValues(values, "port_host", "port_published", "port_host[]")
	containerPorts := applicationContainerFormValues(values, "port_container", "port_target", "port_container[]")
	protocols := applicationContainerFormValues(values, "port_protocol", "port_protocol[]")
	count := maxApplicationContainerFormValues(len(hostPorts), len(containerPorts), len(protocols))
	if count == 0 {
		return nil
	}
	ports := make([]application.ApplicationPortMapping, count)
	for index := range ports {
		if index < len(hostPorts) {
			ports[index].HostPort = hostPorts[index]
		}
		if index < len(containerPorts) {
			ports[index].ContainerPort = containerPorts[index]
		}
		if index < len(protocols) {
			ports[index].Protocol = protocols[index]
		}
		if strings.TrimSpace(ports[index].HostPort) != "" || strings.TrimSpace(ports[index].ContainerPort) != "" {
			if strings.TrimSpace(ports[index].Protocol) == "" {
				ports[index].Protocol = "tcp"
			}
		}
	}
	return ports
}

func applicationContainerVolumesFromForm(values url.Values) []application.ApplicationVolumeMapping {
	sources := applicationContainerFormValues(values, "volume_source", "volume_name", "volume_source[]")
	targets := applicationContainerFormValues(values, "volume_target", "volume_path", "volume_target[]")
	options := applicationContainerFormValues(values, "volume_options", "volume_mode", "volume_options[]")
	count := maxApplicationContainerFormValues(len(sources), len(targets), len(options))
	if count == 0 {
		return nil
	}
	volumes := make([]application.ApplicationVolumeMapping, count)
	for index := range volumes {
		if index < len(sources) {
			volumes[index].Source = sources[index]
		}
		if index < len(targets) {
			volumes[index].Target = targets[index]
		}
		if index < len(options) {
			volumes[index].Options = options[index]
		}
		if strings.TrimSpace(volumes[index].Source) != "" || strings.TrimSpace(volumes[index].Target) != "" {
			if strings.TrimSpace(volumes[index].Options) == "" {
				volumes[index].Options = "rw"
			}
		}
	}
	return volumes
}

func maxApplicationContainerFormValues(lengths ...int) int {
	maximum := 0
	for _, length := range lengths {
		if length > maximum {
			maximum = length
		}
	}
	return maximum
}

func applicationContainerNonEmptyDependencies(values []application.ApplicationServiceDependency) []application.ApplicationServiceDependency {
	result := make([]application.ApplicationServiceDependency, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value.ServiceName) == "" {
			continue
		}
		result = append(result, value)
	}
	return result
}

func applicationContainerNonEmptyPorts(values []application.ApplicationPortMapping) []application.ApplicationPortMapping {
	result := make([]application.ApplicationPortMapping, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value.HostPort) == "" && strings.TrimSpace(value.ContainerPort) == "" {
			continue
		}
		result = append(result, value)
	}
	return result
}

func applicationContainerNonEmptyVolumes(values []application.ApplicationVolumeMapping) []application.ApplicationVolumeMapping {
	result := make([]application.ApplicationVolumeMapping, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value.Source) == "" && strings.TrimSpace(value.Target) == "" {
			continue
		}
		result = append(result, value)
	}
	return result
}

type pageData struct {
	ProxySettingsPage            *proxySettingsPageData
	ActivePage                   string
	Server                       ServerInfo
	CSRFToken                    string
	User                         *sidebarUserData
	Setup                        *setupPageData
	SetupProgress                *setupProgressData
	PostgreSQLProgress           *postgresProgressData
	RedisProgress                *redisProgressData
	ApplicationContainerProgress *applicationContainerProgressData
	ServiceDeleteProgress        *serviceDeleteProgressData
	ApplicationDeleteProgress    *applicationDeleteProgressData
	BackupProgress               *backupProgressData
	ManagedDatabasesProgress     *managedDatabasesProgressData
	DatabaseWorkspacePage        *databaseWorkspacePageData
	SelfUpdateProgress           *selfUpdateProgressData
	ServiceActionProgress        *serviceActionProgressData
	ServiceActionToasts          []*serviceActionProgressData
	ServiceActionOutput          *serviceActionOutputData
	ApplicationVersionProgress   *applicationVersionProgressData
	ProxyActionProgress          *proxyActionProgressData
	ProxyActionToasts            []*proxyActionProgressData
	RegistryMaintenanceToasts    []*registryMaintenanceProgressData
	ApplicationsPage             *applicationPageData
	ApplicationDetailsPage       *applicationDetailsPageData
	ApplicationRoutingPage       *applicationRoutingPageData
	ServiceDetailsPage           *serviceDetailsPageData
	ServiceDeleteVolumes         *serviceDeleteVolumesData
	ProxyPage                    *proxyPageData
	RegistryPage                 *registryPageData
	PostgreSQLServicePage        *postgresqlServicePageData
	RedisServicePage             *redisServicePageData
	ApplicationContainerPage     *applicationContainerPageData
	DashboardPage                *dashboardPageData
	DatabasesPage                *databasesPageData
	ManagedDatabasesBackup       *managedDatabasesBackupFragment
	SettingsPage                 *settingsPageData
	HelpPage                     *helpPageData
}

type sidebarUserData struct {
	Name       string
	Email      string
	PictureURL string
	Initials   string
}

func (h *Handler) shellPageData(r *http.Request) pageData {
	data := pageData{
		Server:    h.server,
		CSRFToken: h.csrfTokenForRequest(r),
	}
	if user, ok := r.Context().Value(authenticatedUserContextKey{}).(redlaunchauth.User); ok && (user.Email != "" || user.Username != "") {
		identity := user.Email
		if user.Username != "" {
			identity = user.Username
		}
		name := strings.TrimSpace(user.Name)
		if name == "" {
			name = identity
		}
		data.User = &sidebarUserData{
			Name:       name,
			Email:      identity,
			PictureURL: safeProfileImageURL(user.PictureURL),
			Initials:   userInitials(name, identity),
		}
	}
	return data
}

func safeProfileImageURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Port() != "" {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "googleusercontent.com" && !strings.HasSuffix(host, ".googleusercontent.com") {
		return ""
	}
	return parsed.String()
}

func userInitials(name, email string) string {
	value := strings.TrimSpace(name)
	if value == "" {
		value = strings.TrimSpace(email)
	}
	words := strings.Fields(value)
	if len(words) == 0 {
		return "?"
	}

	initials := []rune(strings.ToUpper(string([]rune(words[0])[0])))
	if len(words) > 1 {
		last := []rune(words[len(words)-1])
		initials = append(initials, []rune(strings.ToUpper(string(last[0])))...)
	} else if runes := []rune(words[0]); len(runes) > 1 {
		initials = append(initials, []rune(strings.ToUpper(string(runes[1])))...)
	}
	return string(initials)
}

type loginPageData struct {
	CSRFToken      string
	Next           string
	Username       string
	LocalEnabled   bool
	GoogleEnabled  bool
	Error          string
	GoogleLoginURL string
}

type setupPageData struct {
	Error           string
	CSRFToken       string
	InstallProxy    bool
	InstallRegistry bool
}

const (
	maxFormBody                = 1 << 20
	backupDownloadWriteTimeout = 30 * time.Second
)

type applicationPageData struct {
	Applications []application.Application
	// PendingDeletions holds deletion tombstones that have not reached
	// completion. The Applications page offers each as a continue entry
	// point to the existing recovery page instead of only rejecting
	// folder reuse at creation time.
	PendingDeletions []application.ApplicationDeletionIntent
	CSRFToken        string
	Error            string
	Name             string
	FolderName       string
	ModalOpen        bool
}

type applicationDetailsPageData struct {
	ProxySettings                     *proxySettingsPageData
	ProxyActive                       bool
	Application                       application.Application
	Services                          []application.Service
	ServicePresets                    []application.ServicePreset
	ServicePresetCategories           []application.ServicePresetCategory
	ImportError                       string
	EnvironmentImportError            string
	EnvironmentImportKind             string
	EnvironmentImportVariablesContent string
	Domains                           []application.Domain
	Variables                         environmentFilePageData
	Secrets                           environmentFilePageData
	CSRFToken                         string
	DomainEdit                        *domainEditPageData
	DomainDelete                      *domainDeletePageData
	VariableEdit                      *variableEditPageData
	VariableDelete                    *variableDeletePageData
	SecretEdit                        *secretEditPageData
	SecretDelete                      *secretDeletePageData
	ServiceDeleteProgress             *serviceDeleteProgressData
	ApplicationDeleteProgress         *applicationDeleteProgressData
	VersionDeployProgress             *applicationVersionProgressData
	Versions                          application.ApplicationVersions
	ServiceActionError                *serviceActionErrorData
	Clone                             *cloneApplicationPageData
	// ClonedFrom holds the source application ID when the page was reached
	// through a fresh clone redirect, so the page can warn about copied
	// secrets. Zero means no banner.
	ClonedFrom int64
	// NameEdit carries the inline title-edit state. Nil renders the static
	// title; a non-nil value with Editing renders the editor open.
	NameEdit *applicationNameEditData
}

type applicationRoutingPageData struct {
	Application   application.Application
	Domain        application.Domain
	Routings      []application.Routing
	Services      []application.Service
	CSRFToken     string
	RoutingEdit   *routingEditPageData
	RoutingDelete *routingDeletePageData
}

type environmentFilePageData struct {
	ID              string
	ApplicationID   int64
	Title           string
	Description     string
	ApplicationName string
	Entries         []environmentEntryPageData
	Available       bool
	Editable        bool
	MaskValues      bool
	Error           string
	CSRFToken       string
}

type environmentEntryPageData struct {
	Key      string
	Value    string
	HasValue bool
}

func environmentEntriesForPage(entries []application.EnvironmentVariable, secret bool) []environmentEntryPageData {
	result := make([]environmentEntryPageData, 0, len(entries))
	for _, entry := range entries {
		pageEntry := environmentEntryPageData{Key: entry.Key, HasValue: entry.Value != ""}
		if !secret {
			pageEntry.Value = entry.Value
		}
		result = append(result, pageEntry)
	}
	return result
}

type variableEditPageData struct {
	Open         bool
	Add          bool
	Error        string
	OriginalName string
	Name         string
	Value        string
}

type domainEditPageData struct {
	Open  bool
	Error string
	Name  string
}

type domainDeletePageData struct {
	Open  bool
	Name  string
	Error string
}

type routingEditPageData struct {
	Open        bool
	Add         bool
	Error       string
	ID          int64
	Subdomain   string
	Path        string
	ServiceName string
	ServicePort int
	ServicePath string
}

type routingDeletePageData struct {
	Open  bool
	ID    int64
	Host  string
	Error string
}

type variableDeletePageData struct {
	Open  bool
	Name  string
	Error string
}

type secretEditPageData struct {
	Open         bool
	Add          bool
	Error        string
	OriginalName string
	Name         string
	ReplaceValue bool
}

type secretDeletePageData struct {
	Open  bool
	Name  string
	Error string
}

type serviceDetailsPageData struct {
	Application        application.Application
	Details            application.ServiceDetails
	Versions           application.ServiceVersions
	CSRFToken          string
	BackupProgress     *backupProgressData
	ServiceActionError *serviceActionErrorData
}

type serviceActionErrorData struct {
	Open        bool
	Action      string
	ServiceName string
	Title       string
	Message     string
	Detail      string
}

type serviceActionOutputData struct {
	JobID       string
	ServiceName string
	Result      application.OneOffRunResult
	DownloadURL string
}

type proxyPageData struct {
	Details   application.ProxyDetails
	CSRFToken string
}

type registryPageData struct {
	Images []application.RegistryImage
	// Unavailable reports that the local registry container is not
	// installed or not running, as opposed to a failed inspection.
	Unavailable bool
	Error       string
	Notice      string
	CSRFToken   string
	Groups      []registryRepositoryGroup

	DefaultKeep                int
	RetentionAvailable         bool
	RetentionError             string
	Policies                   map[string]int
	PurgeAvailable             bool
	PurgeVersionCount          int
	PurgeRepositoryCount       int
	GarbageCollectionAvailable bool
	MaintenanceRunning         bool
	MaintenanceError           string
}

// registryRepositoryGroup is one repository section on the Registry page.
// PurgeVersions is an advisory preview; execution re-plans with the full
// manifest graph and runtime protection.
type registryRepositoryGroup struct {
	Repository     string
	Images         []application.RegistryImage
	ProtectedTags  map[string]bool
	LatestPushedAt time.Time
	EffectiveKeep  int
	HasOverride    bool
	OverrideKeep   int
	PurgeVersions  []application.RegistryVersion
}

type settingsPageData struct {
	ManagementAccessAvailable bool
	ManagementAccessMode      string
	ManagementAccessSelection string
	ManagementAccessError     string
	ManagementAccessQueued    bool
	ManagementSecureCookies   bool
	MCPEnabled                bool
	MCPActive                 bool
	MCPConnections            []application.OAuthConnection
	MCPDelete                 *mcpConnectionDeletePageData
	Users                     []application.UserAccount
	UsersActive               bool
	UserDialog                string
	UserID                    int64
	UserEmail                 string
	UserError                 string
	CanDeleteUser             bool
	Domains                   []application.RedlaunchDomain
	CSRFToken                 string
	DomainEdit                *domainEditPageData
	DomainDelete              *domainDeletePageData

	SSHKeys          []application.ServerSSHKey
	SSHKeysUsername  string
	SSHKeySetup      *application.ServerSSHKeySetup
	SSHKeyCreateOpen bool
	SSHKeyError      string
	SSHKeyNotice     string
	SSHKeyName       string
	SSHKeyDelete     *sshKeyDeletePageData
	SSHActive        bool

	APITokens          []application.APIToken
	APITokenSetup      *application.APITokenSetup
	APITokenCreateOpen bool
	APITokenError      string
	APITokenName       string
	// APITokenApplicationRef preserves the application picker selection
	// across creation validation failures.
	APITokenApplicationRef string
	// APITokenExpiryRef preserves the expiry picker selection across
	// creation validation failures.
	APITokenExpiryRef string
	// APITokenApplications lists every managed application as a token scope
	// candidate in the creation form.
	APITokenApplications []application.Application
	// APITokenApplicationNames resolves token scopes for display.
	APITokenApplicationNames map[int64]string
	APITokenDelete           *apiTokenDeletePageData
	APITokensActive          bool

	UpdateCurrentVersion string
	UpdateStatus         *application.UpdateStatus
	UpdateState          *application.UpdateState
	UpdateError          string
}

type sshKeyDeletePageData struct {
	Open        bool
	ID          int64
	DisplayName string
	Error       string
}

type mcpConnectionDeletePageData struct {
	ID         int64
	ClientName string
	Resource   string
	Error      string
}

type apiTokenDeletePageData struct {
	Open        bool
	ID          int64
	DisplayName string
	Error       string
}

type postgresqlServicePageData struct {
	Application     application.Application
	CSRFToken       string
	Error           string
	ServiceName     string
	PostgresVersion string
	DatabaseName    string
	DatabaseUser    string
}

type redisServicePageData struct {
	Application   application.Application
	CSRFToken     string
	Error         string
	ServiceName   string
	RedisVersion  string
	Port          string
	PersistToDisk bool
}

type applicationContainerPageData struct {
	Application       application.Application
	Services          []application.Service
	CSRFToken         string
	Error             string
	IsEdit            bool
	ServiceName       string
	ImageName         string
	UseDockerRegistry bool
	AutoStart         bool
	Entrypoint        string
	Healthcheck       application.ApplicationHealthcheck
	DependsOn         []application.ApplicationServiceDependency
	RestartPolicy     string
	PortMappings      []application.ApplicationPortMapping
	VolumeMappings    []application.ApplicationVolumeMapping
	Preset            *application.ServicePreset
}

type noSetupManager struct{}

func (noSetupManager) NeedsSetup() (bool, error) {
	return false, nil
}

func (noSetupManager) Setup(context.Context, bool, bool) error {
	return errors.New("setup service is not configured")
}

type noProxyService struct{}

func (noProxyService) GetProxyDetails(context.Context) (application.ProxyDetails, error) {
	return application.ProxyDetails{}, nil
}

func (noProxyService) StartProxy(context.Context) error {
	return errors.New("proxy action service is not configured")
}

func (noProxyService) StopProxy(context.Context) error {
	return errors.New("proxy action service is not configured")
}

func (noProxyService) RestartProxy(context.Context) error {
	return errors.New("proxy action service is not configured")
}

func (noProxyService) GetProxyFullLogs(context.Context) (string, error) {
	return "", errors.New("proxy log service is not configured")
}

type noApplicationService struct{}

func (noApplicationService) List(context.Context) ([]application.Application, error) {
	return nil, nil
}

func (noApplicationService) Create(context.Context, string, string) (application.Application, error) {
	return application.Application{}, errors.New("application service is not configured")
}

func (noApplicationService) RenameApplication(context.Context, int64, string) (application.Application, error) {
	return application.Application{}, errors.New("application service is not configured")
}

func (noApplicationService) Get(context.Context, int64) (application.Application, error) {
	return application.Application{}, application.ErrNotFound
}

func (noApplicationService) ListServices(context.Context, int64) ([]application.Service, error) {
	return nil, errors.New("application service is not configured")
}

func (noApplicationService) ListDomains(context.Context, int64) ([]application.Domain, error) {
	return nil, nil
}

func (noApplicationService) CreateDomain(context.Context, int64, string) (application.Domain, error) {
	return application.Domain{}, errors.New("application service is not configured")
}

func (noApplicationService) DeleteDomain(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) ListRoutings(context.Context, int64, int64) ([]application.Routing, error) {
	return nil, errors.New("application service is not configured")
}

func (noApplicationService) CreateRouting(context.Context, int64, int64, application.RoutingInput) (application.Routing, error) {
	return application.Routing{}, errors.New("application service is not configured")
}

func (noApplicationService) UpdateRouting(context.Context, int64, int64, int64, application.RoutingInput) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteRouting(context.Context, int64, int64, int64) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) ListRedlaunchDomains(context.Context) ([]application.RedlaunchDomain, error) {
	return nil, nil
}

func (noApplicationService) CreateRedlaunchDomain(context.Context, string) (application.RedlaunchDomain, error) {
	return application.RedlaunchDomain{}, errors.New("application service is not configured")
}

func (noApplicationService) DeleteRedlaunchDomain(context.Context, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) GetEnvironmentFiles(context.Context, int64) (application.EnvironmentFiles, error) {
	return application.EnvironmentFiles{}, nil
}

func (noApplicationService) GetEnvironmentSecretValue(context.Context, int64, string) (string, error) {
	return "", errors.New("application service is not configured")
}

func (noApplicationService) UpdateEnvironmentVariable(context.Context, int64, string, string, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) AddEnvironmentVariable(context.Context, int64, string, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteEnvironmentVariable(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) MoveEnvironmentVariableToSecrets(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) MoveEnvironmentSecretToVariables(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) UpdateEnvironmentSecret(context.Context, int64, string, string, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) AddEnvironmentSecret(context.Context, int64, string, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteEnvironmentSecret(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) StartService(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) StopService(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) RestartService(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) RunServiceOnce(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) RunServiceOnceWithParameters(context.Context, int64, string, application.OneOffRunParameters) (application.OneOffRunResult, error) {
	return application.OneOffRunResult{}, errors.New("application service is not configured")
}

func (noApplicationService) UpdatePostgreSQLCredentials(context.Context, int64, string, application.PostgreSQLCredentialsInput) (application.Service, error) {
	return application.Service{}, errors.New("application service is not configured")
}

func (noApplicationService) DeleteService(context.Context, int64, string) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteServiceWithProgress(context.Context, int64, string, func(stage, message string)) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteApplication(context.Context, int64) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) DeleteApplicationWithProgress(context.Context, int64, func(stage, message string)) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) CreatePostgreSQLService(context.Context, int64, application.PostgreSQLServiceInput) (application.Service, error) {
	return application.Service{}, errors.New("application service is not configured")
}

func (noApplicationService) ValidatePostgreSQLServiceInput(application.PostgreSQLServiceInput) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) CreateRedisService(context.Context, int64, application.RedisServiceInput) (application.Service, error) {
	return application.Service{}, errors.New("application service is not configured")
}

func (noApplicationService) ValidateRedisServiceInput(application.RedisServiceInput) error {
	return errors.New("application service is not configured")
}

func (noApplicationService) CreateApplicationService(context.Context, int64, application.ApplicationServiceInput) (application.Service, error) {
	return application.Service{}, errors.New("application service is not configured")
}

func (noApplicationService) ValidateApplicationServiceInput(application.ApplicationServiceInput) error {
	return errors.New("application service is not configured")
}

func (h *Handler) writeSetupPage(w http.ResponseWriter, r *http.Request, status int, data setupPageData, progress ...*setupProgressData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.Setup = &data
	if len(progress) > 0 {
		page.SetupProgress = progress[0]
	}
	h.writeTemplateStatus(w, "index.html", page, status)
}

func (h *Handler) writeApplicationPage(w http.ResponseWriter, r *http.Request, status int, data applicationPageData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.ApplicationsPage = &data
	h.writeTemplateStatus(w, "applications.html", page, status)
}

func (h *Handler) writeApplicationDetailsPage(w http.ResponseWriter, r *http.Request, status int, data applicationDetailsPageData, postgresProgress *postgresProgressData, redisProgress *redisProgressData, applicationProgress ...*applicationContainerProgressData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	data.Variables.CSRFToken = csrfToken
	data.Secrets.CSRFToken = csrfToken
	data.ProxyActive = data.ProxyActive || r.URL.Query().Get("tab") == "proxy"
	if data.ProxySettings == nil {
		if manager, ok := h.applicationDetails.(proxySettingsService); ok {
			policy, global, err := manager.GetProxySettings(r.Context(), data.Application.ID)
			data.ProxySettings = &proxySettingsPageData{ApplicationID: data.Application.ID, FormAction: "/applications/" + strconv.FormatInt(data.Application.ID, 10) + "/proxy-settings"}
			if err != nil {
				data.ProxySettings.Error = "Proxy settings could not be read. Refresh the page and try again."
				h.logger.Error("read application proxy settings", "application_id", data.Application.ID, "error", err)
			} else {
				data.ProxySettings.Categories = proxyPolicyCategories(policy, global)
			}
		}
	}
	if data.ProxySettings != nil {
		data.ProxySettings.CSRFToken = csrfToken
	}

	if data.ApplicationDeleteProgress != nil {
		if data.ApplicationDeleteProgress.DeleteURL == "" {
			data.ApplicationDeleteProgress.DeleteURL = "/applications/" + strconv.FormatInt(data.ApplicationDeleteProgress.ApplicationID, 10) + "/delete"
		}
		data.ApplicationDeleteProgress.CSRFToken = csrfToken
	}
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.ApplicationDetailsPage = &data
	page.PostgreSQLProgress = postgresProgress
	page.RedisProgress = redisProgress
	if len(applicationProgress) > 0 {
		page.ApplicationContainerProgress = applicationProgress[0]
	}
	page.ProxyActionToasts = h.proxyActionToastsForPage(r.URL.Query().Get("proxy_action_job"))
	page.ServiceDeleteProgress = data.ServiceDeleteProgress
	page.ApplicationDeleteProgress = data.ApplicationDeleteProgress
	page.ApplicationVersionProgress = data.VersionDeployProgress
	if h.serviceActionJobs != nil {
		closeURL := "/applications/" + strconv.FormatInt(data.Application.ID, 10)
		page.ServiceActionToasts = h.serviceActionToastsForPage(data.Application.ID, r.URL.Query().Get("service_action_job"), closeURL)
	}
	h.writeTemplateStatus(w, "application-details.html", page, status)
}

func (h *Handler) writeApplicationDeleteProgressPage(w http.ResponseWriter, r *http.Request, status int, progress *applicationDeleteProgressData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	if progress != nil {
		if progress.DeleteURL == "" {
			progress.DeleteURL = "/applications/" + strconv.FormatInt(progress.ApplicationID, 10) + "/delete"
		}
		progress.CSRFToken = csrfToken
	}
	page := h.shellPageData(r)
	page.CSRFToken = csrfToken
	page.ApplicationDeleteProgress = progress
	h.writeTemplateStatus(w, "application-details.html", page, status)
}

func (h *Handler) writeServiceDetailsPage(w http.ResponseWriter, r *http.Request, status int, data serviceDetailsPageData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.ServiceDetailsPage = &data
	page.BackupProgress = data.BackupProgress
	if h.serviceActionJobs != nil {
		closeURL := serviceDetailsPath(data.Application.ID, data.Details.Service.Name)
		page.ServiceActionToasts = h.serviceActionToastsForPage(data.Application.ID, r.URL.Query().Get("service_action_job"), closeURL)
	}
	h.writeTemplateStatus(w, "service-details.html", page, status)
}

func (h *Handler) writePostgreSQLServicePage(w http.ResponseWriter, r *http.Request, status int, data postgresqlServicePageData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.PostgreSQLServicePage = &data
	h.writeTemplateStatus(w, "postgresql-service.html", page, status)
}

func (h *Handler) writeRedisServicePage(w http.ResponseWriter, r *http.Request, status int, data redisServicePageData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.RedisServicePage = &data
	h.writeTemplateStatus(w, "redis-service.html", page, status)
}

func (h *Handler) writeApplicationContainerPage(w http.ResponseWriter, r *http.Request, status int, data applicationContainerPageData) {
	csrfToken := h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	ensureApplicationContainerFormRows(&data)
	data.CSRFToken = csrfToken
	page := h.shellPageData(r)
	page.ActivePage = "applications"
	page.ApplicationContainerPage = &data
	h.writeTemplateStatus(w, "application-container.html", page, status)
}

func ensureApplicationContainerFormRows(data *applicationContainerPageData) {
	if len(data.DependsOn) == 0 {
		data.DependsOn = []application.ApplicationServiceDependency{{
			Condition: application.ApplicationDependencyConditionStarted,
		}}
	}
	if data.RestartPolicy == "" {
		data.RestartPolicy = application.ApplicationRestartPolicyUnlessStopped
	}
	if len(data.PortMappings) == 0 {
		data.PortMappings = []application.ApplicationPortMapping{{Protocol: "tcp"}}
	}
	if len(data.VolumeMappings) == 0 {
		data.VolumeMappings = []application.ApplicationVolumeMapping{{Options: "rw"}}
	}
}

func newRedisServicePageData(item application.Application) redisServicePageData {
	return redisServicePageData{
		Application:  item,
		ServiceName:  "redis",
		RedisVersion: "7",
		Port:         "6379",
	}
}

func newApplicationContainerPageData(item application.Application) applicationContainerPageData {
	return applicationContainerPageData{
		Application:       item,
		ServiceName:       "app",
		ImageName:         defaultApplicationContainerImageName("app"),
		UseDockerRegistry: false,
		AutoStart:         false,
		DependsOn: []application.ApplicationServiceDependency{{
			Condition: application.ApplicationDependencyConditionStarted,
		}},
		RestartPolicy: application.ApplicationRestartPolicyUnlessStopped,
		PortMappings: []application.ApplicationPortMapping{{
			Protocol: "tcp",
		}},
		VolumeMappings: []application.ApplicationVolumeMapping{{
			Options: "rw",
		}},
	}
}

// applyServicePresetToContainerData prefills the container form from a
// catalog entry. The lookup already restricts values to the curated catalog,
// and the POST path re-validates every field before touching Compose files.
// Automatic startup stays off so a preset never starts a container the
// operator has not reviewed.
func applyServicePresetToContainerData(data *applicationContainerPageData, preset application.ServicePreset) {
	presetCopy := preset
	data.Preset = &presetCopy
	data.ServiceName = preset.DefaultServiceName
	data.ImageName = preset.Image
	data.UseDockerRegistry = preset.UseDockerRegistry
	data.AutoStart = false
	data.Entrypoint = preset.Entrypoint
	if preset.RestartPolicy != "" {
		data.RestartPolicy = preset.RestartPolicy
	}
	if len(preset.PortMappings) > 0 {
		mappings := make([]application.ApplicationPortMapping, len(preset.PortMappings))
		copy(mappings, preset.PortMappings)
		data.PortMappings = mappings
	}
	if len(preset.VolumeMappings) > 0 {
		mappings := make([]application.ApplicationVolumeMapping, len(preset.VolumeMappings))
		copy(mappings, preset.VolumeMappings)
		data.VolumeMappings = mappings
	}
}

func (h *Handler) setupProgress(r *http.Request) (*setupProgressData, bool) {
	jobID := r.URL.Query().Get("setup_job")
	if jobID == "" {
		return nil, true
	}
	job := h.setupJobs.get(jobID)
	if job == nil {
		return nil, false
	}
	progress := job.snapshot()
	return &progress, true
}

func discoverServerInfo() ServerInfo {
	hostname := discoverHostname()
	if hostname == "" {
		hostname = "Unavailable"
	}

	ipAddress := discoverIPAddress()
	if ipAddress == "" {
		ipAddress = "Unavailable"
	}

	return ServerInfo{
		Hostname:  hostname,
		IPAddress: ipAddress,
	}
}

// publicIPLookup fetches the host's public IP from the container egress
// address. It is a package variable so tests can stub the external call.
var publicIPLookup = fetchPublicIP

// containerized reports whether the process runs inside a container, where
// interface addresses and os.Hostname describe the container rather than the
// host. It is a variable so tests can control the branch without fixtures.
var containerized = isRunningInContainer

func discoverHostname() string {
	if override := strings.TrimSpace(os.Getenv("HOST_HOSTNAME")); override != "" {
		if isValidHostnameDisplay(override) {
			return override
		}
	}

	for _, candidate := range hostHostnameFileCandidates() {
		if hostname := readHostnameFile(candidate); hostname != "" {
			return hostname
		}
	}

	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	hostname = strings.TrimSpace(hostname)
	if hostname == "" || !isValidHostnameDisplay(hostname) {
		return ""
	}
	if containerized() && looksLikeContainerID(hostname) {
		return ""
	}
	return hostname
}

func hostHostnameFileCandidates() []string {
	candidates := make([]string, 0, 3)
	if root := strings.TrimSpace(os.Getenv("METRICS_FILESYSTEM_ROOT")); root != "" {
		if filepath.IsAbs(root) {
			candidates = append(candidates, filepath.Join(filepath.Clean(root), "etc", "hostname"))
		}
	}
	candidates = append(candidates,
		filepath.Join(string(filepath.Separator), "host", "root", "etc", "hostname"),
		filepath.Join(string(filepath.Separator), "host", "etc", "hostname"),
	)
	return candidates
}

func readHostnameFile(path string) string {
	contents, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	hostname := strings.TrimSpace(string(contents))
	if index := strings.IndexAny(hostname, "\r\n"); index >= 0 {
		hostname = strings.TrimSpace(hostname[:index])
	}
	if hostname == "" || !isValidHostnameDisplay(hostname) {
		return ""
	}
	if containerized() && looksLikeContainerID(hostname) {
		return ""
	}
	return hostname
}

func isValidHostnameDisplay(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 253 {
		return false
	}
	if strings.ContainsAny(value, " \t\n\r\f\v/\\:@[];,&|$`\"'<>|*?") {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func looksLikeContainerID(value string) bool {
	if len(value) != 12 && len(value) != 64 {
		return false
	}
	for _, character := range value {
		isHex := character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F'
		if !isHex {
			return false
		}
	}
	return true
}

func isRunningInContainer() bool {
	if _, err := os.Stat(filepath.Join(string(filepath.Separator), ".dockerenv")); err == nil {
		return true
	}
	return false
}

func discoverIPAddress() string {
	if override := strings.TrimSpace(os.Getenv("HOST_PUBLIC_IP")); override != "" {
		if parsed := net.ParseIP(override); parsed != nil {
			return parsed.String()
		}
	}

	if public := publicIPLookup(); public != "" {
		return public
	}

	if containerized() {
		return ""
	}

	return discoverInterfaceIPAddress()
}

func fetchPublicIP() string {
	return fetchPublicIPFrom(publicIPEndpoint)
}

var publicIPEndpoint = "https://api.ipify.org"

func fetchPublicIPFrom(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return ""
	}
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(endpoint)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 64))
	if err != nil {
		return ""
	}
	candidate := strings.TrimSpace(string(body))
	if parsed := net.ParseIP(candidate); parsed != nil {
		return parsed.String()
	}
	return ""
}

func discoverInterfaceIPAddress() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	var ipv4Addresses []string
	var ipv6Addresses []string
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}

		interfaceAddresses, err := networkInterface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range interfaceAddresses {
			ip := ipFromAddr(address)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			if ipv4 := ip.To4(); ipv4 != nil {
				ipv4Addresses = append(ipv4Addresses, ipv4.String())
			} else if ipv6 := ip.To16(); ipv6 != nil {
				ipv6Addresses = append(ipv6Addresses, ipv6.String())
			}
		}
	}

	if len(ipv4Addresses) > 0 {
		sort.Strings(ipv4Addresses)
		return ipv4Addresses[0]
	}

	if len(ipv6Addresses) > 0 {
		sort.Strings(ipv6Addresses)
		return ipv6Addresses[0]
	}

	return ""
}

func ipFromAddr(address net.Addr) net.IP {
	switch address := address.(type) {
	case *net.IPNet:
		return address.IP
	case *net.IPAddr:
		return address.IP
	default:
		return nil
	}
}
