// Package check implements ODO's Phase 0 health report — the engine
// behind `odo check` (spec §3.3, Plane ODO-31). It verifies that the
// stack ODO reads from is actually there and actually logging:
//
//  1. InfluxDB reachability + version (GET /health on 2.x, GET /ping
//     with the X-Influxdb-Version header on 1.x — spec §3.3.1),
//  2. Home Assistant API connectivity (GET /api/ with the bearer
//     token; the ODO-31 card asks for this explicitly),
//  3. retention — the 2.x bucket's retentionRules / the 1.x database's
//     retention policies; anything shorter than infinite is a red flag
//     (spec §3.3.4),
//  4. per-signal presence — for every mapped entity: point count over
//     the last 7 days, last timestamp, fields present (spec §3.3.2),
//     plus the location-fields check (latitude/longitude on the
//     device_tracker series, spec §3.3.3),
//  5. cadence — median and p90 gap between points for location,
//     odometer and soc, split driving vs parked by the gear entity
//     (spec §3.3.5).
//
// Run returns a CheckReport (the check-report.json payload); Write runs
// the report, writes it as JSON and prints the human table. The report
// is content, not an exception: unreachable servers land in Errors and
// flip OK, they do not make Run fail. Write returns an error only when
// the report itself could not be produced or written — an unhealthy
// report is reported through the returned error summary so `odo check`
// exits non-zero when the stack needs attention (the table and the JSON
// are on disk either way).
//
// The InfluxDB access lives behind the small influxBackend interface
// below, implemented here over plain net/http for both API versions so
// the package has no module dependencies. When internal/influx (ODO-29)
// lands, its Source can be adapted to influxBackend without touching
// the checks.
package check

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

const (
	// presenceWindow is spec §3.3.2: presence counts points over the
	// last 7 days.
	presenceWindow = 7 * 24 * time.Hour
	// staleAfter is the Gate 1 / spec §6 threshold: a required signal
	// whose newest point is older than this is stale (the car may be
	// asleep, which is fine — it is a warning, not a failure).
	staleAfter = 30 * time.Minute
	// httpTimeout bounds every call so `odo check` never hangs on a
	// dead host.
	httpTimeout = 15 * time.Second
	// rowsCap limits the 1.x row fetch (InfluxQL ORDER BY time DESC
	// LIMIT); the 2.x Flux query is windowed to presenceWindow instead.
	rowsCap = 5000
)

// cadenceSignals are the signals spec §3.3.5 measures cadence for.
var cadenceSignals = []string{"location", "odometer", "soc"}

// requiredSignals are the ✱ signals of spec §3.2 — v1 does not work
// without them; a missing one is a failure, an optional one degrades.
var requiredSignals = []string{"soc", "range", "odometer", "location", "gear", "charging_state"}

// ---------------------------------------------------------------- report

// CheckReport is the `odo check` result: the check-report.json payload
// (spec §3.3/§3.4). OK is the Gate 0 verdict — every dependency
// reachable, retention infinite, no required signal missing. Warnings
// do not flip OK; Errors do.
type CheckReport struct {
	OK        bool            `json:"ok"`
	CheckedAt time.Time       `json:"checked_at"`
	Influx    ComponentStatus `json:"influx"`
	HA        ComponentStatus `json:"ha"`
	Retention RetentionStatus `json:"retention"`
	Vehicles  []VehicleReport `json:"vehicles"`
	Warnings  []string        `json:"warnings,omitempty"`
	Errors    []string        `json:"errors,omitempty"`
}

// ComponentStatus is one dependency's reachability probe (spec §3.3.1):
// latency is the probe's wall time in milliseconds.
type ComponentStatus struct {
	Reachable bool    `json:"reachable"`
	Version   string  `json:"version,omitempty"`
	LatencyMS float64 `json:"latency_ms,omitempty"`
	Message   string  `json:"message,omitempty"` // human-readable failure
}

// RetentionStatus is the retention verdict (spec §3.3.4). Seconds is
// the retention in seconds; 0 means infinite. RedFlag marks a retention
// shorter than infinite — TeslaFi-style history needs years.
type RetentionStatus struct {
	Source   string `json:"source,omitempty"` // bucket or policy name
	Infinite bool   `json:"infinite"`
	Seconds  int64  `json:"retention_seconds,omitempty"`
	RedFlag  bool   `json:"red_flag,omitempty"`
	Version  string `json:"version,omitempty"`
	Message  string `json:"message,omitempty"`
}

