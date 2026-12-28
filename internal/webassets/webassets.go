// Package webassets embeds the stylesheet, font, and scripts shared by the
// HTTP interfaces.
package webassets

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var files embed.FS

// Register serves each shared asset at /static/<name>. The exact patterns take
// precedence over an application's own "/static/" subtree.
func Register(mux *http.ServeMux) error {
	static, err := fs.Sub(files, "static")
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(static, ".")
	if err != nil {
		return err
	}
	handler := http.StripPrefix("/static/", http.FileServer(http.FS(static)))
	for _, entry := range entries {
		mux.Handle("/static/"+entry.Name(), handler)
	}
	return nil
}
