package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Store is the read surface the JSON API needs from the processed
// store (spec v1.1 §5.7: derived events live in InfluxDB, bucket
// "odo"). The API depends on this interface rather than a concrete
// store, so the InfluxDB implementation (ODO-28) can land
// independently: any type with these methods satisfies it.
//
// Methods take a context and return the API's view types; the store
// owns no JSON knowledge.
type Store interface {
	// LiveStatus returns the current state of each vehicle. An empty
	// vehicleID means every configured vehicle (spec §6: soc, range,
	// charge_limit, state, since, place, lat/lon, locked, last_seen).
	LiveStatus(ctx context.Context, vehicleID string) ([]VehicleStatus, error)

	// Drives returns drives for one vehicle (empty = all) within
	// [From, To]; a zero time means unbounded.
	Drives(ctx context.Context, q DriveQuery) ([]Drive, error)

	// Charges returns charging sessions for one vehicle (empty = all)
	// within [From, To]; a zero time means unbounded.
	Charges(ctx context.Context, q ChargeQuery) ([]Charge, error)

	// Battery returns the battery-health summary for one vehicle
	// (spec §6: capacity, health, drain, SOC histogram).
	Battery(ctx context.Context, vehicleID string) (BatteryHealth, error)

	// Health returns the live `odo check` report (spec §6: shown on
	// Settings → Data).
	Health(ctx context.Context) (HealthReport, error)
}

// DriveQuery filters a Store.Drives call.
type DriveQuery struct {
	VehicleID string
	From, To  time.Time
}

// ChargeQuery filters a Store.Charges call.
type ChargeQuery struct {
	VehicleID string
	From, To  time.Time
}

// VehicleStatus is one vehicle's live state (spec §6). Every field is
// optional: a signal the integration does not report degrades to its
// zero value and is omitted from the JSON (spec §5.6).
type VehicleStatus struct {
	VehicleID   string     `json:"vehicle_id"`
	Soc         *float64   `json:"soc,omitempty"`          // %
	RangeMi     *float64   `json:"range_mi,omitempty"`     // mi
	ChargeLimit *float64   `json:"charge_limit,omitempty"` // %
	State       string     `json:"state,omitempty"`        // driving|charging|parked|asleep|no_data
	Since       *time.Time `json:"since,omitempty"`        // state entered at
	Place       string     `json:"place,omitempty"`
	Lat         *float64   `json:"lat,omitempty"`
	Lon         *float64   `json:"lon,omitempty"`
	Locked      *bool      `json:"locked,omitempty"`
	LastSeen    *time.Time `json:"last_seen,omitempty"`
}

// Vehicle is one entry of the GET /api/vehicles response: the
// configured vehicle (vehicles.yaml) plus its live status. Stale is
// computed here, not by the store: true when last_seen is more than
// 30 min old and the vehicle is not asleep (spec §6).
type Vehicle struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Make      string        `json:"make"`
	Accent    string        `json:"accent"` // amber | coral (spec §7 tokens)
	UsableKWh float64       `json:"usable_kwh"`
	Status    VehicleStatus `json:"status"`
	Stale     bool          `json:"stale"`
}

// GeoPoint is one coordinate of a route or thumbnail polyline.
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// Drive is one detected drive (spec §5.2). The list response carries
// no full polyline — only the 32-point Thumbnail for the route
// preview (spec §6); the detail endpoint lands with ODO-16.
type Drive struct {
	ID        string     `json:"id"`
	VehicleID string     `json:"vehicle_id"`
	Start     time.Time  `json:"start"`
	End       time.Time  `json:"end"`
	Miles     float64    `json:"miles"`
	StartSoc  *float64   `json:"start_soc,omitempty"`
	EndSoc    *float64   `json:"end_soc,omitempty"`
	KWhUsed   float64    `json:"kwh_used"`
	WhPerMi   float64    `json:"wh_per_mi"`
	Tag       string     `json:"tag,omitempty"`
	Note      string     `json:"note,omitempty"`
	Thumbnail []GeoPoint `json:"thumbnail,omitempty"`
}

// Charge is one charging session (spec §5.3). End is nil while the
// car is still charging.
type Charge struct {
	ID        string     `json:"id"`
	VehicleID string     `json:"vehicle_id"`
	Start     time.Time  `json:"start"`
	End       *time.Time `json:"end,omitempty"`
	KWhAdded  float64    `json:"kwh_added"`
	CostUSD   *float64   `json:"cost_usd,omitempty"`
	StartSoc  *float64   `json:"start_soc,omitempty"`
	EndSoc    *float64   `json:"end_soc,omitempty"`
	Place     string     `json:"place,omitempty"`
	Connector string     `json:"connector,omitempty"` // ac | dc
	Note      string     `json:"note,omitempty"`
}

// HistBin is one bucket of the battery SOC histogram (spec §6: 10
// bins of 10%, percentage of time spent in each).
type HistBin struct {
	From int     `json:"from"` // inclusive %
	To   int     `json:"to"`   // exclusive %
	Pct  float64 `json:"pct"`
}

// BatteryHealth is the GET /api/battery summary (spec §6). The full
// health/capacity series land with the detail tasks; this carries the
// headline numbers plus the SOC histogram.
type BatteryHealth struct {
	VehicleID    string     `json:"vehicle_id"`
	CapacityKWh  *float64   `json:"capacity_kwh,omitempty"`  // latest estimated pack capacity
	HealthPct    *float64   `json:"health_pct,omitempty"`    // capacity vs. usable at delivery
	DrainKWhDay  *float64   `json:"drain_kwh_day,omitempty"` // idle drain per day
	Updated      *time.Time `json:"updated,omitempty"`
	SOCHistogram []HistBin  `json:"soc_histogram,omitempty"`
}