// VehicleReport is one vehicle's line of the report: its mapped
// signals, the required ones that are missing, and staleness.
type VehicleReport struct {
	VehicleID string         `json:"vehicle_id"`
	Name      string         `json:"name,omitempty"`
	OK        bool           `json:"ok"`
	Signals   []SignalReport `json:"signals"`
	Missing   []string       `json:"missing_signals,omitempty"`
	Stale     bool           `json:"stale,omitempty"`
	LastSeen  *time.Time     `json:"last_seen,omitempty"`
}

// SignalReport is one mapped entity's presence + cadence (spec
// §3.3.2/§3.3.5). Status is "ok", "warn" or "fail".
type SignalReport struct {
	Signal   string     `json:"signal"`
	EntityID string     `json:"entity_id"`
	Required bool       `json:"required"`
	Present  bool       `json:"present"` // ≥1 point in the window
	Points   int        `json:"points"`  // distinct timestamps in the window
	LastSeen *time.Time `json:"last_seen,omitempty"`
	Fields   []string   `json:"fields,omitempty"`
	Status   string     `json:"status"`
	Cadence  *Cadence   `json:"cadence,omitempty"`
	Note     string     `json:"note,omitempty"`
}

// Cadence is the gap statistics for one signal, in minutes (spec
// §3.3.5). Driving/Parked are nil when the gear entity is unmapped or
// silent, so the report cannot claim a split it did not measure.
type Cadence struct {
	Points       int          `json:"points"`
	MedianMin    float64      `json:"median_min"`
	P90Min       float64      `json:"p90_min"`
	Driving      *CadenceSpan `json:"driving,omitempty"`
	Parked       *CadenceSpan `json:"parked,omitempty"`
	Unclassified int          `json:"unclassified_gaps,omitempty"`
}

// CadenceSpan is the driving- or parked-only half of a Cadence.
type CadenceSpan struct {
	Points    int     `json:"points"`
	MedianMin float64 `json:"median_min"`
	P90Min    float64 `json:"p90_min"`
}

// ---------------------------------------------------------------- Run

// Run performs every check and returns the report. It never fails on
// unhealthy infrastructure — that is report content (Errors, OK=false).
// A nil cfg or nil vehicles list is a programmer error.
func Run(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle) (*CheckReport, error) {
	if cfg == nil {
		return nil, errors.New("check: nil config")
	}
	if len(vehicles) == 0 {
		return nil, errors.New("check: no vehicles to check")
	}
	rep := &CheckReport{CheckedAt: time.Now().UTC()}
	in := newInflux(cfg)

	// 1. InfluxDB reachability + version (spec §3.3.1).
	influxOK := false
	ver, lat, err := in.Ping(ctx)
	if err != nil {
		rep.Influx = ComponentStatus{Message: err.Error()}
		rep.Errors = append(rep.Errors, fmt.Sprintf("influxdb %s unreachable: %v", cfg.Influx.URL, err))
	} else {
		influxOK = true
		rep.Influx = ComponentStatus{Reachable: true, Version: ver, LatencyMS: ms(lat)}
	}

	// 2. Home Assistant API connectivity (the ODO-31 card's check 2).
	haOK := false
	haver, halat, herr := pingHA(ctx, cfg)
	if herr != nil {
		rep.HA = ComponentStatus{Message: herr.Error()}
		rep.Errors = append(rep.Errors, fmt.Sprintf("home assistant %s: %v", cfg.HA.URL, herr))
	} else {
		haOK = true
		rep.HA = ComponentStatus{Reachable: true, Version: haver, LatencyMS: ms(halat)}
	}

	// 3. Retention (spec §3.3.4). Only meaningful when Influx answers.
	if influxOK {
		name, seconds, rerr := in.Retention(ctx)
		if rerr != nil {
			rep.Retention.Message = rerr.Error()
			rep.Errors = append(rep.Errors, fmt.Sprintf("retention query failed: %v", rerr))
		} else {
			rep.Retention = RetentionStatus{
				Source: name, Seconds: seconds,
				Infinite: seconds <= 0, RedFlag: seconds > 0,
			}
			if seconds > 0 {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf(
					"retention %s = %s — shorter than infinite is a red flag (spec §3.3.4)",
					name, time.Duration(seconds*int64(time.Second))))
			}
		}
	} else {
		rep.Retention.Message = "skipped — influxdb unreachable"
	}

	// 4+5. Per-signal presence, location fields and cadence. Without
	// Influx every query would fail identically, so the signal checks
	// are skipped as one line instead of N.
	if influxOK {
		for _, v := range vehicles {
			vr, _, qerrs := vehicleReport(ctx, in, cfg, v)
			rep.Vehicles = append(rep.Vehicles, vr)
			for _, e := range qerrs {
				rep.Errors = append(rep.Errors, e)
			}
		}
	} else {
		rep.Errors = append(rep.Errors, "signal presence and cadence checks skipped — influxdb unreachable")
	}

	// Gate 0 verdict (spec §3.4): everything reachable, retention
	// infinite, no required signal missing.
	rep.OK = influxOK && haOK &&
		rep.Retention.Infinite && rep.Retention.Source != "" &&
		len(rep.Errors) == 0
	for i := range rep.Vehicles {
		v := &rep.Vehicles[i]
		v.OK = len(v.Missing) == 0
		if !v.OK {
			rep.OK = false
		}
	}
	return rep, nil
}

