package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"redlaunch/internal/application"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	database, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestStorePersistsStatePrivately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "panel.db")
	database := open(t, path)
	if err := database.SetComponentState(t.Context(), "caddy", "installing"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetComponentState(t.Context(), "caddy", "installed"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetPanelDomain(t.Context(), "panel.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database = open(t, path)
	if state, err := database.ComponentState(t.Context(), "caddy"); err != nil || state != "installed" {
		t.Fatalf("state = %q, %v", state, err)
	}
	if state, err := database.ComponentState(t.Context(), "postgres"); err != nil || state != "" {
		t.Fatalf("unknown component state = %q, %v", state, err)
	}
	if name, err := database.PanelDomain(t.Context()); err != nil || name != "panel.example.com" {
		t.Fatalf("domain = %q, %v", name, err)
	}
	if err := database.SetPanelDomain(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if name, err := database.PanelDomain(t.Context()); err != nil || name != "" {
		t.Fatalf("removed domain = %q, %v", name, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("database mode = %v, %v", info.Mode(), err)
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	database := open(t, path)
	if _, err := database.db.Exec(`PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}
	_ = database.Close()
	if _, err := Open(t.Context(), path); err == nil {
		t.Fatal("a newer schema was accepted")
	}
}

func TestUsers(t *testing.T) {
	database := open(t, filepath.Join(t.TempDir(), "panel.db"))
	first, err := database.CreateUser(t.Context(), "Admin@Example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(t.Context(), "admin@example.com", "hash"); !errors.Is(err, application.ErrUserExists) {
		t.Fatalf("duplicate error = %v", err)
	}
	if err := database.DeleteUser(t.Context(), first.ID); !errors.Is(err, application.ErrLastUser) {
		t.Fatalf("last user error = %v", err)
	}
	if err := database.ChangeUserPassword(t.Context(), first.ID, "new"); err != nil {
		t.Fatal(err)
	}
	user, err := database.GetLocalUser(t.Context(), "ADMIN@example.com")
	if err != nil || user.PasswordHash != "new" || user.CredentialVersion != 2 {
		t.Fatalf("user = %+v, %v", user, err)
	}
	if ok, err := database.IsAuthorizedEmail(t.Context(), "stranger@example.com"); err != nil || ok {
		t.Fatalf("stranger authorized = %t, %v", ok, err)
	}
	if _, err := database.CreateUser(t.Context(), "second@example.com", "hash"); err != nil {
		t.Fatal(err)
	}
	if err := database.DeleteUser(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	if err := database.DeleteUser(t.Context(), first.ID); !errors.Is(err, application.ErrUserNotFound) {
		t.Fatalf("missing user error = %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	directory := t.TempDir()
	database := open(t, filepath.Join(directory, "panel.db"))
	if err := database.SetPanelDomain(t.Context(), "panel.example.com"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "snapshot.db")
	if err := database.Snapshot(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if err := database.Snapshot(t.Context(), path); err == nil {
		t.Fatal("an existing snapshot was overwritten")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %v, %v", info.Mode(), err)
	}
	if name, err := open(t, path).PanelDomain(t.Context()); err != nil || name != "panel.example.com" {
		t.Fatalf("domain = %q, %v", name, err)
	}
}

func TestRuntimeLines(t *testing.T) {
	database := open(t, filepath.Join(t.TempDir(), "panel.db"))
	for _, line := range []string{"1.26", "1.27"} {
		if err := database.SaveRuntimeLine(t.Context(), RuntimeLine{Runtime: "go", Line: line, Version: line + ".1", Source: "x"}); err != nil {
			t.Fatal(err)
		}
		if err := database.SetDefaultRuntime(t.Context(), "go", line); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.SaveRuntimeLine(t.Context(), RuntimeLine{Runtime: "go", Line: "1.27", Version: "1.27.2", PreviousVersion: "1.27.1"}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetDefaultRuntime(t.Context(), "go", "1.99"); err == nil {
		t.Fatal("a missing version became the default")
	}
	lines, err := database.RuntimeLines(t.Context())
	if err != nil || len(lines) != 2 || lines[0].Default || !lines[1].Default || lines[1].Version != "1.27.2" || lines[1].PreviousVersion != "1.27.1" || lines[1].ChangedAt.IsZero() {
		t.Fatalf("lines = %+v, %v", lines, err)
	}
}

func TestApplications(t *testing.T) {
	database := open(t, filepath.Join(t.TempDir(), "panel.db"))
	if err := database.SaveRuntimeLine(t.Context(), RuntimeLine{Runtime: "go", Line: "1.27", Version: "1.27.1"}); err != nil {
		t.Fatal(err)
	}
	created, err := database.CreateApplication(t.Context(), Application{Name: "shop", Type: "service", Command: "x", Runtime: "go", Line: "1.27", Port: 20000})
	if err != nil || created.ID == 0 || created.CreatedAt.IsZero() {
		t.Fatalf("created = %+v, %v", created, err)
	}
	if _, err := database.CreateApplication(t.Context(), Application{Name: "shop", Type: "service", Port: 20001}); !errors.Is(err, ErrApplicationExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, invalid := range []Application{{Name: "a", Type: "service", Port: 20000}, {Name: "a", Type: "other", Port: 20001}, {Name: "a", Type: "service", Port: 20001, Runtime: "go", Line: "1.99"}} {
		if _, err := database.CreateApplication(t.Context(), invalid); err == nil {
			t.Errorf("%+v was accepted", invalid)
		}
	}
	if names, err := database.RuntimeApplications(t.Context(), "go", "1.27"); err != nil || len(names) != 1 || names[0] != "shop" {
		t.Fatalf("users = %q, %v", names, err)
	}
	if err := database.DeleteRuntimeLine(t.Context(), "go", "1.27"); err == nil {
		t.Fatal("a runtime in use was deleted")
	}
	created.Command, created.Runtime, created.Line = "y", "", ""
	if err := database.UpdateApplication(t.Context(), created); err != nil {
		t.Fatal(err)
	}
	if updated, err := database.Application(t.Context(), "shop"); err != nil || updated.Command != "y" || updated.Runtime != "" || updated.ChangedAt.Before(created.ChangedAt) {
		t.Fatalf("updated = %+v, %v", updated, err)
	}
	if err := database.DeleteApplication(t.Context(), created.ID); err != nil {
		t.Fatal(err)
	}
	if err := database.TouchApplication(t.Context(), created.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("missing application: %v", err)
	}
}
