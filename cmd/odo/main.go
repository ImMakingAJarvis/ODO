// Command odo is the CLI of ODO — the vehicle logbook for Rivian +
// Tesla (spec: the ODO epic in the Plane jarvis workspace, v1.1).
//
// Subcommands (spec §2):
//
//	odo serve               run the web UI + HTTP server (default :8787)
//	                       and the processor loop
//	odo discover            read HA /api/states and draft vehicles.yaml
//	odo check               Phase 0 health report: table + check-report.json
//	odo rebuild             wipe derived events and regenerate from raw data
//
// serve is live today: it binds the configured address, serves the
// embedded web UI (internal/api) and runs the processor loop on a
// goroutine at the configured interval (60 s by default, spec §5.1).
// discover, check and rebuild are wired end-to-end (flags, config
// load, signal context) but their engines land in later tasks of the
// epic's chain — until then each exits 1 with a note naming the Plane
// item that fills it. The seams are the app struct below: when
// internal/discover, internal/check, internal/store and internal/proc
// land, newApp() points at them and nothing else changes.
//
// Signal handling: SIGINT and SIGTERM stop serve gracefully — the
// listener stops accepting, in-flight requests get up to 5 s to finish,
// and the processor loop's current pass is cancelled.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/api"
	"github.com/ImMakingAJarvis/odo/internal/config"
)

// shutdownTimeout bounds the graceful stop of the HTTP server: after
// SIGINT/SIGTERM the listener closes and in-flight requests get this
// long to finish before serve gives up on them.
const shutdownTimeout = 5 * time.Second

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches one CLI invocation and returns its exit code:
// 0 success, 1 a runtime error (message already on stderr), 2 a usage
// error (bad command or flags). stdout and stderr are parameters so
// the tests can drive the whole CLI in-process.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:], stderr)
	case "discover":
		return runDiscover(args[1:], stderr)
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "rebuild":
		return runRebuild(args[1:], stderr)
	case "help", "-h", "-help", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "odo: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `odo — vehicle logbook for Rivian + Tesla (spec: Plane ODO epic, v1.1)

usage: odo <command> [flags]

commands:
  serve      run the web UI + HTTP server (default :8787) and the processor loop
  discover   read HA entities and draft vehicles.yaml        (engine lands with ODO-30)
  check      Phase 0 health report: table + check-report.json (engine lands with ODO-31)
  rebuild    wipe derived events, regenerate from raw data   (lands with ODO-28, ODO-33)
  help       show this help