// vehicleReport checks one vehicle's mapped signals: presence per
// entity, the location-fields check, staleness and (for location,
// odometer, soc) the cadence split by the gear entity. It also returns
// the raw rows per entity_id tag for callers that need them.
func vehicleReport(ctx context.Context, in influxBackend, cfg *config.Config, v config.Vehicle) (VehicleReport, map[string][]Row, []string) {
	vr := VehicleReport{VehicleID: v.ID, Name: v.Name}
	rowsByEntity := map[string][]Row{}
	var queryErrs []string
	// Signals in a stable order: required first (spec §3.2 order),
	// then the rest alphabetically, so the table reads the same every
	// run.
	names := make([]string, 0, len(v.Signals))
	seen := map[string]bool{}
	for _, rs := range requiredSignals {
		if id, ok := v.Signals[rs]; ok && id != "" && !seen[rs] {
			names = append(names, rs)
			seen[rs] = true
		}
	}
	rest := make([]string, 0)
	for s := range v.Signals {
		if !seen[s] {
			rest = append(rest, s)
		}
	}
	sort.Strings(rest)
	names = append(names, rest...)

	needCadence := map[string]bool{}
	for _, s := range cadenceSignals {
		needCadence[s] = true
	}

	var lastSeen time.Time
	for _, s := range names {
		entityID := v.Signals[s]
		sr := SignalReport{
			Signal: s, EntityID: entityID,
			Required: isRequired(s), Status: "fail",
		}
		rows, err := in.Rows(ctx, cfg.Influx.Bucket, entityTag(entityID), presenceWindow)
		if err != nil {
			sr.Note = err.Error()
			// A required signal we could not query is a failure, not a
			// pass: the verdict must not stay OK on an unanswerable
			// check (found live against influxdb 2.7, 2026-12-10).
			if sr.Required {
				vr.Missing = append(vr.Missing, s)
				queryErrs = append(queryErrs, fmt.Sprintf("%s: query for %s (%s): %v", v.ID, s, entityID, err))
			}
			vr.Signals = append(vr.Signals, sr)
			continue
		}
		rowsByEntity[entityID] = rows
		times, fields := summarize(rows)
		sr.Points = len(times)
		sr.Fields = fields
		if len(times) > 0 {
			sr.Present = true
			lt := times[len(times)-1]
			sr.LastSeen = &lt
			if lt.After(lastSeen) {
				lastSeen = lt
			}
			switch {
			case s == "location":
				// spec §3.3.3: latitude/longitude must be fields on the
				// device_tracker series; missing means HA's
				// ignore_attributes is stripping them (Phase 1).
				if !hasField(fields, "latitude") || !hasField(fields, "longitude") {
					sr.Status = "warn"
					sr.Note = "latitude/longitude fields missing — ignore_attributes may be stripping them (spec §3.3.3, Phase 1)"
				} else {
					sr.Status = "ok"
				}
			case sr.Present:
				sr.Status = "ok"
			}
			if time.Since(lt) > staleAfter {
				if sr.Status == "ok" {
					sr.Status = "warn"
				}
				sr.Note = appendNote(sr.Note, fmt.Sprintf("last point %s old (> %s) — car asleep?", lt.Format(time.RFC3339), staleAfter))
				vr.Stale = true
			}
		} else {
			sr.Note = fmt.Sprintf("no points in the last %s", presenceWindow)
			if sr.Required {
				vr.Missing = append(vr.Missing, s)
			}
		}
		vr.Signals = append(vr.Signals, sr)
	}
	// Cadence (spec §3.3.5) for location/odometer/soc, split driving
	// vs parked by the gear entity's series through the vehicle's
	// gear_map. Needs the gear rows, so it runs after the loop.
	gearRows := rowsByEntity[v.Signals["gear"]]
	for i := range vr.Signals {
		sr := &vr.Signals[i]
		if needCadence[sr.Signal] && sr.Present {
			sr.Cadence = cadenceOf(rowsByEntity[sr.EntityID], gearRows, v.GearMap)
		}
	}
	if !lastSeen.IsZero() {
		vr.LastSeen = &lastSeen
	}
	return vr, rowsByEntity, queryErrs
}

