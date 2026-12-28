// Command redlaunch-native runs the Redlaunch Native control panel.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"redlaunch/internal/apitokens"
	"redlaunch/internal/application"
	"redlaunch/internal/auth"
	"redlaunch/internal/github"
	"redlaunch/internal/metrics"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/databases"
	"redlaunch/internal/native/install"
	"redlaunch/internal/native/proxy"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
	"redlaunch/internal/native/system"
	"redlaunch/internal/native/update"
	"redlaunch/internal/native/web"
	"redlaunch/internal/users"
	"redlaunch/internal/version"
)

const (
	defaultStateDirectory = "/var/lib/redlaunch-native"
	defaultAddress        = "127.0.0.1:8080"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "redlaunch-native:", err)
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	command := "serve"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	switch command {
	case "serve":
		return serve(ctx, args)
	case "version":
		info := version.Current()
		_, err := fmt.Fprintf(output, "redlaunch-native %s (commit %s, built %s)\n", info.Version, info.Commit, info.BuildDate)
		return err
	case "user-create":
		return saveUser(ctx, args, input, false)
	case "user-reset-password":
		return saveUser(ctx, args, input, true)
	case "has-users":
		return hasUsers(ctx, output)
	case "check-server":
		return install.Host{Runner: system.Commands{}}.Check(ctx)
	case "write-units":
		return install.Host{Runner: system.Commands{}}.WriteUnits(ctx)
	case "apply-update":
		return applyUpdate(ctx)
	case databases.BackupCommand:
		return runBackup(ctx, args)
	case apps.ProbeCommand:
		apps.ProbeSandbox(func(option string) { fmt.Fprintln(output, option) })
		return nil
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func stateDirectory() string {
	if directory := strings.TrimSpace(os.Getenv("REDLAUNCH_NATIVE_STATE_DIR")); directory != "" {
		return directory
	}
	return defaultStateDirectory
}

func openStore(ctx context.Context) (*store.Store, error) {
	return store.Open(ctx, filepath.Join(stateDirectory(), "panel.db"))
}

func serve(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return errors.New("serve accepts no arguments")
	}
	address, err := listenAddress()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	database, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer database.Close()
	secret, err := sessionSecret(filepath.Join(stateDirectory(), "session.key"))
	if err != nil {
		return err
	}
	redirectURL := os.Getenv("GOOGLE_REDIRECT_URL")
	if redirectURL == "" {
		redirectURL = "http://" + address + "/auth/google/callback"
	}
	authentication, err := auth.New(auth.Config{
		ClientID:      os.Getenv("GOOGLE_CLIENT_ID"),
		ClientSecret:  os.Getenv("GOOGLE_CLIENT_SECRET"),
		RedirectURL:   redirectURL,
		SessionSecret: secret,
	}, database)
	if err != nil {
		return fmt.Errorf("create authentication service: %w", err)
	}
	proxyService, err := proxy.New(proxy.Config{Store: database, Runner: system.Commands{}, PanelAddress: address})
	if err != nil {
		return err
	}
	accounts, err := users.New(database)
	if err != nil {
		return err
	}
	updater, err := update.New(update.Config{
		Releases: github.NewClient(), Runner: system.Commands{}, StateDirectory: stateDirectory(),
		Version: version.Current().Version, Architecture: runtime.GOARCH,
	})
	if err != nil {
		return err
	}
	runtimeService, err := runtimes.New(ctx, database, system.Commands{}, runtime.GOARCH)
	if err != nil {
		return err
	}
	if err := runtimeService.Recover(ctx); err != nil {
		// The panel must stay usable when leftovers cannot be removed.
		logger.Error("clean up runtimes", "error", err)
	}
	applications, err := apps.New(apps.Config{Store: database, Runner: system.Commands{}, Proxy: proxyService})
	if err != nil {
		return err
	}
	tokens, err := apitokens.New(database, store.TokenApplications{Store: database})
	if err != nil {
		return err
	}
	connections, err := web.NewConnections(database)
	if err != nil {
		return err
	}
	databaseService, err := newDatabases(ctx, database)
	if err != nil {
		return err
	}
	handler, err := web.New(web.Config{
		Authentication: authentication,
		Proxy:          proxyService,
		Metrics:        metrics.NewWithConfig(metrics.Config{Scope: metrics.ScopeVPS, CgroupRoot: "/sys/fs/cgroup"}),
		Users:          accounts,
		Updater:        updater,
		Runtimes:       runtimeService,
		Applications:   applications,
		Tokens:         tokens,
		Connections:    connections,
		Databases:      databaseService,
		PanelAddress:   address,
		Logger:         logger,
	})
	if err != nil {
		return err
	}
	routes, err := handler.Routes()
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           routes,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       10 * time.Second,
		// Applying a proxy change may take up to a minute.
		WriteTimeout:   90 * time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	logger.Info("server listening", "addr", address, "version", version.Current().Version)
	if err := system.NotifyReady(); err != nil {
		return err
	}
	go func() {
		if err := proxyService.Recover(ctx); err != nil && ctx.Err() == nil {
			logger.Error("check the proxy configuration", "error", err)
		}
		if err := applications.Recover(ctx); err != nil && ctx.Err() == nil {
			logger.Error("check applications", "error", err)
		}
		if err := databaseService.Recover(ctx); err != nil && ctx.Err() == nil {
			logger.Error("check backup schedules", "error", err)
		}
	}()
	go runtimeService.CheckDaily(ctx, func(err error) { logger.Warn("check runtime releases", "error", err) })
	go databaseService.CheckDaily(ctx, func(err error) { logger.Warn("check database versions", "error", err) })
	select {
	case err := <-failed:
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)
	// Interrupting the package manager can leave the server half configured.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelWait()
	return errors.Join(shutdownErr, proxyService.Wait(waitCtx), runtimeService.Wait(waitCtx), databaseService.Wait(waitCtx))
}

