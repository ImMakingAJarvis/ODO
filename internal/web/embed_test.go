package web

import (
	"io/fs"
	"testing"
)

func TestFSRoot(t *testing.T) {
	// The embedded FS is rooted at static/: index.html is at "/", not
	// at "static/index.html".
	data, err := fs.ReadFile(FS, "index.html")
	if err != nil {
		t.Fatalf("index.html not embedded: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("index.html is empty")
	}
}

func TestFSVendorPaths(t *testing.T) {
	// Vendored assets must be reachable at their expected paths.
	for _, name := range []string{
		"vendor/uplot.min.js",
		"vendor/uplot.min.css",
		"css/app.css",
		"js/app.js",
	} {
		if _, err := fs.Stat(FS, name); err != nil {
			t.Errorf("%s not embedded: %v", name, err)
		}
	}
}

func TestFSSubdirectories(t *testing.T) {
	// vendor/, css/ and js/ are directories in FS, so the API can
	// serve directory indexes and asset paths from them.
	for _, dir := range []string{"vendor", "css", "js"} {
		if _, err := fs.Sub(FS, dir); err != nil {
			t.Errorf("%s is not a directory in FS: %v", dir, err)
		}
	}
}

func TestFSUnknownPath(t *testing.T) {
	if _, err := fs.Stat(FS, "no/such/file"); err == nil {
		t.Error("expected error for unknown path, got nil")
	}
}