// Write runs the report, writes it as JSON to reportPath and prints the
// human-readable table to out (spec §3.3: "printing a table and writing
// check-report.json"). This is the seam cmd/odo's app.check points at.
// It returns an error only when the report could not be produced or
// written, or when the report is unhealthy — the summary lists the
// problems so `odo check` exits non-zero when the stack needs attention.
func Write(ctx context.Context, cfg *config.Config, vehicles []config.Vehicle, reportPath string, out io.Writer) error {
	rep, err := Run(ctx, cfg, vehicles)
	if err != nil {
		return err
	}
	if reportPath != "" {
		if dir := filepath.Dir(reportPath); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("check: create report dir: %w", err)
			}
		}
		data, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			return fmt.Errorf("check: marshal report: %w", merr)
		}
		if werr := os.WriteFile(reportPath, append(data, '\n'), 0o644); werr != nil {
			return fmt.Errorf("check: write %s: %w", reportPath, werr)
		}
	}
	formatTable(rep, out)
	if rep.OK {
		return nil
	}
	problems := append(append([]string{}, rep.Errors...), retentionProblems(rep)...)
	if len(problems) == 0 {
		for _, v := range rep.Vehicles {
			for _, s := range v.Signals {
				if s.Required && !s.Present {
					problems = append(problems, fmt.Sprintf("%s: required signal %s missing", v.VehicleID, s.Signal))
				}
			}
		}
	}
	if len(problems) == 0 {
		problems = append(problems, "report is not OK — see warnings")
	}
	return fmt.Errorf("check: %d problem(s): %s", len(problems), strings.Join(problems, "; "))
}

func retentionProblems(rep *CheckReport) []string {
	var out []string
	if !rep.Influx.Reachable {
		out = append(out, "influxdb unreachable")
	}
	if !rep.HA.Reachable {
		out = append(out, "home assistant unreachable")
	}
	if rep.Retention.Source == "" && rep.Influx.Reachable {
		out = append(out, "retention unknown: "+rep.Retention.Message)
	}
	return out
}

// ---------------------------------------------------------------- table