Run "odo <command> -h" for a command's flags. Config is config.yaml +
vehicles.yaml (paths via -config/-vehicles or ODO_CONFIG_PATH/
ODO_VEHICLES_PATH); secrets come from the environment (ODO_HA_TOKEN,
ODO_INFLUX_TOKEN), never from the repo (spec §0.6).
`)
}

// app holds the pluggable implementations of the epic's engine
// packages. Each field is one command's (or the loop's) work; the
// defaults in newApp are honest stubs until the named task lands, and
// the tests inject fakes. Signatures follow what the spec says each
// engine needs, so filling them in is a pointer change, not a redesign.
type app struct {
	// discover drafts vehicles.yaml from HA's /api/states (spec §3.2).
	discover func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, outPath string) error
	// check runs the Phase 0 health report: prints the table to out
	// and writes the JSON report to reportPath (spec §3.3).
	check func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, reportPath string, out io.Writer) error
	// rebuild wipes the derived events (optionally one vehicle,
	// optionally since a date) and regenerates them over the raw
	// series (spec §5.1, §5.7).
	rebuild func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, vehicle, since string) error
	// process is one pass of the processor loop: read points since the
	// checkpoint, run the state machines, upsert events (spec §5.1).
	process func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle) error
}

// newApp returns the default wiring: every engine is a stub that says
// plainly which Plane item of the epic fills it, so a half-built tree
// fails loudly instead of pretending to work.
func newApp(stderr io.Writer) *app {
	var procWarned sync.Once
	return &app{
		discover: func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, outPath string) error {
			return notImplemented("discover",
				"the HA discovery engine (internal/discover — GET /api/states → vehicles.yaml draft, spec §3.2)",
				"ODO-30")
		},
		check: func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, reportPath string, out io.Writer) error {
			return notImplemented("check",
				"the health-check engine (internal/check — Phase 0 report, spec §3.3)",
				"ODO-31")
		},
		rebuild: func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, vehicle, since string) error {
			return notImplemented("rebuild",
				"the processed store and the processor (internal/store + internal/proc, spec §5.1/§5.7)",
				"ODO-28 and ODO-33")
		},
		process: func(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle) error {
			procWarned.Do(func() {
				fmt.Fprintln(stderr, "odo serve: processor state machines are not implemented yet — the loop ticks but derives no events until ODO-33 (internal/proc) lands")
			})
			return nil
		},
	}
}

func notImplemented(cmd, what, item string) error {
	return fmt.Errorf("odo %s: not implemented yet — %s lands with %s", cmd, what, item)
}

// ---------------------------------------------------------------- serve

func runServe(args []string, stderr io.Writer) int {
	fs := newFlagSet("serve", stderr,
		"run the web UI + HTTP server and the processor loop")
	configPath := fs.String("config", "", "config.yaml path (default $ODO_CONFIG_PATH or ./config.yaml)")
	vehiclesPath := fs.String("vehicles", "", "vehicles.yaml path (default $ODO_VEHICLES_PATH or ./vehicles.yaml)")
	listen := fs.String("listen", "", "override server.listen (host:port); default from config")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}

	cfg, vehicles, err := loadConfig(*configPath, *vehiclesPath)
	if err != nil {
		fmt.Fprintf(stderr, "odo serve: %v\n", err)
		return 1
	}

	addr := cfg.Server.Listen
	if *listen != "" {
		addr = *listen
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, vehicles, addr, newApp(stderr), stderr); err != nil {
		fmt.Fprintf(stderr, "odo serve: %v\n", err)
		return 1
	}
	return 0
}

// serve runs the HTTP server and the processor loop until ctx is
// cancelled (or the server fails), then shuts both down gracefully.
// It blocks; runServe owns the signal context. listen is the bound
// address from config or the -listen override (spec §2: :8787).
func serve(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, listen string, a *app, stderr io.Writer) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listen, err)
	}

	interval := time.Duration(cfg.Processor.PollIntervalSec) * time.Second
	if interval <= 0 {
		interval = 60 * time.Second // spec §5.1: the loop ticks every 60 s
	}

	// The JSON API mounts on the same mux as the static UI (spec §6:
	// one port). The processed store (ODO-28) is not wired yet, so the
	// /api/* routes answer 503 until it lands — serve stays live.
	srv := &http.Server{
		Handler:           api.New(nil, cfg, vehicles).Mux(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// The processor loop runs in its own goroutine on its own
	// cancellable context, so a failed serve still stops it.
	procCtx, stopProc := context.WithCancel(ctx)
	done := make(chan struct{})
	go processorLoop(procCtx, interval,
		func(passCtx context.Context) error { return a.process(passCtx, cfg, vehicles) },
		func(msg string) { fmt.Fprintln(stderr, msg) }, done)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	fmt.Fprintf(stderr, "odo serve: listening on %s (web UI + JSON API; /api/* answers 503 until ODO-28 wires the store); processor every %s\n",
		ln.Addr(), interval)

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-ctx.Done():
	}

	// Graceful stop: cancel the processor's current pass, then let
	// in-flight HTTP requests finish within shutdownTimeout.
	stopProc()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if serr := srv.Shutdown(sctx); serr != nil && serveErr == nil {
		serveErr = serr
	}
	<-done // the processor loop always exits once procCtx is cancelled

	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	if serveErr == nil {
		fmt.Fprintln(stderr, "odo serve: stopped")
	}
	return serveErr
}

// processorLoop calls process once immediately (the live loop starts
// from checkpoint − 2 h, spec §5.1), then once per interval, until ctx
// is cancelled; it closes done on the way out. Errors from one pass
// are reported through note and do not stop the loop — a bad tick must
// not kill the server.
func processorLoop(ctx context.Context, interval time.Duration, process func(context.Context) error, note func(string), done chan<- struct{}) {
	defer close(done)
	tick := func() {
		if err := process(ctx); err != nil {
			note(fmt.Sprintf("odo serve: processor: %v", err))
		}
	}
	tick()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick()
		}
	}
}

// ------------------------------------------------------------ discover

func runDiscover(args []string, stderr io.Writer) int {
	fs := newFlagSet("discover", stderr,
		"read HA /api/states and draft vehicles.yaml (engine lands with ODO-30)")
	configPath := fs.String("config", "", "config.yaml path (default $ODO_CONFIG_PATH or ./config.yaml)")
	vehiclesPath := fs.String("vehicles", "", "existing vehicles.yaml to update (default $ODO_VEHICLES_PATH or ./vehicles.yaml)")
	out := fs.String("out", "", "write the draft here (default: the resolved vehicles.yaml, updated in place)")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}

	cfg, vehicles, err := loadConfig(*configPath, *vehiclesPath)
	if err != nil {
		fmt.Fprintf(stderr, "odo discover: %v\n", err)
		return 1
	}
	outPath := *out
	if outPath == "" {
		_, _, _, vp := resolvePaths(*configPath, *vehiclesPath)
		outPath = vp
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newApp(stderr).discover(ctx, cfg, vehicles, outPath); err != nil {
		fmt.Fprintf(stderr, "odo discover: %v\n", err)
		return 1
	}
	return 0
}

// ---------------------------------------------------------------- check

func runCheck(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("check", stderr,
		"Phase 0 health report: table to stdout + check-report.json (engine lands with ODO-31)")
	configPath := fs.String("config", "", "config.yaml path (default $ODO_CONFIG_PATH or ./config.yaml)")
	vehiclesPath := fs.String("vehicles", "", "vehicles.yaml path (default $ODO_VEHICLES_PATH or ./vehicles.yaml)")
	out := fs.String("out", "", "JSON report path (default ./check-report.json)")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}

	cfg, vehicles, err := loadConfig(*configPath, *vehiclesPath)
	if err != nil {
		fmt.Fprintf(stderr, "odo check: %v\n", err)
		return 1
	}
	reportPath := *out
	if reportPath == "" {
		reportPath = "check-report.json"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newApp(stderr).check(ctx, cfg, vehicles, reportPath, stdout); err != nil {
		fmt.Fprintf(stderr, "odo check: %v\n", err)
		return 1
	}
	return 0
}

// ------------------------------------------------------------- rebuild

func runRebuild(args []string, stderr io.Writer) int {
	fs := newFlagSet("rebuild", stderr,
		"wipe derived events and regenerate them from the raw telemetry (engines land with ODO-28 + ODO-33)")
	configPath := fs.String("config", "", "config.yaml path (default $ODO_CONFIG_PATH or ./config.yaml)")
	vehiclesPath := fs.String("vehicles", "", "vehicles.yaml path (default $ODO_VEHICLES_PATH or ./vehicles.yaml)")
	vehicle := fs.String("vehicle", "", "rebuild only this vehicle id (default: all)")
	since := fs.String("since", "", "only regenerate events starting at this date (YYYY-MM-DD; default: full history)")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}

	cfg, vehicles, err := loadConfig(*configPath, *vehiclesPath)
	if err != nil {
		fmt.Fprintf(stderr, "odo rebuild: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newApp(stderr).rebuild(ctx, cfg, vehicles, *vehicle, *since); err != nil {
		fmt.Fprintf(stderr, "odo rebuild: %v\n", err)
		return 1
	}
	return 0
}

// ------------------------------------------------------------- helpers

// newFlagSet builds a per-command flag set: errors and -h go to stderr
// with the command's own usage, and the caller decides the exit code
// (flagExit).
func newFlagSet(name string, stderr io.Writer, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: odo %s [flags] — %s\n\n", name, summary)
		fs.PrintDefaults()
	}
	return fs
}

// flagExit maps a Parse error to an exit code: -h/--help is a success
// (usage was printed), anything else is a usage error.
func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

// loadConfig reads and validates config.yaml + vehicles.yaml, with the
// path resolution documented on the flags (flag > env > default).
func loadConfig(configPath, vehiclesPath string) (*config.Config, []config.Vehicle, error) {
	_, _, cp, vp := resolvePaths(configPath, vehiclesPath)
	return config.LoadFrom(cp, vp)
}

// resolvePaths applies the flag > env > default resolution to both
// config paths. It returns (configFlag, vehiclesFlag, configPath,
// vehiclesPath) — the resolved pair is what loadConfig and the -out
// defaults use.
func resolvePaths(configPath, vehiclesPath string) (string, string, string, string) {
	return configPath, vehiclesPath,
		resolvePath(configPath, "ODO_CONFIG_PATH", config.DefaultConfigPath),
		resolvePath(vehiclesPath, "ODO_VEHICLES_PATH", config.DefaultVehiclesPath)
}

func resolvePath(flagVal, envKey, def string) string {
	if flagVal != "" {
		return flagVal
	}
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	return def
}
