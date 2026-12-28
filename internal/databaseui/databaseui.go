// Package databaseui contains the SQL workspace that both applications show.
package databaseui

import (
	"embed"

	"redlaunch/internal/application"
)

// Templates defines "database-workspace" and "database-query-result", which
// both render a Workspace. The page also needs the script
// /static/database-workspace.js and htmx.
//
//go:embed templates/*.html
var Templates embed.FS

// Workspace is the state of the SQL workspace of one database.
type Workspace struct {
	Name string
	// Path is the address of the page. Queries are posted to Path/query and
	// dumps to Path/import.
	Path      string
	CSRFToken string
	// MySQL selects the wording and the SQL dialect of MariaDB and MySQL.
	MySQL       bool
	Schemas     []application.DatabaseSchema
	SQL         string
	Result      *application.DatabaseQueryResult
	Error       string
	ImportOpen  bool
	ImportError string
}
