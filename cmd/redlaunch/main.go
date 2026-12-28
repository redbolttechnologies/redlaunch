// Command redlaunch runs the Redlaunch web application.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"redlaunch/internal/application"
	redlaunchauth "redlaunch/internal/auth"
	"redlaunch/internal/compose"
	"redlaunch/internal/config"
	"redlaunch/internal/handler"
	"redlaunch/internal/mcp"
	"redlaunch/internal/metrics"
	"redlaunch/internal/service"
	"redlaunch/internal/store"
	"redlaunch/internal/systemd"
	"redlaunch/internal/users"
	"redlaunch/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := dispatch(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, redlaunchauth.ErrPasswordInvalid) {
			os.Exit(2)
		}
		if errors.Is(err, application.ErrEmailInvalid) || errors.Is(err, application.ErrEmailRequired) || errors.Is(err, application.ErrEmailTooLong) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

// dispatch routes CLI invocations. Unknown subcommands fail instead of
// starting the server: silently booting the full web application on a typo
// (or on a helper image that predates a subcommand) can leave duplicate
// Redlaunch servers running side by side.
func dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return run(ctx)
	}
	switch args[0] {
	case "mcp":
		return runMCP(ctx, args[1:], os.Stdin, os.Stdout)
	case "backup-run":
		return runBackup(ctx, args[1:])
	case "managed-backup-run":
		return runManagedBackup(ctx, args[1:])
	case "selfupdate-run":
		return runSelfUpdate(ctx, args[1:])
	case "apply-update":
		return runApplyUpdate(ctx, args[1:])
	case "update-state":
		return runUpdateState(ctx, args[1:])
	case "version":
		return runVersion(args[1:], os.Stdout)
	case "healthcheck":
		return runHealthcheck(ctx, args[1:])
	case "management-restart-run":
		return runManagementRestart(ctx, args[1:])
	case "auth-validate-password":
		return runValidatePassword(args[1:], os.Stdin)
	case "auth-create-user":
		return runLocalUser(ctx, args[1:], os.Stdin, false)
	case "auth-reset-password":
		return runLocalUser(ctx, args[1:], os.Stdin, true)
	case "auth-add-email", "add-authorized-email":
		return runAddAuthorizedEmail(ctx, args[1:])
	case "compose-project-name":
		return runComposeProjectName(args[1:], os.Stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runMCP(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("redlaunch mcp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	allowRun := flags.Bool("allow-run", false, "expose the one-off service run tool")
	allowManage := flags.Bool("allow-manage", false, "expose server-wide management mutations")
	if err := flags.Parse(args); err != nil {
		return errors.New("usage: redlaunch mcp [--allow-run] [--allow-manage]")
	}
	if flags.NArg() != 0 {
		return errors.New("mcp accepts no positional arguments")
	}
	server, err := mcp.NewWithManagement(os.Getenv("REDLAUNCH_URL"), os.Getenv("REDLAUNCH_RUN_TOKEN"), os.Getenv("REDLAUNCH_MANAGEMENT_TOKEN"), *allowRun, *allowManage)
	if err != nil {
		return err
	}
	// A signal must interrupt an idle stdin read as well as an API request.
	if input == os.Stdin {
		stop := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
		defer stop()
	}
	return server.Serve(ctx, input, output)
}

func runManagementRestart(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("management-restart-run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	directory := flags.String("directory", "", "installation directory")
	projectsRoot := flags.String("projects-root", "", "managed projects root")
	operationID := flags.String("operation-id", "", "restart operation ID")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: management-restart-run --directory PATH --projects-root PATH --operation-id ID")
	}
	if strings.TrimSpace(*directory) == "" || strings.TrimSpace(*projectsRoot) == "" || strings.TrimSpace(*operationID) == "" {
		return errors.New("management-restart-run requires directory, projects root, and operation ID")
	}
	updater, err := service.NewSelfUpdateServiceWithOptions(service.SelfUpdateOptions{
		Directory:    *directory,
		ProjectsRoot: *projectsRoot,
	})
	if err != nil {
		return err
	}
	return updater.RunManagementRestart(ctx, *operationID)
}

func runComposeProjectName(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("redlaunch compose-project-name", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	directory := flags.String("directory", "", "managed project directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*directory) == "" {
		return errors.New("compose project directory is required")
	}
	if flags.NArg() != 0 {
		return errors.New("compose-project-name accepts no positional arguments")
	}
	_, err := fmt.Fprintln(output, compose.ProjectName(*directory))
	return err
}

func run(ctx context.Context) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.MetricsScope == config.MetricsScopeVPS && cfg.MetricsProcRoot == "" && cfg.MetricsFilesystemRoot == "" {
		logger.Warn("METRICS_SCOPE=vps uses the default /proc and / paths without explicit host mounts; dashboard values describe this process's view unless METRICS_PROC_ROOT and METRICS_FILESYSTEM_ROOT point at host mounts (Docker) or the binary runs directly on the VPS")
	}
	if len(cfg.AuthSessionSecret) < 32 {
		return errors.New("AUTH_SESSION_SECRET must contain at least 32 bytes before starting Redlaunch")
	}

	database, err := store.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return fmt.Errorf("open application database: %w", err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			logger.Error("close application database", "error", err)
		}
	}()
	if err := checkAuthenticationReady(ctx, cfg, database); err != nil {
		return err
	}
	setupService, err := service.NewSetupService(cfg.ProjectsRoot, compose.CommandRunner{})
	if err != nil {
		return fmt.Errorf("create setup service: %w", err)
	}
	if err := setupService.Initialize(); err != nil {
		return fmt.Errorf("initialize application directories: %w", err)
	}

	applications, err := service.NewApplicationsWithOptions(database, cfg.ProjectsRoot, service.ApplicationsOptions{
		ManagementHTTPAddr: cfg.HTTPAddr,
	}, compose.CommandRunner{})
	if err != nil {
		return fmt.Errorf("create application service: %w", err)
	}
	systemdManager, err := systemd.NewManagerWithScope(cfg.SystemdUnitDirectory, cfg.SystemdBinary, cfg.SystemdScope)
	if err != nil {
		return fmt.Errorf("create systemd manager: %w", err)
	}
	if _, err := exec.LookPath(cfg.SystemdBinary); err != nil {
		logger.Warn("systemd controller not found; scheduled backups will be unavailable until SYSTEMD_BINARY and the host systemd mounts are configured", "systemd_binary", cfg.SystemdBinary, "error", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve Redlaunch executable: %w", err)
	}
	executablePrefix := []string(nil)
	if cfg.BackupContainerName != "" {
		executablePrefix = []string{cfg.BackupDockerBinary, "exec", cfg.BackupContainerName}
	}
	backupManager, err := service.NewBackupService(database, service.BackupConfig{
		ProjectsRoot:     cfg.ProjectsRoot,
		BackupRoot:       cfg.BackupRoot,
		DatabasePath:     cfg.DatabasePath,
		Executable:       executable,
		ExecutablePrefix: executablePrefix,
		Runner:           compose.CommandRunner{},
		Scheduler:        systemdManager,
	})
	if err != nil {
		return fmt.Errorf("create backup service: %w", err)
	}
	applications.SetApplicationDeletionDependencies(backupManager)

	managedDatabases, err := service.NewManagedDatabases(database, service.ManagedDatabaseConfig{
		ProjectsRoot:     cfg.ProjectsRoot,
		BackupRoot:       cfg.BackupRoot,
		DatabasePath:     cfg.DatabasePath,
		Executable:       executable,
		ExecutablePrefix: executablePrefix,
		Runner:           compose.CommandRunner{},
		Scheduler:        systemdManager,
	})
	if err != nil {
		return fmt.Errorf("create managed databases service: %w", err)
	}

	registry, err := service.NewRegistryService(service.RegistryContainerName, compose.CommandRunner{})
	if err != nil {
		return fmt.Errorf("create registry service: %w", err)
	}
	registry.SetRetentionStore(database)
	stateDir, err := filepath.Abs(filepath.Join(cfg.ProjectsRoot, "core", "registry", ".maintenance"))
	if err != nil {
		return fmt.Errorf("resolve registry maintenance state directory: %w", err)
	}
	if err := registry.SetMaintenanceStateDir(stateDir); err != nil {
		return fmt.Errorf("configure registry maintenance state: %w", err)
	}
	applications.SetVersionRegistryOperations(registry, registry, registry)
	applications.SetRegistryMaintenance(registry)

	serverSSHKeys, err := service.NewServerSSHKeyService(
		cfg.ProjectsRoot,
		database,
		applications,
		service.CommandSSHKeyGenerator{},
	)
	if err != nil {
		return fmt.Errorf("create SSH key service: %w", err)
	}
	logger.Info("SSH keys managed", "username", serverSSHKeys.Username(), "authorized_keys", serverSSHKeys.AuthorizedKeysPath())

	apiTokens, err := service.NewAPITokenService(database, applications)
	if err != nil {
		return fmt.Errorf("create API token service: %w", err)
	}

	oauthServer, err := service.NewOAuthService(database, applications)
	if err != nil {
		return fmt.Errorf("create OAuth service: %w", err)
	}

	managementUpdater, err := service.NewSelfUpdateServiceWithOptions(service.SelfUpdateOptions{
		ProjectsRoot: cfg.ProjectsRoot,
		Directory:    cfg.RedlaunchDir,
		UpdaterImage: cfg.RedlaunchImage,
	})
	if err != nil {
		return fmt.Errorf("create self-update service: %w", err)
	}
	releaseUpdater, err := service.NewUpdateService(service.UpdateOptions{
		ProjectsRoot:     cfg.ProjectsRoot,
		Directory:        cfg.RedlaunchDir,
		RuntimeImage:     cfg.RedlaunchImage,
		ManagerContainer: cfg.RedlaunchContainerName,
		DeferMutations:   true,
	})
	if err != nil {
		return fmt.Errorf("create release updater: %w", err)
	}
	managementUpdater.SetMutationGate(releaseUpdater.WaitForStartup)
	dashboard := service.NewDashboardService(compose.NewDashboardClient(), cfg.ProjectsRoot, database)
	dashboard.SetMutationGate(releaseUpdater.WaitForStartup)
	authentication, err := redlaunchauth.New(redlaunchauth.Config{
		ClientID:      cfg.GoogleClientID,
		ClientSecret:  cfg.GoogleClientSecret,
		RedirectURL:   cfg.GoogleRedirectURL,
		SessionSecret: cfg.AuthSessionSecret,
		CookieSecure:  cfg.AuthCookieSecure || cfg.ManagementAccessMode == config.AccessModeManagedHTTPS,
	}, database)
	if err != nil {
		return fmt.Errorf("create authentication service: %w", err)
	}

	users, err := users.New(database)
	if err != nil {
		return err
	}
	dependencies := handler.Dependencies{
		Users:            users,
		Setup:            setupService,
		Applications:     applications,
		Backups:          backupManager,
		ManagedDatabases: managedDatabases,
		ServerSSHKeys:    serverSSHKeys,
		APITokens:        apiTokens,
		OAuth:            oauthServer,
		Registry:         registry,
		DashboardDocker:  dashboard,
		SelfUpdate:       releaseUpdater,
		ManagementAccess: managementUpdater,
		Metrics: metrics.NewWithConfig(metrics.Config{
			Scope:          cfg.MetricsScope,
			ProcRoot:       cfg.MetricsProcRoot,
			FilesystemRoot: cfg.MetricsFilesystemRoot,
		}),
		Authentication: authentication,
		Security: handler.SecurityConfig{
			AccessMode:   cfg.ManagementAccessMode,
			CookieSecure: cfg.AuthCookieSecure,
		},
	}
	web, err := handler.NewWithDependencies(logger, dependencies)
	if err != nil {
		return fmt.Errorf("create web handler: %w", err)
	}
	defer func() {
		jobsCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if err := web.Shutdown(jobsCtx); err != nil {
			logger.Error("shutdown background jobs", "error", err)
		}
	}()

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           web.Routes(),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	recoveryCtx, cancelRecovery := context.WithTimeout(ctx, 2*time.Minute)
	if err := registry.RecoverRegistryMaintenance(recoveryCtx); err != nil {
		logger.Error("recover registry maintenance", "error", err)
	}
	cancelRecovery()

	maintenanceCtx, cancelMaintenance := context.WithCancel(ctx)
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		applications.RunRegistryMaintenanceWorker(maintenanceCtx, registry, logger)
	}()
	defer func() { cancelMaintenance(); <-maintenanceDone }()

	// Start serving first so startup reconciliation can probe the local
	// readiness endpoint. Installation mutations stay blocked behind the
	// updater admission gate until reconciliation finishes.
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", cfg.HTTPAddr)
		serverErr <- server.ListenAndServe()
	}()
	// Allow the replacement manager's two-minute readiness probe plus startup
	// and storage latency before abandoning startup reconciliation.
	reconcileCtx, cancelReconcile := context.WithTimeout(ctx, 3*time.Minute)
	if err := managementUpdater.ReconcileManagementRestart(reconcileCtx); err != nil && !errors.Is(err, application.ErrUpdateUncertain) {
		logger.Warn("reconcile Redlaunch management restart", "error", err)
	}
	if err := releaseUpdater.ReconcileUpdateState(reconcileCtx); err != nil && !errors.Is(err, application.ErrUpdateUncertain) {
		logger.Warn("reconcile Redlaunch update state", "error", err)
	}
	cancelReconcile()

	select {
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		serverShutdownCtx, cancelServerShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		serverShutdownErr := server.Shutdown(serverShutdownCtx)
		cancelServerShutdown()
		jobsShutdownCtx, cancelJobsShutdown := context.WithTimeout(context.Background(), 35*time.Second)
		jobsShutdownErr := web.Shutdown(jobsShutdownCtx)
		cancelJobsShutdown()
		if serverShutdownErr != nil || jobsShutdownErr != nil {
			var shutdownErr error
			if serverShutdownErr != nil {
				shutdownErr = fmt.Errorf("shutdown HTTP server: %w", serverShutdownErr)
			}
			if jobsShutdownErr != nil {
				shutdownErr = errors.Join(shutdownErr, fmt.Errorf("shutdown background jobs: %w", jobsShutdownErr))
			}
			return shutdownErr
		}
		return nil
	}
}

func runAddAuthorizedEmail(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	flags := flag.NewFlagSet("redlaunch auth-add-email", flag.ContinueOnError)
	email := flags.String("email", "", "Google email address to authorize")
	databasePath := flags.String("db-path", cfg.DatabasePath, "SQLite database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*email) == "" && flags.NArg() == 1 {
		*email = flags.Arg(0)
	}
	normalizedEmail, err := application.ValidateEmail(*email)
	if err != nil {
		return fmt.Errorf("authorize email: %w", err)
	}
	database, err := store.Open(ctx, *databasePath)
	if err != nil {
		return fmt.Errorf("open application database: %w", err)
	}
	defer database.Close()
	if err := database.AddAuthorizedEmail(ctx, normalizedEmail); err != nil {
		if errors.Is(err, application.ErrAuthorizedEmailAlreadyExists) {
			fmt.Printf("Authorized email already exists: %s\n", normalizedEmail)
			return nil
		}
		return err
	}
	fmt.Printf("Authorized email added: %s\n", normalizedEmail)
	return nil
}

func runBackup(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	flags := flag.NewFlagSet("redlaunch backup-run", flag.ContinueOnError)
	applicationID := flags.Int64("application-id", 0, "managed application ID")
	serviceID := flags.Int64("service-id", 0, "managed service ID")
	databasePath := flags.String("db-path", cfg.DatabasePath, "SQLite database path")
	projectsRoot := flags.String("projects-root", cfg.ProjectsRoot, "managed projects root")
	backupRoot := flags.String("backup-root", cfg.BackupRoot, "managed backup root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *applicationID < 1 || *serviceID < 1 {
		return errors.New("application-id and service-id must be positive")
	}
	database, err := store.Open(ctx, *databasePath)
	if err != nil {
		return fmt.Errorf("open application database: %w", err)
	}
	defer database.Close()
	backups, err := service.NewBackupService(database, service.BackupConfig{
		ProjectsRoot: *projectsRoot,
		BackupRoot:   *backupRoot,
		DatabasePath: *databasePath,
		Runner:       compose.CommandRunner{},
	})
	if err != nil {
		return fmt.Errorf("create backup service: %w", err)
	}
	if _, err := backups.RunScheduledBackup(ctx, *applicationID, *serviceID); err != nil {
		return err
	}
	return nil
}

func runManagedBackup(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	flags := flag.NewFlagSet("redlaunch managed-backup-run", flag.ContinueOnError)
	databaseID := flags.Int64("database-id", 0, "managed database ID")
	databasePath := flags.String("db-path", cfg.DatabasePath, "SQLite database path")
	projectsRoot := flags.String("projects-root", cfg.ProjectsRoot, "managed projects root")
	backupRoot := flags.String("backup-root", cfg.BackupRoot, "managed backup root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *databaseID < 1 {
		return errors.New("database-id must be positive")
	}
	database, err := store.Open(ctx, *databasePath)
	if err != nil {
		return fmt.Errorf("open application database: %w", err)
	}
	defer database.Close()
	managed, err := service.NewManagedDatabases(database, service.ManagedDatabaseConfig{
		ProjectsRoot: *projectsRoot,
		BackupRoot:   *backupRoot,
		DatabasePath: *databasePath,
		Runner:       compose.CommandRunner{},
	})
	if err != nil {
		return fmt.Errorf("create managed databases service: %w", err)
	}
	if _, err := managed.RunScheduledBackup(ctx, *databaseID); err != nil {
		return err
	}
	return nil
}

func runVersion(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("redlaunch version", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := flags.Bool("json", false, "write build metadata as JSON")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: redlaunch version [--json]")
	}
	if *jsonOutput {
		return version.WriteJSON(output)
	}
	return version.WriteText(output)
}

func runHealthcheck(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("redlaunch healthcheck", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	endpoint := flags.String("url", "http://127.0.0.1:8080/healthz", "health endpoint URL")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: redlaunch healthcheck [--url URL]")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, *endpoint, nil)
	if err != nil {
		return errors.New("healthcheck URL is invalid")
	}
	request.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("healthcheck request failed")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New("healthcheck returned an unsuccessful status")
	}
	_, err = io.Copy(os.Stdout, io.LimitReader(response.Body, 64*1024))
	return err
}

func runApplyUpdate(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("redlaunch apply-update", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	operationID := flags.String("operation-id", "", "update operation ID")
	statePath := flags.String("state", "", "update state path")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("usage: redlaunch apply-update --operation-id ID [--state PATH]")
	}
	if strings.TrimSpace(*operationID) == "" {
		return errors.New("update operation ID is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	updater, err := service.NewUpdateService(service.UpdateOptions{
		ProjectsRoot:     cfg.ProjectsRoot,
		Directory:        cfg.RedlaunchDir,
		RuntimeImage:     cfg.RedlaunchImage,
		ManagerContainer: cfg.RedlaunchContainerName,
	})
	if err != nil {
		return fmt.Errorf("create release updater: %w", err)
	}
	applyCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	return updater.RunApplyUpdate(applyCtx, service.ApplyUpdateOptions{
		OperationID: *operationID,
		StatePath:   *statePath,
	})
}

func runUpdateState(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "clear" {
		return errors.New("usage: redlaunch update-state clear --operation ID --confirm")
	}
	flags := flag.NewFlagSet("redlaunch update-state clear", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	operationID := flags.String("operation", "", "update operation ID")
	confirm := flags.Bool("confirm", false, "confirm that the installation was inspected")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return errors.New("usage: redlaunch update-state clear --operation ID --confirm")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	updater, err := service.NewUpdateService(service.UpdateOptions{
		ProjectsRoot:     cfg.ProjectsRoot,
		Directory:        cfg.RedlaunchDir,
		RuntimeImage:     cfg.RedlaunchImage,
		ManagerContainer: cfg.RedlaunchContainerName,
	})
	if err != nil {
		return fmt.Errorf("create release updater: %w", err)
	}
	return updater.ClearUpdateState(ctx, *operationID, *confirm)
}

// runSelfUpdate executes the synchronous Redlaunch update (git pull followed
// by `docker compose up -d --build`) for the given checkout. It is an
// operator command for host shells and scripts; the Settings update action
// instead queues a detached helper through the service layer.
func runSelfUpdate(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("redlaunch selfupdate-run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	directory := flags.String("directory", "", "Redlaunch checkout directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*directory) == "" {
		return errors.New("selfupdate directory is required")
	}
	if flags.NArg() != 0 {
		return errors.New("selfupdate-run accepts no positional arguments")
	}
	updater, err := service.NewSelfUpdateService(*directory, "", "")
	if err != nil {
		return err
	}
	if err := updater.Update(ctx); err != nil {
		return err
	}
	return nil
}
