package service

import (
	"context"

	"redlaunch/internal/application"
	"redlaunch/internal/compose"
	"redlaunch/internal/dbengine"
)

// managedEngine describes one provider's shared container project under core/.
type managedEngine struct {
	provider  string
	directory string
	service   string
	container string
	volume    string
	// lazy engines are provisioned when their first database is created;
	// Postgres is provisioned when managed databases are enabled.
	lazy           bool
	defaultVersion string
	// image, healthcheck and environmentPrefix render the Compose project of
	// lazy engines. The prefix names the image's *_ROOT_PASSWORD variables.
	image             string
	healthcheck       string
	environmentPrefix string
	driver            dbengine.Driver
	// flavor is empty for Postgres.
	flavor compose.MySQLFlavor
	run    func(runner ManagedDatabaseRunner, directory string) dbengine.SQL
	port   string
}

var managedEngines = map[string]managedEngine{
	application.ManagedDatabaseProviderPostgres: {
		provider:       application.ManagedDatabaseProviderPostgres,
		directory:      managedDatabasesDir,
		service:        managedDatabaseServiceName,
		container:      managedDatabaseContainerName,
		volume:         managedDatabaseVolumeName,
		defaultVersion: application.ManagedDatabaseDefaultVersion,
		driver:         dbengine.Postgres{},
		port:           "5432",
		run: func(runner ManagedDatabaseRunner, directory string) dbengine.SQL {
			return func(ctx context.Context, statement string) (string, error) {
				return runner.ExecPostgresSQL(ctx, directory, managedDatabaseServiceName, statement)
			}
		},
	},
	application.ManagedDatabaseProviderMariaDB: mysqlFamilyEngine(
		application.ManagedDatabaseProviderMariaDB, compose.MySQLFlavorMariaDB, application.ManagedDatabaseMariaDBVersion,
		"mariadb", "MARIADB", `["CMD", "healthcheck.sh", "--connect", "--innodb_initialized"]`),
	application.ManagedDatabaseProviderMySQL: mysqlFamilyEngine(
		application.ManagedDatabaseProviderMySQL, compose.MySQLFlavorMySQL, application.ManagedDatabaseMySQLVersion,
		"mysql", "MYSQL", `["CMD-SHELL", "MYSQL_PWD=\"$$MYSQL_ROOT_PASSWORD\" mysqladmin ping --protocol=tcp --host=127.0.0.1 --user=root --silent"]`),
}

func mysqlFamilyEngine(provider string, flavor compose.MySQLFlavor, version, image, prefix, healthcheck string) managedEngine {
	return managedEngine{
		provider:          provider,
		directory:         managedDatabasesDir + "-" + provider,
		service:           provider,
		container:         managedDatabaseContainerName + "-" + provider,
		volume:            managedDatabaseContainerName + "-" + provider + "-data",
		lazy:              true,
		defaultVersion:    version,
		image:             image,
		healthcheck:       healthcheck,
		environmentPrefix: prefix,
		driver:            dbengine.MySQL{},
		flavor:            flavor,
		port:              "3306",
		run: func(runner ManagedDatabaseRunner, directory string) dbengine.SQL {
			return func(ctx context.Context, statement string) (string, error) {
				return runner.ExecMySQLSQL(ctx, directory, provider, flavor, statement)
			}
		},
	}
}

func managedEngineFor(provider string) (managedEngine, error) {
	validated, err := application.ValidateManagedDatabaseEngine(provider)
	if err != nil {
		return managedEngine{}, err
	}
	return managedEngines[validated], nil
}

// renderCompose renders the Compose project of a lazily provisioned engine.
// Every value is a fixed constant or a validated image tag.
func (e managedEngine) renderCompose(version string) string {
	return `services:
  ` + e.service + `:
    image: ` + e.image + `:` + version + `
    container_name: ` + e.container + `
    restart: unless-stopped
    env_file:
      - vars.env
      - secrets.env
    healthcheck:
      test: ` + e.healthcheck + `
      interval: 10s
      timeout: 5s
      retries: 5
      start_period: 30s
    volumes:
      - ` + managedDatabaseVolumeKey + `:/var/lib/mysql
    networks:
      - redlaunch-common
    labels:
      - "redlaunch.managed=true"

networks:
  redlaunch-common:
    external: true
    name: redlaunch-common

volumes:
  ` + managedDatabaseVolumeKey + `:
    name: ` + e.volume + `
`
}

func (e managedEngine) backup(ctx context.Context, runner ManagedDatabaseRunner, directory, database, destination string) error {
	if e.flavor == "" {
		return runner.BackupPostgreSQLDatabase(ctx, directory, e.service, database, destination)
	}
	return runner.BackupMySQL(ctx, directory, e.service, e.flavor, database, destination)
}

func (e managedEngine) restore(ctx context.Context, runner ManagedDatabaseRunner, directory, database, source string) error {
	if e.flavor == "" {
		return runner.RestorePostgreSQLDatabase(ctx, directory, e.service, database, source)
	}
	return runner.RestoreMySQL(ctx, directory, e.service, e.flavor, source)
}
