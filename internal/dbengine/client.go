package dbengine

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"redlaunch/internal/application"
)

const (
	// QueryTimeout ends a workspace query whose client does not answer. The
	// server's own limits below normally end it first.
	QueryTimeout = 35 * time.Second
	// ImportTimeout bounds the import of an uploaded dump.
	ImportTimeout = 10 * time.Minute

	// PostgresQueryOptions and PostgresImportOptions are PGOPTIONS values.
	PostgresQueryOptions  = "-c statement_timeout=30000 -c lock_timeout=5000"
	PostgresImportOptions = "-c statement_timeout=600000 -c lock_timeout=5000"
)

// MySQLFlavor selects the client tools of a MySQL-compatible engine. MariaDB 11
// no longer ships the mysql-named binaries.
type MySQLFlavor string

const (
	MySQLFlavorMariaDB MySQLFlavor = "mariadb"
	MySQLFlavorMySQL   MySQLFlavor = "mysql"
)

// Tools returns the client and the dump tool of a flavor.
func (f MySQLFlavor) Tools() (client, dump string, err error) {
	switch f {
	case MySQLFlavorMariaDB:
		return "mariadb", "mariadb-dump", nil
	case MySQLFlavorMySQL:
		return "mysql", "mysqldump", nil
	default:
		return "", "", errors.New("unsupported MySQL flavor")
	}
}

// Workspace returns the session limits applied to interactive queries, and the
// option that turns off the client's own commands. The client runs `system`,
// `source`, `tee` and similar commands itself, so --binary-mode (which stops
// parsing every client command except \C and DELIMITER) must always be on, and
// this option disables the remaining file and shell access of each flavor.
func (f MySQLFlavor) Workspace() (limits, hardening string, err error) {
	switch f {
	case MySQLFlavorMariaDB:
		return "SET SESSION max_statement_time=30, lock_wait_timeout=5, innodb_lock_wait_timeout=5", "--sandbox", nil
	case MySQLFlavorMySQL:
		return "SET SESSION max_execution_time=30000, lock_wait_timeout=5, innodb_lock_wait_timeout=5", "--skip-system-command", nil
	default:
		return "", "", errors.New("unsupported MySQL flavor")
	}
}

// PostgresQuery returns the psql arguments that run SQL, not psql commands, as
// a database owner. SQL is one -c argument, never a psql input script.
func PostgresQuery(database, owner, sql string) ([]string, error) {
	if database == "" || owner == "" || strings.TrimSpace(sql) == "" || strings.HasPrefix(strings.TrimSpace(sql), `\`) || strings.ContainsRune(sql, 0) {
		return nil, errors.New("invalid database query arguments")
	}
	return []string{"-X", "--csv", "--quiet", "--pset", "footer=off", "--pset", "null=NULL",
		"--set", "ON_ERROR_STOP=1", "--username=" + owner, "--dbname=" + database, "-c", sql}, nil
}

// PostgresImport returns the program that restores a dump as a database owner,
// and the dump to send to its standard input. SQL runs under psql's restricted
// mode: no shell, file, connection, or variable commands are allowed. Custom
// archives use pg_restore directly.
func PostgresImport(database, owner string, contents []byte) (program string, args []string, input []byte, err error) {
	if database == "" || owner == "" || len(contents) == 0 || len(contents) > application.DatabaseDumpMaxBytes {
		return "", nil, nil, errors.New("invalid dump import arguments")
	}
	if bytes.HasPrefix(contents, []byte("PGDMP")) {
		return "pg_restore", []string{"--no-owner", "--no-privileges", "--exit-on-error", "--single-transaction", "--username=" + owner, "--dbname=" + database}, contents, nil
	}
	if !utf8.Valid(contents) || bytes.ContainsRune(contents, 0) {
		return "", nil, nil, errors.New("dump must be UTF-8 SQL or a PostgreSQL custom archive")
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", nil, nil, errors.New("could not secure SQL dump import")
	}
	// -c runs before -f, and -X avoids startup scripts. Unknown \restrict on an
	// outdated client fails closed via ON_ERROR_STOP.
	return "psql", []string{"-X", "--quiet", "--set", "ON_ERROR_STOP=1", "--single-transaction", "--username=" + owner, "--dbname=" + database,
		"-c", `\restrict ` + hex.EncodeToString(random[:]), "-f", "-"}, stripDumpRestrictionEnvelope(contents), nil
}

// ValidateMySQLDump accepts only plain SQL.
func ValidateMySQLDump(contents []byte) error {
	if len(contents) == 0 || len(contents) > application.DatabaseDumpMaxBytes {
		return errors.New("invalid dump import arguments")
	}
	if !utf8.Valid(contents) || bytes.ContainsRune(contents, 0) {
		return errors.New("dump must be UTF-8 SQL")
	}
	return nil
}

var dumpRestrictionLine = regexp.MustCompile(`^\\restrict ([A-Za-z0-9]+)\r?$`)

// Current pg_dump wraps SQL in its own restriction key. Remove ONLY a paired
// outer envelope surrounded by blank/comment lines, never arbitrary directives
// or COPY data. Our fresh, unpredictable key remains active for the entire file.
func stripDumpRestrictionEnvelope(contents []byte) []byte {
	lines := strings.Split(string(contents), "\n")
	first, last := 0, len(lines)-1
	isComment := func(line string) bool {
		trimmed := strings.TrimSpace(line)
		return trimmed == "" || strings.HasPrefix(trimmed, "--")
	}
	for first <= last && isComment(lines[first]) {
		first++
	}
	for last >= first && isComment(lines[last]) {
		last--
	}
	if first >= last {
		return contents
	}
	match := dumpRestrictionLine.FindStringSubmatch(lines[first])
	if len(match) != 2 || strings.TrimSuffix(lines[last], "\r") != `\unrestrict `+match[1] {
		return contents
	}
	lines[first], lines[last] = "", ""
	return []byte(strings.Join(lines, "\n"))
}
