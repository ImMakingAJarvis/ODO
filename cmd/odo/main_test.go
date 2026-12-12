package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

const (
	testConfigYAML = `ha:
  url: http://ha.test
  token: test-token
influx:
  version: 2
  url: http://influx.test
  token: test-token
  org: home
  bucket: home_assistant
server:
  listen: "127.0.0.1:0"
processor:
  poll_interval_sec: 1
`
	testVehiclesYAML = `vehicles:
  - id: tesla
    name: Test Tesla
    signals:
      soc: sensor.tesla_soc
`
)

// writeConfig drops a minimal valid config.yaml + vehicles.yaml in a
// temp dir and returns their paths.
func writeConfig(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	cp := filepath.Join(dir, "config.yaml")
	vp := filepath.Join(dir, "vehicles.yaml")
	if err := os.WriteFile(cp, []byte(testConfigYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vp, []byte(testVehiclesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return cp, vp
}

// freeAddr reserves then releases a loopback port, returning an address
// the server under test can bind (the usual bind-after-close test idiom).
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// loadTestConfig loads the fixture pair, failing the test if invalid.
func loadTestConfig(t *testing.T, cp, vp string) (*config.Config, []config.Vehicle) {
	t.Helper()
	cfg, vehicles, err := loadConfig(cp, vp)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg, vehicles
}

// ------------------------------------------------------- usage / errors

func TestNoArgsIsUsageError(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(nil, io.Discard, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	out := stderr.String()
	for _, want := range []string{"usage: odo", "serve", "discover", "check", "rebuild"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"frobnicate"}, io.Discard, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown command "frobnicate"`) {
		t.Errorf("stderr = %q, want unknown-command message", stderr.String())
	}
}

func TestHelpExitsZero(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{arg}, &stdout, &stderr); code != 0 {
			t.Errorf("%q: exit = %d, want 0", arg, code)
		}
		if !strings.Contains(stdout.String(), "usage: odo") {
			t.Errorf("%q: usage not on stdout", arg)
		}
		if stderr.Len() != 0 {
			t.Errorf("%q: unexpected stderr %q", arg, stderr.String())
		}
	}
}

func TestCommandHelpFlagExitsZero(t *testing.T) {
	for _, cmd := range []string{"serve", "discover", "check", "rebuild"} {
		var stderr bytes.Buffer
		if code := run([]string{cmd, "-h"}, io.Discard, &stderr); code != 0 {
			t.Errorf("%s -h: exit = %d, want 0", cmd, code)
		}
		if !strings.Contains(stderr.String(), "usage: odo "+cmd) {
			t.Errorf("%s -h: per-command usage not printed:\n%s", cmd, stderr.String())
		}
	}
}

func TestUnknownFlagIsUsageError(t *testing.T) {
	cp, vp := writeConfig(t)
	var stderr bytes.Buffer
	if code := run([]string{"rebuild", "-config", cp, "-vehicles", vp, "-bogus"}, io.Discard, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2 (stderr: %s)", code, stderr.String())
	}
}

func TestMissingConfigFileIsRuntimeError(t *testing.T) {
	var stderr bytes.Buffer
	code := run([]string{"check", "-config", "/nonexistent/odo/config.yaml"}, io.Discard, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "/nonexistent/odo/config.yaml") {
		t.Errorf("stderr = %q, want it to name the missing config path", stderr.String())
	}
}

// ---------------------------------------------------------------- stubs

func TestStubCommandsNameTheirBlockers(t *testing.T) {
	cp, vp := writeConfig(t)
	cases := []struct {
		cmd  string
		want string
	}{
		{"rebuild", "ODO-28"},
	}
	for _, tc := range cases {
		var stderr bytes.Buffer
		code := run([]string{tc.cmd, "-config", cp, "-vehicles", vp}, io.Discard, &stderr)
		if code != 1 {
			t.Errorf("%s: exit = %d, want 1 (stubbed engines exit non-zero)", tc.cmd, code)
		}
		msg := stderr.String()
		if !strings.Contains(msg, "not implemented") {
			t.Errorf("%s: stderr = %q, want a not-implemented note", tc.cmd, msg)
		}
		if !strings.Contains(msg, tc.want) {
			t.Errorf("%s: stderr = %q, want it to name %s", tc.cmd, msg, tc.want)
		}
	}
}

func TestRebuildFlagsParseThroughToEngine(t *testing.T) {
	// -vehicle/-since are accepted; reaching the stub (exit 1, not 2)
	// proves the flags parsed.
	cp, vp := writeConfig(t)
	var stderr bytes.Buffer
	code := run([]string{"rebuild", "-config", cp, "-vehicles", vp, "-vehicle", "tesla", "-since", "2026-12-01"}, io.Discard, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
	}
}

func TestDiscoverOutFlagAccepted(t *testing.T) {
	cp, vp := writeConfig(t)
	dir := t.TempDir()
	var stderr bytes.Buffer
	code := run([]string{"discover", "-config", cp, "-vehicles", vp, "-out", filepath.Join(dir, "draft.yaml")}, io.Discard, &stderr)
	if code != 1 { // engine is live (internal/discover); ha.test is dead, so exit 1 with the HTTP error
		t.Fatalf("exit = %d, want 1 (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "discover") {
		t.Errorf("stderr = %q, want the discover error", stderr.String())
	}
}

// ---------------------------------------------------------------- serve

func TestServeRunsWebUIAndProcessorThenShutsDown(t *testing.T) {
	cp, vp := writeConfig(t)
	cfg, vehicles := loadTestConfig(t, cp, vp)
	addr := freeAddr(t)

	var processed int64
	var mu sync.Mutex
	a := &app{
		process: func(ctx context.Context, cfg *config.Config, vs []config.Vehicle) error {
			mu.Lock()
			processed++
			mu.Unlock()
			return nil
		},
	}

	var stderr bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- serve(ctx, cfg, vehicles, addr, a, &stderr) }()

	// Wait for the listener, then fetch the embedded web UI.
	deadline := time.Now().Add(3 * time.Second)
	var resp *http.Response
	var err error
	for {
		resp, err = http.Get("http://" + addr + "/")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never came up on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("GET / content-type = %q, want text/html", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) == 0 {
		t.Fatalf("GET / body empty or unreadable: %v", err)
	}

	// The processor loop runs at least once immediately.
	mu.Lock()
	n := processed
	mu.Unlock()
	if n < 1 {
		t.Fatal("processor loop never ran")
	}

	// Graceful shutdown on context cancellation.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve returned %v, want nil after graceful stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down after ctx cancel")
	}
	if !strings.Contains(stderr.String(), "stopped") {
		t.Errorf("stderr = %q, want a stopped message", stderr.String())
	}
}

func TestServeListenError(t *testing.T) {
	cp, vp := writeConfig(t)
	cfg, vehicles := loadTestConfig(t, cp, vp)

	ln, err := net.Listen("tcp", "127.0.0.1:0") // hold the address
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	a := &app{process: func(ctx context.Context, cfg *config.Config, vs []config.Vehicle) error { return nil }}
	err = serve(context.Background(), cfg, vehicles, ln.Addr().String(), a, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("serve = %v, want a listen error", err)
	}
}

func TestServeEndToEndWithRealSignal(t *testing.T) {
	// Drive the whole run() path: config load, bind, -listen override,
	// signal.NotifyContext catching a real SIGTERM, graceful exit 0.
	cp, vp := writeConfig(t)
	addr := freeAddr(t)

	listening := make(chan struct{})
	var once sync.Once
	sigWriter := writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "listening on") {
			once.Do(func() { close(listening) })
		}
		return len(p), nil
	})

	done := make(chan int, 1)
	go func() {
		done <- run([]string{"serve", "-config", cp, "-vehicles", vp, "-listen", addr}, io.Discard, sigWriter)
	}()

	select {
	case <-listening:
	case <-time.After(5 * time.Second):
		t.Fatal("serve never reported listening")
	}

	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", resp.StatusCode)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve exit = %d, want 0 after SIGTERM", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
}

// ------------------------------------------------------------------ loop

func TestProcessorLoopTicksNotesAndClosesDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var count int
	var notes []string
	done := make(chan struct{})
	go processorLoop(ctx, 10*time.Millisecond,
		func(ctx context.Context) error {
			mu.Lock()
			count++
			mu.Unlock()
			return errors.New("boom")
		},
		func(msg string) {
			mu.Lock()
			notes = append(notes, msg)
			mu.Unlock()
		},
		done)

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n, notes := count, len(notes)
		mu.Unlock()
		if n >= 3 && notes >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("loop stalled: count=%d notes=%d", n, notes)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("processorLoop did not close done after ctx cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(notes, "\n"), "boom") {
		t.Errorf("notes %q, want the pass error reported", notes)
	}
}

func TestProcessorLoopErrorDoesNotStopIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go processorLoop(ctx, 5*time.Millisecond,
		func(ctx context.Context) error { return errors.New("x") },
		func(string) {}, done)
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop died on a failing pass")
	}
}

// -------------------------------------------------------------- helpers

func TestResolvePathPrecedence(t *testing.T) {
	t.Setenv("ODO_CONFIG_PATH", "/from/env.yaml")
	if got := resolvePath("", "ODO_CONFIG_PATH", "config.yaml"); got != "/from/env.yaml" {
		t.Errorf("env not used: %q", got)
	}
	if got := resolvePath("/from/flag.yaml", "ODO_CONFIG_PATH", "config.yaml"); got != "/from/flag.yaml" {
		t.Errorf("flag did not win: %q", got)
	}
	t.Setenv("ODO_CONFIG_PATH", "")
	if got := resolvePath("", "ODO_CONFIG_PATH", "config.yaml"); got != "config.yaml" {
		t.Errorf("default not used: %q", got)
	}
}

func TestFlagExit(t *testing.T) {
	if code := flagExit(flag.ErrHelp); code != 0 {
		t.Errorf("ErrHelp: exit = %d, want 0", code)
	}
	if code := flagExit(errors.New("boom")); code != 2 {
		t.Errorf("other error: exit = %d, want 2", code)
	}
}

// writerFunc adapts a func to io.Writer.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// ------------------------------------------------- check (engine: ODO-31)

// TestCheckRunsEndToEnd drives `odo check` against fake InfluxDB 2.x
// and Home Assistant servers: a healthy stack exits 0, writes the JSON
// report and prints the table; the report says ok.
func TestCheckRunsEndToEnd(t *testing.T) {
	influx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"version":"2.7.11"}`)
		case "/api/v2/buckets":
			fmt.Fprint(w, `{"buckets":[{"name":"home_assistant"}]}`)
		case "/api/v2/query":
			// Every entity answers with one fresh point (field
			// "value"); location lacks latitude/longitude, which is a
			// warning (spec §3.3.3), not a failure.
			now := time.Now().UTC().Format(time.RFC3339Nano)
			fmt.Fprintf(w, "result,table,_time,_value,_field,entity_id\n,0,%s,%s,81,value,\n", now, now)
		default:
			http.NotFound(w, r)
		}
	}))
	defer influx.Close()
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/" && r.Header.Get("Authorization") == "Bearer test-token" {
			fmt.Fprint(w, `{"version":"2026.10.1"}`)
			return
		}
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
	}))
	defer ha.Close()

	dir := t.TempDir()
	cp := filepath.Join(dir, "config.yaml")
	vp := filepath.Join(dir, "vehicles.yaml")
	rp := filepath.Join(dir, "check-report.json")
	os.WriteFile(cp, []byte(fmt.Sprintf(`ha:
  url: %s
  token: test-token
influx:
  version: 2
  url: %s
  token: test-token
  org: home
  bucket: home_assistant
server:
  listen: "127.0.0.1:0"
`, ha.URL, influx.URL)), 0o600)
	os.WriteFile(vp, []byte(`vehicles:
  - id: tesla
    name: Test Tesla
    signals:
      soc: sensor.tesla_soc
      range: sensor.tesla_range
      odometer: sensor.tesla_odometer
      location: device_tracker.tesla_location
      gear: sensor.tesla_gear
      charging_state: sensor.tesla_charging
`), 0o600)

	var out, stderr bytes.Buffer
	code := run([]string{"check", "-config", cp, "-vehicles", vp, "-out", rp}, &out, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; stderr: %s; stdout: %s", code, stderr.String(), out.String())
	}
	data, err := os.ReadFile(rp)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if !strings.Contains(string(data), `"ok": true`) {
		t.Errorf("report = %s", data)
	}
	if !strings.Contains(out.String(), "verdict: OK") {
		t.Errorf("stdout = %s", out.String())
	}
}

// TestCheckDeadHostsExitOne runs check against the default fixture's
// dead .test hosts: the engines are live, so the failure is a
// connection error in the report (exit 1), not a not-implemented note.
func TestCheckDeadHostsExitOne(t *testing.T) {
	cp, vp := writeConfig(t)
	var out, stderr bytes.Buffer
	code := run([]string{"check", "-config", cp, "-vehicles", vp, "-out", filepath.Join(t.TempDir(), "r.json")}, &out, &stderr)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "unreachable") {
		t.Errorf("stderr = %q, want an unreachable report summary", stderr.String())
	}
}