func formatTable(rep *CheckReport, out io.Writer) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "ODO check — %s\n", rep.CheckedAt.Local().Format("2006-01-02 15:04 MST"))
	influxLine := "InfluxDB"
	if rep.Influx.Version != "" {
		influxLine += " (" + rep.Influx.Version + ")"
	}
	fmt.Fprintf(w, "  %s: %s", influxLine, statusWord(rep.Influx.Reachable))
	if rep.Influx.Reachable {
		fmt.Fprintf(w, "  %.0f ms", rep.Influx.LatencyMS)
	}
	if rep.Influx.Message != "" {
		fmt.Fprintf(w, "  — %s", rep.Influx.Message)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  Home Assistant: %s", statusWord(rep.HA.Reachable))
	if rep.HA.Reachable {
		fmt.Fprintf(w, "  %.0f ms", rep.HA.LatencyMS)
	}
	if rep.HA.Message != "" {
		fmt.Fprintf(w, "  — %s", rep.HA.Message)
	}
	fmt.Fprintln(w)
	ret := "Retention"
	if rep.Retention.Source != "" {
		ret += " (" + rep.Retention.Source + ")"
	}
	if rep.Retention.Source != "" {
		if rep.Retention.Infinite {
			fmt.Fprintf(w, "  %s: infinite %s\n", ret, statusWord(true))
		} else {
			fmt.Fprintf(w, "  %s: %s — RED FLAG %s\n", ret,
				time.Duration(rep.Retention.Seconds*int64(time.Second)), statusWord(false))
		}
	} else if rep.Retention.Message != "" {
		fmt.Fprintf(w, "  Retention: %s\n", rep.Retention.Message)
	}
	for _, v := range rep.Vehicles {
		fmt.Fprintf(w, "\n%s\n", v.VehicleID)
		fmt.Fprintln(w, "  SIGNAL           STATUS  ENTITY                              7D POINTS  LAST SEEN          CADENCE p50/p90 (min)")
		for _, s := range v.Signals {
			cad := "—"
			if s.Cadence != nil {
				cad = fmt.Sprintf("%.1f / %.1f", s.Cadence.MedianMin, s.Cadence.P90Min)
				if s.Cadence.Driving != nil {
					cad += fmt.Sprintf("  (driving %.1f/%.1f, parked %.1f/%.1f)",
						s.Cadence.Driving.MedianMin, s.Cadence.Driving.P90Min,
						s.Cadence.Parked.MedianMin, s.Cadence.Parked.P90Min)
				}
			}
			seen := "—"
			if s.LastSeen != nil {
				seen = s.LastSeen.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(w, "  %-14s %-5s  %-33s %-10d %-18s %s\n",
				s.Signal, statusMark(s.Status), s.EntityID, s.Points, seen, cad)
		}
	}
	if len(rep.Warnings) > 0 {
		fmt.Fprintln(w)
		for _, wn := range rep.Warnings {
			fmt.Fprintf(w, "warning: %s\n", wn)
		}
	}
	if len(rep.Errors) > 0 {
		fmt.Fprintln(w)
		for _, e := range rep.Errors {
			fmt.Fprintf(w, "error: %s\n", e)
		}
	}
	verdict := "FAIL"
	if rep.OK {
		verdict = "OK"
	}
	fmt.Fprintf(w, "\nverdict: %s\n", verdict)
	w.Flush()
}

func statusWord(ok bool) string {
	if ok {
		return "✅ reachable"
	}
	return "❌ unreachable"
}

func statusMark(status string) string {
	switch status {
	case "ok":
		return "✅"
	case "warn":
		return "⚠️"
	default:
		return "❌"
	}
}

// ---------------------------------------------------------------- influx

// Row is one field of one point, normalized across the two API
// versions: Time from the series timestamp, Field the _field key
// ("value", "state", an attribute name…), Value the raw value as text.
type Row struct {
	Time  time.Time
	Field string
	Value string
}

// influxBackend is the slice of InfluxDB the check needs. newInflux
// returns the HTTP implementation for cfg.Influx.Version (1 or 2);
// tests inject fakes, and ODO-29's internal/influx.Source can be
// adapted to this interface later.
type influxBackend interface {
	// Ping reports the server version (spec §3.3.1).
	Ping(ctx context.Context) (version string, latency time.Duration, err error)
	// Retention reports the raw bucket's retention: a name and a
	// duration in seconds; 0 means infinite (spec §3.3.4).
	Retention(ctx context.Context) (name string, seconds int64, err error)
	// Rows returns the series points for one entity_id tag over the
	// window, oldest first.
	Rows(ctx context.Context, bucket, entityID string, window time.Duration) ([]Row, error)
}

func newInflux(cfg *config.Config) influxBackend {
	if cfg.Influx.Version == 1 {
		return &influxV1{cfg: cfg}
	}
	return &influxV2{cfg: cfg}
}

func ms(d time.Duration) float64 {
	return float64(d.Nanoseconds()) / 1e6
}

func isRequired(s string) bool {
	for _, r := range requiredSignals {
		if r == s {
			return true
		}
	}
	return false
}

// entityTag maps an HA entity_id to the InfluxDB entity_id tag: the id
// without its domain (spec §3.3: sensor.tesla_odometer → tesla_odometer).
func entityTag(entityID string) string {
	if i := strings.Index(entityID, "."); i >= 0 {
		return entityID[i+1:]
	}
	return entityID
}

// ---------------------------------------------------------------- 2.x

type influxV2 struct{ cfg *config.Config }

func (in *influxV2) client() *http.Client { return &http.Client{Timeout: httpTimeout} }

func (in *influxV2) auth(req *http.Request) {
	if in.cfg.Influx.Token != "" {
		req.Header.Set("Authorization", "Token "+in.cfg.Influx.Token)
	}
}

// Ping is spec §3.3.1's 2.x probe: GET /health, version from the body.
func (in *influxV2) Ping(ctx context.Context) (string, time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(in.cfg.Influx.URL, "/")+"/health", nil)
	if err != nil {
		return "", 0, err
	}
	in.auth(req)
	resp, err := in.client().Do(req)
	if err != nil {
		return "", time.Since(start), err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Since(start), fmt.Errorf("GET /health: %s", resp.Status)
	}
	var h struct {
		Version string `json:"version"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &h)
	return h.Version, time.Since(start), nil
}

// Retention reads the bucket's retentionRules (spec §3.3.4, 2.x).
func (in *influxV2) Retention(ctx context.Context) (string, int64, error) {
	q := url.Values{}
	if in.cfg.Influx.Org != "" {
		q.Set("org", in.cfg.Influx.Org)
	}
	endpoint := strings.TrimRight(in.cfg.Influx.URL, "/") + "/api/v2/buckets"
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	in.auth(req)
	resp, err := in.client().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("GET /api/v2/buckets: %s", resp.Status)
	}
	var out struct {
		Buckets []struct {
			Name           string `json:"name"`
			RetentionRules []struct {
				Type         string `json:"type"`
				EverySeconds int64  `json:"everySeconds"`
			} `json:"retentionRules"`
		} `json:"buckets"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", 0, fmt.Errorf("parse buckets response: %w", err)
	}
	for _, b := range out.Buckets {
		if b.Name != in.cfg.Influx.Bucket {
			continue
		}
		// An expire rule with everySeconds 0 is infinite retention;
		// no expire rule at all is also infinite.
		for _, r := range b.RetentionRules {
			if r.Type == "expire" && r.EverySeconds > 0 {
				return b.Name, r.EverySeconds, nil
			}
		}
		return b.Name, 0, nil
	}
	return "", 0, fmt.Errorf("bucket %q not found in org %q", in.cfg.Influx.Bucket, in.cfg.Influx.Org)
}

