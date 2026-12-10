// Package api serves ODO's HTTP surface. For now that is the static
// web UI, embedded into the binary (internal/web); the JSON API for
// drives, charges and the rest lands with later tasks in the epic's
// chain and will be mounted on the same mux.
package api

import (
	"net/http"

	"github.com/ImMakingAJarvis/odo/internal/web"
)

// NewMux returns the HTTP handler for the ODO server.
//
// Static files are served from the embedded web filesystem:
//   - "/" is the site root and serves static/index.html (the
//     directory index — http.FileServerFS resolves a directory's
//     index.html before falling back to a listing).
//   - vendored assets sit at their expected paths, e.g.
//     /vendor/uplot.min.js.
//   - Content types come from each file's extension (ServeContent's
//     type-by-extension table), so .js is served as JavaScript, .css
//     as text/css and so on.
func NewMux() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(web.FS))
	return mux
}