package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRootServesIndexHTML(t *testing.T) {
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /: Content-Type %q, want text/html", ct)
	}
}

func TestVendorAssetPaths(t *testing.T) {
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)

	tests := []struct {
		path        string
		wantType    string
		wantBodyHas string
	}{
		{"/vendor/uplot.min.js", "javascript", "uPlot"},
		{"/vendor/uplot.min.css", "text/css", ""},
		{"/css/app.css", "text/css", ""},
		{"/js/app.js", "javascript", "ODO"},
	}
	for _, tc := range tests {
		resp, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body := new(bytes.Buffer)
		_, err = body.ReadFrom(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("GET %s: reading body: %v", tc.path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", tc.path, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, tc.wantType) {
			t.Errorf("GET %s: Content-Type %q, want it to contain %q", tc.path, ct, tc.wantType)
		}
		if tc.wantBodyHas != "" && !strings.Contains(body.String(), tc.wantBodyHas) {
			t.Errorf("GET %s: body does not contain %q", tc.path, tc.wantBodyHas)
		}
	}
}

func TestDirectoryIndex(t *testing.T) {
	// "/" is a directory: the server must serve its index.html, not
	// a directory listing.
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()

	body := new(bytes.Buffer)
	_, _ = body.ReadFrom(resp.Body)
	if strings.Contains(body.String(), "Directory Listing") {
		t.Error("GET / served a directory listing instead of index.html")
	}
}

func TestMissingFileIs404(t *testing.T) {
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/does/not/exist.js")
	if err != nil {
		t.Fatalf("GET missing: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET missing: status %d, want 404", resp.StatusCode)
	}
}