// Rows runs the presence window as a Flux query (spec §3.3.2's 2.x
// shape, widened to keep every field so the location-fields and
// cadence checks work off one query per entity).
func (in *influxV2) Rows(ctx context.Context, bucket, entityID string, window time.Duration) ([]Row, error) {
	// start must be NEGATIVE: a positive Flux duration offset is
	// relative to now and lands in the future ("cannot query an empty
	// range" — caught live against influxdb 2.7.12, 2026-12-10).
	flux := fmt.Sprintf("from(bucket:%q) |> range(start:-%dms) |> filter(fn:(r) => r.entity_id == %q)",
		bucket, window.Milliseconds(), entityID)
	q := url.Values{}
	if in.cfg.Influx.Org != "" {
		q.Set("org", in.cfg.Influx.Org)
	}
	endpoint := strings.TrimRight(in.cfg.Influx.URL, "/") + "/api/v2/query"
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	// The 2.x query API takes a JSON envelope ({"query": ..., "type":
	// "flux"}) — raw Flux in the body is rejected. The answer comes back
	// as annotated CSV either way.
	payload, err := json.Marshal(map[string]any{"query": flux, "type": "flux"})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	in.auth(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := in.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("flux query: %s: %s", resp.Status, firstLine(string(body)))
	}
	return parseFluxCSV(body)
}

// parseFluxCSV reads an annotated-CSV Flux response. Annotation lines
// start with '#'; the first non-annotation line is the header. Values
// are read per row by the row's _field name, falling back to a "_value"
// column, so both result shapes parse.
func parseFluxCSV(body []byte) ([]Row, error) {
	lines := strings.Split(string(body), "\n")
	data := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimRight(l, "\r")
		if strings.HasPrefix(l, "#") || strings.TrimSpace(l) == "" {
			continue
		}
		data = append(data, l)
	}
	if len(data) == 0 {
		return nil, nil // empty result: zero rows, not an error
	}
	r := csv.NewReader(strings.NewReader(strings.Join(data, "\n")))
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parse flux csv: %w", err)
	}
	if len(records) == 0 {
		return nil, nil
	}
	header := records[0]
	col := map[string]int{}
	for i, h := range header {
		if h != "" {
			col[h] = i
		}
	}
	_, okT := col["_time"]
	if !okT {
		_, okT = col["time"]
	}
	_, okF := col["_field"]
	if !okT || !okF {
		return nil, errors.New("flux csv: missing _time/_field columns")
	}
	var rows []Row
	for _, rec := range records[1:] {
		get := func(name string) string {
			if i, ok := col[name]; ok && i < len(rec) {
				return rec[i]
			}
			return ""
		}
		ts, err := time.Parse(time.RFC3339Nano, get("_time"))
		if err != nil {
			if t2, err2 := time.Parse("2006-01-02 15:04:05.000000000 -0700 MST", get("_time")); err2 == nil {
				ts = t2
			} else {
				continue // unparseable timestamp: skip the row
			}
		}
		field := get("_field")
		value := ""
		if field != "" {
			value = get(field)
		}
		if value == "" {
			value = get("_value")
		}
		rows = append(rows, Row{Time: ts, Field: field, Value: value})
	}
	return rows, nil
}

// ---------------------------------------------------------------- 1.x

// influxV1 speaks InfluxQL over the /query endpoint. Authentication:
// config carries no user/password fields, so a token of the form
// "user:password" is split into u/p params; a bare token is sent as
// u=<token> with no password (some 1.x setups run without auth, and
// HA's own integration is 2.x — 1.x is the fallback path).
type influxV1 struct{ cfg *config.Config }

func (in *influxV1) queryURL(q string) string {
	vals := url.Values{"q": []string{q}}
	if in.cfg.Influx.Bucket != "" {
		vals.Set("db", in.cfg.Influx.Bucket)
	}
	if in.cfg.Influx.Token != "" {
		if u, p, ok := strings.Cut(in.cfg.Influx.Token, ":"); ok {
			vals.Set("u", u)
			vals.Set("p", p)
		} else {
			vals.Set("u", in.cfg.Influx.Token)
		}
	}
	return strings.TrimRight(in.cfg.Influx.URL, "/") + "/query?" + vals.Encode()
}