func newDatabases(ctx context.Context, database *store.Store) (*databases.Service, error) {
	return databases.New(ctx, databases.Config{Store: database, Runner: system.Commands{}, Architecture: runtime.GOARCH, StateDirectory: stateDirectory()})
}

// runBackup makes a scheduled backup. A systemd timer starts it in a process of
// its own, so backups do not depend on the panel.
func runBackup(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet(databases.BackupCommand, flag.ContinueOnError)
	id := flags.Int64("database", 0, "database ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *id < 1 {
		return errors.New("use --database ID")
	}
	database, err := openStore(ctx)
	if err != nil {
		return err
	}
	service, err := newDatabases(ctx, database)
	if err != nil {
		return errors.Join(err, database.Close())
	}
	return errors.Join(service.RunScheduled(ctx, *id), database.Close())
}

func listenAddress() (string, error) {
	address := os.Getenv("REDLAUNCH_NATIVE_ADDR")
	if address == "" {
		address = defaultAddress
	}
	return address, requireLoopback(address)
}

// applyUpdate runs in the update unit after the panel prepared a new version.
func applyUpdate(ctx context.Context) error {
	address, err := listenAddress()
	if err != nil {
		return err
	}
	updater, err := update.New(update.Config{
		Runner:         system.Commands{},
		StateDirectory: stateDirectory(),
		Snapshot: func(ctx context.Context, destination string) error {
			database, err := openStore(ctx)
			if err != nil {
				return err
			}
			return errors.Join(database.Snapshot(ctx, destination), database.Close())
		},
		Healthy: func(ctx context.Context) error {
			return waitHealthy(ctx, "http://"+address+"/healthz", time.Second, 30*time.Second)
		},
	})
	if err != nil {
		return err
	}
	return updater.Apply(ctx)
}

// waitHealthy requires several consecutive answers, so a panel that starts and
// then crashes is not accepted.
func waitHealthy(ctx context.Context, url string, interval, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second}
	for successes := 0; successes < 5; {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		successes++
		response, err := client.Do(request)
		if err != nil {
			successes = 0
		} else {
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				successes = 0
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("the panel did not answer reliably")
		case <-time.After(interval):
		}
	}
	return nil
}

// requireLoopback keeps the root-equivalent panel off public interfaces.
func requireLoopback(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid listen address %q", address)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q must use a loopback IP address", address)
	}
	return nil
}

// sessionSecret reads the session signing key, creating it on first start.
func sessionSecret(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err == nil {
		if secret := strings.TrimSpace(string(contents)); len(secret) >= 32 {
			return secret, nil
		}
		return "", fmt.Errorf("session key %s is too short", path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read session key: %w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(random)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("create session key: %w", err)
	}
	_, writeErr := file.WriteString(secret + "\n")
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return "", errors.Join(fmt.Errorf("write session key: %w", err), os.Remove(path))
	}
	return secret, nil
}

// hasUsers tells the installer whether an existing panel database is usable.
func hasUsers(ctx context.Context, output io.Writer) error {
	database, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer database.Close()
	accounts, err := database.ListUsers(ctx)
	if err != nil {
		return err
	}
	answer := "no"
	if len(accounts) > 0 {
		answer = "yes"
	}
	_, err = fmt.Fprintln(output, answer)
	return err
}

// saveUser reads the password from standard input, never from an argument that
// other local users could see in the process list.
func saveUser(ctx context.Context, args []string, input io.Reader, reset bool) error {
	flags := flag.NewFlagSet("user", flag.ContinueOnError)
	email := flags.String("email", "", "user email address")
	passwordStdin := flags.Bool("password-stdin", false, "read the password from standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !*passwordStdin {
		return errors.New("use --email ADDRESS --password-stdin")
	}
	address, err := application.ValidateEmail(*email)
	if err != nil {
		return err
	}
	contents, err := io.ReadAll(io.LimitReader(input, 1024))
	if err != nil {
		return errors.New("could not read the password")
	}
	password := strings.TrimSuffix(string(contents), "\n")
	database, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer database.Close()
	accounts, err := users.New(database)
	if err != nil {
		return err
	}
	if !reset {
		return accounts.Create(ctx, address, password)
	}
	user, err := database.GetLocalUser(ctx, address)
	if err != nil {
		return err
	}
	return accounts.ChangePassword(ctx, user.ID, password)
}