// VehicleHealth is one vehicle's line of the health report.
type VehicleHealth struct {
	VehicleID string     `json:"vehicle_id"`
	OK        bool       `json:"ok"`
	Missing   []string   `json:"missing_signals,omitempty"`
	Stale     bool       `json:"stale,omitempty"`
	LastSeen  *time.Time `json:"last_seen,omitempty"`
}

// HealthReport is the GET /api/health response: the live `odo check`
// report (spec §6, shown on Settings → Data).
type HealthReport struct {
	OK       bool            `json:"ok"`
	Checked  time.Time       `json:"checked"`
	Vehicles []VehicleHealth `json:"vehicles"`
}

// staleAfter is the spec §6 threshold: data older than this and the
// vehicle not asleep is stale.
const staleAfter = 30 * time.Minute

// vehiclesHandler serves GET /api/vehicles: the configured vehicles
// merged with their live status from the store.
type vehiclesHandler struct{ api *API }

func (h vehiclesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if h.api.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "processed store not wired yet (ODO-28)")
		return
	}
	statuses, err := h.api.Store.LiveStatus(r.Context(), "")
	if err != nil {
		writeError(w, http.StatusBadGateway, "store: "+err.Error())
		return
	}
	byID := make(map[string]VehicleStatus, len(statuses))
	for _, s := range statuses {
		byID[s.VehicleID] = s
	}
	vehicles := make([]Vehicle, 0, len(h.api.Vehicles))
	for _, v := range h.api.Vehicles {
		st, ok := byID[v.ID]
		if !ok {
			st = VehicleStatus{VehicleID: v.ID, State: "no_data"}
		}
		vehicles = append(vehicles, Vehicle{
			ID:        v.ID,
			Name:      v.Name,
			Make:      v.Make,
			Accent:    v.Accent,
			UsableKWh: float64(v.UsableKWh),
			Status:    st,
			Stale:     isStale(st),
		})
	}
	writeJSON(w, http.StatusOK, vehicles)
}

// drivesHandler serves GET /api/drives: the drive list, filtered by
// vehicle_id (alias vehicle; "all" or empty = every vehicle) and an
// optional [from, to] date range (spec §6).
type drivesHandler struct{ api *API }

func (h drivesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if h.api.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "processed store not wired yet (ODO-28)")
		return
	}
	q, err := listQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	drives, err := h.api.Store.Drives(r.Context(), DriveQuery{VehicleID: q.VehicleID, From: q.From, To: q.To})
	if err != nil {
		writeError(w, http.StatusBadGateway, "store: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, drives)
}

// chargesHandler serves GET /api/charges: the charging-session list,
// filtered like drives (spec §6).
type chargesHandler struct{ api *API }

func (h chargesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if h.api.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "processed store not wired yet (ODO-28)")
		return
	}
	q, err := listQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	charges, err := h.api.Store.Charges(r.Context(), ChargeQuery{VehicleID: q.VehicleID, From: q.From, To: q.To})
	if err != nil {
		writeError(w, http.StatusBadGateway, "store: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, charges)
}

// batteryHandler serves GET /api/battery: the battery-health summary
// for one vehicle (vehicle_id is required — health is per car).
type batteryHandler struct{ api *API }

func (h batteryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if h.api.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "processed store not wired yet (ODO-28)")
		return
	}
	vehicleID := vehicleParam(r)
	if vehicleID == "" {
		writeError(w, http.StatusBadRequest, "vehicle_id is required")
		return
	}
	health, err := h.api.Store.Battery(r.Context(), vehicleID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "store: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, health)
}

// healthHandler serves GET /api/health: the live `odo check` report.
type healthHandler struct{ api *API }

func (h healthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if h.api.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "processed store not wired yet (ODO-28)")
		return
	}
	report, err := h.api.Store.Health(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "store: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// listQuery reads the shared list filters: vehicle_id (alias vehicle;
// "all" means every vehicle) and the optional from/to range. Times are
// ISO-8601 (spec §6); a bare date is accepted as UTC midnight.
func listQuery(r *http.Request) (struct {
	VehicleID string
	From, To  time.Time
}, error) {
	var out struct {
		VehicleID string
		From, To  time.Time
	}
	out.VehicleID = vehicleParam(r)
	if out.VehicleID == "all" {
		out.VehicleID = ""
	}
	q := r.URL.Query()
	var err error
	if s := q.Get("from"); s != "" {
		out.From, err = parseTime(s)
		if err != nil {
			return out, err
		}
	}
	if s := q.Get("to"); s != "" {
		out.To, err = parseTime(s)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// vehicleParam reads the vehicle selector: vehicle_id (the task's
// name) with vehicle (the spec's name) as an alias.
func vehicleParam(r *http.Request) string {
	if v := r.URL.Query().Get("vehicle_id"); v != "" {
		return v
	}
	return r.URL.Query().Get("vehicle")
}

// parseTime accepts ISO-8601 with offset (RFC 3339) or a bare date.
func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q: want ISO-8601, e.g. 2026-12-10 or 2026-12-10T14:30:00Z", s)
}

// isStale applies the spec §6 rule: last_seen more than 30 min old and
// the vehicle not asleep.
func isStale(s VehicleStatus) bool {
	if s.LastSeen == nil {
		return false
	}
	return time.Since(*s.LastSeen) > staleAfter && s.State != "asleep"
}

// requireGET reports 405 and returns false for non-GET/HEAD requests.
func requireGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method "+r.Method+" not allowed")
		return false
	}
	return true
}

// writeJSON sends v as the JSON response body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError sends a JSON error object.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