func (in *influxV1) query(ctx context.Context, q string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.queryURL(q), nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: httpTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("influx query: %s: %s", resp.Status, firstLine(string(body)))
	}
	// 1.x reports query errors with HTTP 200 and an "error" key.
	var probe struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Error != "" {
		return nil, errors.New(probe.Error)
	}
	return body, nil
}

// Ping is spec §3.3.1's 1.x probe: GET /ping, version from the
// X-Influxdb-Version response header.
func (in *influxV1) Ping(ctx context.Context) (string, time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(in.cfg.Influx.URL, "/")+"/ping", nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := (&http.Client{Timeout: httpTimeout}).Do(req)
	if err != nil {
		return "", time.Since(start), err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode >= 300 {
		return "", time.Since(start), fmt.Errorf("GET /ping: %s", resp.Status)
	}
	return resp.Header.Get("X-Influxdb-Version"), time.Since(start), nil
}

// Retention runs SHOW RETENTION POLICIES and picks the default policy's
// duration (spec §3.3.4, 1.x); "0s" is infinite.
func (in *influxV1) Retention(ctx context.Context) (string, int64, error) {
	db := in.cfg.Influx.Bucket
	if db == "" {
		db = "autogen"
	}
	body, err := in.query(ctx, fmt.Sprintf("SHOW RETENTION POLICIES ON %q", db))
	if err != nil {
		return "", 0, err
	}
	var out struct {
		Results []struct {
			Series []struct {
				Columns []string        `json:"columns"`
				Values  [][]interface{} `json:"values"`
			} `json:"series"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", 0, fmt.Errorf("parse retention response: %w", err)
	}
	for _, res := range out.Results {
		for _, s := range res.Series {
			for _, row := range s.Values {
				name, seconds := "", int64(0)
				for i, c := range s.Columns {
					if i >= len(row) {
						continue
					}
					switch c {
					case "name":
						name, _ = row[i].(string)
					case "duration":
						seconds = parseInfluxDuration(fmt.Sprint(row[i]))
					case "default":
						if b, ok := row[i].(bool); ok && b {
							// default policy wins; keep scanning for others
							return name, seconds, nil
						}
					}
				}
			}
		}
	}
	return "", 0, fmt.Errorf("no retention policies found on database %q", db)
}

// Rows fetches the entity's series for the window (spec §3.3.2's 1.x
// shape: query by the entity_id tag across all measurements), newest
// first capped at rowsCap, returned oldest first.
func (in *influxV1) Rows(ctx context.Context, bucket, entityID string, window time.Duration) ([]Row, error) {
	q := fmt.Sprintf("SELECT * FROM /.*/ WHERE \"entity_id\"='%s' AND time > now() - %ds ORDER BY time DESC LIMIT %d",
		escapeSQL(entityID), int64(window.Seconds()), rowsCap)
	body, err := in.query(ctx, q)
	if err != nil {
		return nil, err
	}
	var out struct {
		Results []struct {
			Series []struct {
				Columns []string        `json:"columns"`
				Values  [][]interface{} `json:"values"`
			} `json:"series"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse query response: %w", err)
	}
	var rows []Row
	for _, res := range out.Results {
		for _, s := range res.Series {
			timeIdx := -1
			for i, c := range s.Columns {
				if c == "time" {
					timeIdx = i
					break
				}
			}
			if timeIdx < 0 {
				continue
			}
			for _, rec := range s.Values {
				if timeIdx >= len(rec) {
					continue
				}
				ts, ok := parseInfluxTime(rec[timeIdx])
				if !ok {
					continue
				}
				for i, c := range s.Columns {
					if i == timeIdx || i >= len(rec) || rec[i] == nil {
						continue
					}
					rows = append(rows, Row{Time: ts, Field: c, Value: fmt.Sprint(rec[i])})
				}
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	return rows, nil
}

// parseInfluxDuration reads an InfluxQL duration ("0s", "168h0m0s").
func parseInfluxDuration(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if d, err := time.ParseDuration(s); err == nil {
		return int64(d.Seconds())
	}
	// Bare numbers are seconds in SHOW RETENTION POLICIES output.
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f)
	}
	return 0
}

func parseInfluxTime(v interface{}) (time.Time, bool) {
	switch t := v.(type) {
	case string:
		ts, err := time.Parse(time.RFC3339Nano, t)
		return ts, err == nil
	case float64:
		return time.Unix(int64(t), 0).UTC(), true
	}
	return time.Time{}, false
}

func escapeSQL(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return strings.TrimSpace(s)
}

// ---------------------------------------------------------------- HA

// pingHA verifies the Home Assistant API answers with the configured
// token (GET /api/). The version, when HA includes one, is reported.
func pingHA(ctx context.Context, cfg *config.Config) (version string, latency time.Duration, err error) {
	start := time.Now()
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.HA.URL, "/")+"/api/", nil)
	if rerr != nil {
		return "", 0, rerr
	}
	if cfg.HA.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.HA.Token)
	}
	resp, derr := (&http.Client{Timeout: httpTimeout}).Do(req)
	if derr != nil {
		return "", time.Since(start), derr
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return "", time.Since(start), fmt.Errorf("HA rejected the token (%s) — check ODO_HA_TOKEN", resp.Status)
	case resp.StatusCode != http.StatusOK:
		return "", time.Since(start), fmt.Errorf("GET /api/: %s", resp.Status)
	}
	var h struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(body, &h)
	return h.Version, time.Since(start), nil
}

