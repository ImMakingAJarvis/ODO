// Package web embeds the ODO web UI (a PWA of plain HTML + ES modules,
// no build step) into the odo binary so the deployed container is a
// single self-contained executable.
//
// The UI sources live in static/ next to this file. They cannot live in
// a top-level web/ directory: go:embed only reaches files in or below
// the package's own directory, so internal/web/static/ is the site
// root. FS is rooted at the contents of static/, which means the file
// served at "/" is static/index.html and static/vendor/uplot.min.js is
// served at "/vendor/uplot.min.js".
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:static
var staticFiles embed.FS

// FS is the embedded web UI filesystem, rooted at static/. It is safe
// to hand to http.FileServerFS (see internal/api).
var FS fs.FS = mustSub("static")

func mustSub(dir string) fs.FS {
	sub, err := fs.Sub(staticFiles, dir)
	if err != nil {
		// fs.Sub only fails on an invalid path; "static" is a literal.
		panic("web: invalid embed subdirectory " + dir)
	}
	return sub
}