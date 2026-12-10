// Package api serves ODO's HTTP surface: the static web UI (embedded
// via internal/web) plus the JSON API for drives, charges and the
// rest (spec v1.1 §6). Both mount on one mux on one port (:8787 by
// default); the JSON routes live under /api/*.
package api

import (
	"log"
	"net/http"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
	"github.com/ImMakingAJarvis/odo/internal/web"
)

// API is the HTTP surface: the JSON handlers plus the static web UI.
// It holds the config (for validation-free display data) and the
// vehicles (vehicles.yaml), and an optional Store — when Store is nil
// the JSON routes answer 503 so `odo serve` stays up until the
// processed store (ODO-28) is wired in.
type API struct {
	// Store is the processed store the JSON routes read from. Nil is
	// allowed: routes answer 503 until ODO-28 lands.
	Store Store

	// Config is the loaded config.yaml (HA/Influx/server/processor).
	Config *config.Config

	// Vehicles is the parsed vehicles.yaml.
	Vehicles []config.Vehicle

	// Log receives one line per request (method, path, status,
	// duration, remote addr). Nil means log.Default().
	Log *log.Logger
}

// New builds an API. Store may be nil (see the field doc). cfg and
// vehicles may be nil/empty for tests; serve() always passes both.
func New(store Store, cfg *config.Config, vehicles []config.Vehicle) *API {
	return &API{Store: store, Config: cfg, Vehicles: vehicles}
}

// Mux returns the handler for the whole server: the JSON API routes
// under /api/, the static web UI everywhere else, wrapped in the CORS
// and logging middleware.
func (a *API) Mux() http.Handler {
	static := http.NewServeMux()
	static.Handle("/", http.FileServerFS(web.FS))

	mux := http.NewServeMux()
	mux.Handle("/api/vehicles", vehiclesHandler{a})
	mux.Handle("/api/drives", drivesHandler{a})
	mux.Handle("/api/charges", chargesHandler{a})
	mux.Handle("/api/battery", batteryHandler{a})
	mux.Handle("/api/health", healthHandler{a})
	// Everything not under /api/ is the static UI.
	mux.Handle("/", static)

	return a.logging(cors(mux))
}

// NewMux is the pre-ODO-34 entry point: the static web UI only, no
// JSON routes. Kept so existing callers (and their tests) keep
// working; serve() uses API.Mux instead.
func NewMux() http.Handler {
	static := http.NewServeMux()
	static.Handle("/", http.FileServerFS(web.FS))
	return static
}

// cors is middleware for the API's JSON responses. ODO is a
// single-origin self-hosted app, so a permissive policy is the right
// default; it is deliberately narrow (GET/HEAD/OPTIONS, one header)
// so a future auth layer does not inherit a wide-open CORS posture.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// logging is middleware that writes one line per request. It records
// the status and duration by wrapping the ResponseWriter, then logs
// method, path, status, duration and remote addr.
func (a *API) logging(next http.Handler) http.Handler {
	logger := a.Log
	if logger == nil {
		logger = log.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Printf("%s %s -> %d in %s from %s",
			r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Microsecond), r.RemoteAddr)
	})
}

// statusRecorder captures the status code a handler wrote, so the
// logging middleware can report it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}