// ---------------------------------------------------------------- stats

// summarize splits rows into sorted distinct timestamps and the sorted
// distinct field names (spec §3.3.2: point count, last timestamp,
// fields present).
func summarize(rows []Row) (times []time.Time, fields []string) {
	seenT := map[int64]bool{}
	seenF := map[string]bool{}
	for _, r := range rows {
		if !seenT[r.Time.UnixNano()] {
			seenT[r.Time.UnixNano()] = true
			times = append(times, r.Time)
		}
		if r.Field != "" && !seenF[r.Field] {
			seenF[r.Field] = true
			fields = append(fields, r.Field)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	sort.Strings(fields)
	return times, fields
}

func hasField(fields []string, want string) bool {
	for _, f := range fields {
		if f == want {
			return true
		}
	}
	return false
}

func appendNote(note, s string) string {
	if note == "" {
		return s
	}
	return note + "; " + s
}

// cadenceOf computes the gap statistics for one signal's rows (spec
// §3.3.5). gearRows (may be nil/empty) provide the driving/parked
// split via the vehicle's gear_map; gaps whose gear state is unknown
// or missing are counted in Unclassified.
func cadenceOf(rows []Row, gearRows []Row, gearMap map[string][]string) *Cadence {
	times, _ := summarize(rows)
	if len(times) < 2 {
		return &Cadence{Points: len(times)}
	}
	gear := gearClassifier(gearMap)
	classify := func(t time.Time) string {
		if len(gearRows) == 0 {
			return ""
		}
		return gear(stateAt(gearRows, t))
	}
	var all, driving, parked []float64
	unclassified := 0
	for i := 1; i < len(times); i++ {
		gapMin := times[i].Sub(times[i-1]).Minutes()
		all = append(all, gapMin)
		switch classify(times[i-1]) {
		case "drive":
			driving = append(driving, gapMin)
		case "park":
			parked = append(parked, gapMin)
		default:
			unclassified++
		}
	}
	c := &Cadence{
		Points:       len(times),
		MedianMin:    percentile(all, 0.5),
		P90Min:       percentile(all, 0.9),
		Unclassified: unclassified,
	}
	if len(driving) > 0 {
		c.Driving = &CadenceSpan{Points: len(driving), MedianMin: percentile(driving, 0.5), P90Min: percentile(driving, 0.9)}
	}
	if len(parked) > 0 {
		c.Parked = &CadenceSpan{Points: len(parked), MedianMin: percentile(parked, 0.5), P90Min: percentile(parked, 0.9)}
	}
	return c
}

// gearClassifier maps raw gear state strings (case-insensitive) to
// "drive" or "park" using the vehicle's gear_map (spec §3.5:
// canonical state → raw strings). Unknown raws map to "".
func gearClassifier(gearMap map[string][]string) func(raw string) string {
	if len(gearMap) == 0 {
		return func(string) string { return "" }
	}
	rawToClass := map[string]string{}
	for canonical, raws := range gearMap {
		class := ""
		switch canonical {
		case "drive", "reverse":
			class = "drive"
		case "park", "parked", "neutral":
			class = "park"
		}
		if class == "" {
			continue
		}
		for _, raw := range raws {
			rawToClass[strings.ToLower(strings.TrimSpace(raw))] = class
		}
	}
	return func(raw string) string { return rawToClass[strings.ToLower(strings.TrimSpace(raw))] }
}

// stateAt returns the gear state in effect at t: the newest gear row
// with Time ≤ t. gearRows must be sorted oldest first.
func stateAt(gearRows []Row, t time.Time) string {
	state := ""
	for _, r := range gearRows {
		if r.Time.After(t) {
			break
		}
		if r.Field == "state" || r.Field == "value" {
			state = r.Value
		}
	}
	return state
}

// percentile is the nearest-rank percentile of a sorted-or-not slice.
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	idx := int(math.Ceil(p*float64(len(s)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}
