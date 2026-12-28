package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"redlaunch/internal/application"
)

func TestDatabasesUsersAndGrants(t *testing.T) {
	database, ctx := open(t, filepath.Join(t.TempDir(), "panel.db")), t.Context()
	for _, provider := range []string{"postgres", "mariadb"} {
		if err := database.SaveDatabaseEngine(ctx, DatabaseEngine{Provider: provider, Major: "1", State: EngineInstalled}); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.SaveDatabaseEngine(ctx, DatabaseEngine{Provider: "mysql", Major: "8.4", State: EngineInstalling}); err == nil {
		t.Fatal("MariaDB and MySQL were both saved")
	}
	shop, err := database.CreateDatabase(ctx, application.ManagedDatabase{Name: "shop", Owner: "shop", Provider: "postgres"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateDatabase(ctx, application.ManagedDatabase{Name: "other", Owner: "missing", Provider: "postgres"}, false); err == nil {
		t.Fatal("a database without an owner was saved")
	}
	if _, err := database.CreateDatabase(ctx, application.ManagedDatabase{Name: "blog", Owner: "blog", Provider: "mariadb"}, true); err != nil {
		t.Fatal(err)
	}
	if err := database.CreateDatabaseUser(ctx, "reports", "postgres", []string{"shop"}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetDatabaseGrants(ctx, "reports", []string{"blog"}); !errors.Is(err, application.ErrManagedDatabaseNotFound) {
		t.Fatalf("access across engines: %v", err)
	}
	users, err := database.DatabaseUsers(ctx)
	if err != nil || len(users) != 3 || users[1].User.Username != "reports" || !reflect.DeepEqual(users[1].Databases, []string{"shop"}) || users[2].Databases != nil {
		t.Fatalf("users = %+v, %v", users, err)
	}

	if err := database.DeleteDatabaseUser(ctx, "shop"); !errors.Is(err, application.ErrManagedDatabaseUserOwnsDatabase) {
		t.Fatalf("delete an owner: %v", err)
	}
	if err := database.DeleteDatabaseEngine(ctx, "postgres"); err == nil {
		t.Fatal("an engine with databases was deleted")
	}

	at := time.Now().UTC()
	if err := database.SaveBackupResult(ctx, shop.ID, at, "failed", 0); err != nil {
		t.Fatal(err)
	}
	if err := database.SaveBackupSchedule(ctx, application.BackupSchedule{ServiceID: shop.ID, Enabled: true, ScheduleType: "weekly", Hour: 4, Weekday: "monday", RetentionDays: 30}); err != nil {
		t.Fatal(err)
	}
	schedules, err := database.BackupSchedules(ctx)
	if schedule := schedules[shop.ID]; err != nil || !schedule.Enabled || schedule.Weekday != "monday" || schedule.LastBackupStatus != "failed" || !schedule.LastBackupAt.Equal(at) {
		t.Fatalf("schedule = %+v, %v", schedule, err)
	}

	if err := database.DeleteDatabase(ctx, shop.ID); err != nil {
		t.Fatal(err)
	}
	if err := database.DeleteDatabaseEngine(ctx, "postgres"); err != nil {
		t.Fatal(err)
	}
	users, _ = database.DatabaseUsers(ctx)
	schedules, _ = database.BackupSchedules(ctx)
	if len(users) != 1 || users[0].User.Username != "blog" || len(schedules) != 0 {
		t.Fatalf("left over: %+v, %+v", users, schedules)
	}
}
