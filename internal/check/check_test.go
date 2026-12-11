package check

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// ---------------------------------------------------------------- fakes

// fakeHA serves GET /api/ the way Home Assistant does: 200 with a JSON
// body for the expected bearer token, the given status otherwise.
func fakeHA(t *testing.T, token string, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			http.Error(w, `{"message":"unauthorized"}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"version":"2026.10.1","message":"API running."}`)
	}))
}

// v2fake is a minimal InfluxDB 2.x: /health, /api/v2/buckets (with
// configurable retention rules) and /api/v2/query answering Flux CSV
// from an entity_id → rows map.
type v2fake struct {
	entities map[string][]Row
	rules    []map[string]any // retentionRules of the raw bucket
	queryErr bool             // answer /api/v2/query with 500
	queries  []string
}

func fakeInfluxV2(t *testing.T, f *v2fake) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"version":"2.7.11","message":"ready for service"}`)
		case "/api/v2/buckets":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"buckets":[{"name":"home_assistant","retentionRules":%s}]}`, jsonOf(f.rules))
		case "/api/v2/query":
			if f.queryErr {
				http.Error(w, `{"code":"internal error","message":"boom"}`, http.StatusInternalServerError)
				return
			}
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var env struct {
				Query string `json:"query"`
			}
			flux := string(body)
			if json.Unmarshal(body, &env) == nil {
				flux = env.Query
			}
			f.queries = append(f.queries, flux)
			id := fluxEntityID(flux)
			w.Header().Set("Content-Type", "application/csv")
			fmt.Fprint(w, fluxCSV(f.entities[id]))
		default:
			http.NotFound(w, r)
		}
	}))
}

func fluxEntityID(flux string) string {
	const marker = `r.entity_id == "`
	i := strings.Index(flux, marker)
	if i < 0 {
		return ""
	}
	rest := flux[i+len(marker):]
	if j := strings.Index(rest, `"`); j >= 0 {
		return rest[:j]
	}
	return ""
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// fluxCSV renders rows the way a Flux query answers: one _value column,
// one _field column naming the row's field.
func fluxCSV(rows []Row) string {
	var b strings.Builder
	b.WriteString("result,table,_start,_stop,_time,_value,_field,entity_id\n")
	for _, r := range rows {
		fmt.Fprintf(&b, ",0,%s,%s,%s,%s,%s,\n",
			r.Time.Add(-time.Hour).UTC().Format(time.RFC3339Nano),
			r.Time.UTC().Format(time.RFC3339Nano),
			r.Time.UTC().Format(time.RFC3339Nano),
			r.Value, r.Field)
	}
	return b.String()
}

// v1fake is a minimal InfluxDB 1.x: /ping with the version header and
// /query answering InfluxQL JSON (SHOW RETENTION POLICIES or SELECT).
type v1fake struct {
	policies [][]any // rows of SHOW RETENTION POLICIES output
	rows     [][]any // values rows of the SELECT * answer
	queries  []string
}

func fakeInfluxV1(t *testing.T, f *v1fake) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			w.Header().Set("X-Influxdb-Version", "1.8.10")
			fmt.Fprint(w, `{}`)
		case "/query":
			q := r.URL.Query().Get("q")
			f.queries = append(f.queries, q)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(q, "SHOW RETENTION POLICIES") {
				fmt.Fprintf(w, `{"results":[{"statement_id":0,"series":[{"name":"retention_policies","columns":["name","duration","default"],"values":%s}]}]}`, jsonOf(f.policies))
				return
			}
			fmt.Fprintf(w, `{"results":[{"statement_id":0,"series":[{"columns":["time","value"],"values":%s}]}]}`, jsonOf(f.rows))
		default:
			http.NotFound(w, r)
		}
	}))
}

// ---------------------------------------------------------------- setup

func testVehicle() config.Vehicle {
	return config.Vehicle{
		ID: "tesla", Name: "Tesla",
		Signals: map[string]string{
			"soc":            "sensor.tesla_soc",
			"range":          "sensor.tesla_range",
			"odometer":       "sensor.tesla_odometer",
			"location":       "device_tracker.tesla_location",
			"gear":           "sensor.tesla_gear",
			"charging_state": "sensor.tesla_charging",
		},
		GearMap: map[string][]string{"drive": {"D", "drive"}, "park": {"P", "park"}},
	}
}

// greenRows is a healthy series set: every required entity has recent
// points; location carries latitude/longitude.
func greenRows() map[string][]Row {
	now := time.Now().UTC().Truncate(time.Second)
	row := func(d time.Duration, field, value string) Row {
		return Row{Time: now.Add(-d), Field: field, Value: value}
	}
	return map[string][]Row{
		"tesla_soc":      {row(2*time.Minute, "value", "81"), row(12*time.Minute, "value", "82")},
		"tesla_range":    {row(2*time.Minute, "value", "240")},
		"tesla_odometer": {row(2*time.Minute, "value", "12345")},
		"tesla_location": {row(time.Minute, "latitude", "33.1"), row(time.Minute, "longitude", "-117.2")},
		"tesla_gear":     {row(20*time.Minute, "state", "P")},
		"tesla_charging": {row(3*time.Minute, "state", "Disconnected")},
	}
}

func testCfg(influxURL, haURL string, version int) *config.Config {
	return &config.Config{
		HA:     config.HA{URL: haURL, Token: "ha-token"},
		Influx: config.Influx{Version: version, URL: influxURL, Token: "it-token", Org: "home", Bucket: "home_assistant"},
	}
}

// ---------------------------------------------------------------- Run

func TestRunAllGreenV2(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	f := &v2fake{entities: greenRows()}
	in := fakeInfluxV2(t, f)
	defer in.Close()

	rep, err := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !rep.OK {
		t.Errorf("want OK, got errors=%v warnings=%v", rep.Errors, rep.Warnings)
	}
	if !rep.Influx.Reachable || rep.Influx.Version != "2.7.11" || rep.Influx.LatencyMS <= 0 {
		t.Errorf("influx status = %+v", rep.Influx)
	}
	if !rep.HA.Reachable || rep.HA.Version != "2026.10.1" {
		t.Errorf("HA status = %+v", rep.HA)
	}
	if !rep.Retention.Infinite || rep.Retention.RedFlag || rep.Retention.Source != "home_assistant" {
		t.Errorf("retention = %+v", rep.Retention)
	}
	if len(rep.Vehicles) != 1 {
		t.Fatalf("vehicles = %d", len(rep.Vehicles))
	}
	v := rep.Vehicles[0]
	if !v.OK || len(v.Missing) != 0 || v.Stale {
		t.Errorf("vehicle = %+v", v)
	}
	for _, s := range v.Signals {
		if !s.Present || s.Status != "ok" {
			t.Errorf("signal %s = %+v", s.Signal, s)
		}
	}
	// Cadence on the §3.3.5 signals, gear split available.
	for _, name := range cadenceSignals {
		s := signalOf(v, name)
		if s.Cadence == nil || s.Cadence.Points == 0 {
			t.Errorf("signal %s cadence = %+v", name, s.Cadence)
		}
	}
	if s := signalOf(v, "soc"); s.Cadence == nil || s.Cadence.Parked == nil {
		t.Error("soc cadence missing the parked split (gear series is P)")
	}
	// One Flux query per entity, windowed to 7 days.
	if len(f.queries) != len(greenRows()) {
		t.Errorf("flux queries = %d, want %d", len(f.queries), len(greenRows()))
	}
	for _, q := range f.queries {
		if !strings.Contains(q, `from(bucket:"home_assistant")`) || !strings.Contains(q, "range(start:") {
			t.Errorf("unexpected flux: %s", q)
		}
	}
}

func TestRunV1Mode(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	now := time.Now().UTC()
	f := &v1fake{
		policies: [][]any{{"autogen", "0s", true}},
		rows: [][]any{
			{now.Add(-2 * time.Minute).Format(time.RFC3339Nano), float64(81)},
			{now.Add(-12 * time.Minute).Format(time.RFC3339Nano), float64(82)},
		},
	}
	in := fakeInfluxV1(t, f)
	defer in.Close()

	rep, err := Run(context.Background(), testCfg(in.URL, ha.URL, 1), []config.Vehicle{testVehicle()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Influx.Version != "1.8.10" {
		t.Errorf("version = %q", rep.Influx.Version)
	}
	if !rep.Retention.Infinite || rep.Retention.Source != "autogen" {
		t.Errorf("retention = %+v", rep.Retention)
	}
	// Every entity answers the same SELECT; soc must show both points.
	s := signalOf(rep.Vehicles[0], "soc")
	if s.Points != 2 || !s.Present || s.Status != "ok" {
		t.Errorf("soc = %+v", s)
	}
	found := false
	for _, q := range f.queries {
		if strings.Contains(q, `"entity_id"='tesla_soc'`) && strings.Contains(q, "now() - 604800s") {
			found = true
		}
	}
	if !found {
		t.Errorf("no 1.x presence query with the entity tag: %v", f.queries)
	}
}

func TestRunInfluxUnreachable(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	in := fakeInfluxV2(t, &v2fake{})
	url := in.URL
	in.Close() // dead host from here on

	rep, err := Run(context.Background(), testCfg(url, ha.URL, 2), []config.Vehicle{testVehicle()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.OK {
		t.Error("want not OK with influx down")
	}
	if rep.Influx.Reachable || rep.Influx.Message == "" {
		t.Errorf("influx = %+v", rep.Influx)
	}
	if len(rep.Vehicles) != 0 {
		t.Errorf("signal checks should be skipped, got %d vehicles", len(rep.Vehicles))
	}
	joined := strings.Join(rep.Errors, "\n")
	if !strings.Contains(joined, "unreachable") || !strings.Contains(joined, "skipped") {
		t.Errorf("errors = %v", rep.Errors)
	}
}

func TestRunHARejectsToken(t *testing.T) {
	// The fake only accepts "ha-token"; the config below sends another.
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	f := &v2fake{entities: greenRows()}
	in := fakeInfluxV2(t, f)
	defer in.Close()

	cfg := testCfg(in.URL, ha.URL, 2)
	cfg.HA.Token = "wrong-token"
	rep, _ := Run(context.Background(), cfg, []config.Vehicle{testVehicle()})
	if rep.OK {
		t.Error("want not OK with HA rejecting the token")
	}
	if rep.HA.Reachable || !strings.Contains(rep.HA.Message, "token") {
		t.Errorf("HA = %+v", rep.HA)
	}
}

func TestRetentionRedFlag(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	f := &v2fake{
		entities: greenRows(),
		rules:    []map[string]any{{"type": "expire", "everySeconds": int64(7 * 24 * 3600)}},
	}
	in := fakeInfluxV2(t, f)
	defer in.Close()

	rep, _ := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	if rep.OK {
		t.Error("finite retention must flip the verdict (spec §3.3.4 red flag)")
	}
	if !rep.Retention.RedFlag || rep.Retention.Infinite || rep.Retention.Seconds != 7*24*3600 {
		t.Errorf("retention = %+v", rep.Retention)
	}
	if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, " "), "red flag") {
		t.Errorf("warnings = %v", rep.Warnings)
	}
}

func TestMissingRequiredSignal(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	rows := greenRows()
	delete(rows, "tesla_range") // required signal with no points
	in := fakeInfluxV2(t, &v2fake{entities: rows})
	defer in.Close()

	rep, _ := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	if rep.OK {
		t.Error("missing required signal must flip the verdict")
	}
	v := rep.Vehicles[0]
	s := signalOf(v, "range")
	if s.Present || s.Status != "fail" || !s.Required {
		t.Errorf("range = %+v", s)
	}
	if len(v.Missing) != 1 || v.Missing[0] != "range" {
		t.Errorf("missing = %v", v.Missing)
	}
}

func TestLocationFieldsStripped(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	rows := greenRows()
	rows["tesla_location"] = []Row{{Time: time.Now().UTC().Add(-time.Minute), Field: "value", Value: "home"}}
	in := fakeInfluxV2(t, &v2fake{entities: rows})
	defer in.Close()

	rep, _ := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	s := signalOf(rep.Vehicles[0], "location")
	if s.Status != "warn" || !strings.Contains(s.Note, "ignore_attributes") {
		t.Errorf("location = %+v", s)
	}
	// spec §3.3.3 is a Phase 1 warning: points exist, so the signal is
	// present and the verdict stays OK.
	if !rep.OK {
		t.Errorf("want OK (warning only), got %+v", rep)
	}
}

func TestStaleRequiredSignal(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	rows := greenRows()
	old := time.Now().UTC().Add(-2 * time.Hour)
	rows["tesla_soc"] = []Row{{Time: old, Field: "value", Value: "81"}}
	in := fakeInfluxV2(t, &v2fake{entities: rows})
	defer in.Close()

	rep, _ := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	v := rep.Vehicles[0]
	s := signalOf(v, "soc")
	if s.Status != "warn" || !strings.Contains(s.Note, "asleep") {
		t.Errorf("soc = %+v", s)
	}
	// The vehicle's LastSeen is its newest signal; the stale one is soc.
	if !v.Stale || s.LastSeen == nil || !s.LastSeen.Equal(old) {
		t.Errorf("vehicle = %+v, soc = %+v", v, s)
	}
}

// TestQueryErrorFlipsVerdict is the live-run regression: when the
// per-entity query itself fails, a required signal must count as
// missing and the verdict must not stay OK.
func TestQueryErrorFlipsVerdict(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	in := fakeInfluxV2(t, &v2fake{entities: greenRows(), queryErr: true})
	defer in.Close()

	rep, err := Run(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.OK {
		t.Error("query errors must flip the verdict")
	}
	if len(rep.Vehicles[0].Missing) != 6 {
		t.Errorf("missing = %v", rep.Vehicles[0].Missing)
	}
	if len(rep.Errors) == 0 || !strings.Contains(strings.Join(rep.Errors, " "), "query for") {
		t.Errorf("errors = %v", rep.Errors)
	}
}

// ---------------------------------------------------------------- stats

func TestCadenceOfSplit(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	var rows []Row
	for _, m := range []int{0, 10, 20, 30, 40} {
		rows = append(rows, Row{Time: base.Add(time.Duration(m) * time.Minute), Field: "value", Value: "80"})
	}
	gear := []Row{
		{Time: base.Add(-time.Hour), Field: "state", Value: "D"},
		{Time: base.Add(25 * time.Minute), Field: "state", Value: "P"},
	}
	gearMap := map[string][]string{"drive": {"D"}, "park": {"P"}}

	c := cadenceOf(rows, gear, gearMap)
	if c.Points != 5 || c.MedianMin != 10 || c.P90Min != 10 {
		t.Errorf("cadence = %+v", c)
	}
	// Gaps starting at 0/10/20 min are driving; the one starting at 30
	// (gear P since 25) is parked.
	if c.Driving == nil || c.Driving.Points != 3 || c.Driving.MedianMin != 10 {
		t.Errorf("driving = %+v", c.Driving)
	}
	if c.Parked == nil || c.Parked.Points != 1 || c.Parked.MedianMin != 10 {
		t.Errorf("parked = %+v", c.Parked)
	}
	if c.Unclassified != 0 {
		t.Errorf("unclassified = %d", c.Unclassified)
	}
}

func TestCadenceOfNoGear(t *testing.T) {
	base := time.Now().UTC().Add(-time.Hour)
	var rows []Row
	for _, m := range []int{0, 10, 20} {
		rows = append(rows, Row{Time: base.Add(time.Duration(m) * time.Minute), Field: "value", Value: "80"})
	}
	c := cadenceOf(rows, nil, nil)
	if c.Points != 3 || c.Driving != nil || c.Parked != nil || c.Unclassified != 2 {
		t.Errorf("cadence = %+v", c)
	}
}

func TestCadenceOfSinglePoint(t *testing.T) {
	c := cadenceOf([]Row{{Time: time.Now(), Field: "value", Value: "1"}}, nil, nil)
	if c.Points != 1 || c.MedianMin != 0 {
		t.Errorf("cadence = %+v", c)
	}
}

func TestPercentile(t *testing.T) {
	if got := percentile([]float64{1, 2, 3, 4}, 0.5); got != 2 { // nearest-rank: ceil(0.5*4)-1 = 1
		t.Errorf("median = %v", got)
	}
	if got := percentile(nil, 0.9); got != 0 {
		t.Errorf("empty = %v", got)
	}
	if got := percentile([]float64{5}, 0.9); got != 5 {
		t.Errorf("single = %v", got)
	}
}

func TestEntityTag(t *testing.T) {
	for entity, want := range map[string]string{
		"sensor.tesla_soc":   "tesla_soc",
		"device_tracker.car": "car",
		"bare":               "bare",
		"sensor.two.dots":    "two.dots",
	} {
		if got := entityTag(entity); got != want {
			t.Errorf("entityTag(%q) = %q, want %q", entity, got, want)
		}
	}
}

func TestParseFluxCSVAnnotationsAndEmpty(t *testing.T) {
	rows, err := parseFluxCSV([]byte("#group,false,false\n#datatype,string,long\nresult,table,_time,_value,_field\n,0,2026-12-10T00:00:00Z,42,value\n"))
	if err != nil || len(rows) != 1 || rows[0].Field != "value" || rows[0].Value != "42" {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	empty, err := parseFluxCSV([]byte("#datatype,string\n"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty: rows=%v err=%v", empty, err)
	}
}

// ---------------------------------------------------------------- Write

func TestWriteGreenWritesJSONAndTable(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	in := fakeInfluxV2(t, &v2fake{entities: greenRows()})
	defer in.Close()
	path := filepath.Join(t.TempDir(), "sub", "check-report.json")
	var out strings.Builder

	if err := Write(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()}, path, &out); err != nil {
		t.Fatalf("Write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("report file: %v", err)
	}
	var rep CheckReport
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatalf("report JSON: %v", err)
	}
	if !rep.OK || !rep.Influx.Reachable || len(rep.Vehicles) != 1 {
		t.Errorf("written report = %+v", rep)
	}
	table := out.String()
	for _, want := range []string{"ODO check", "InfluxDB", "Home Assistant", "Retention", "verdict: OK", "✅", "soc"} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}
}

func TestWriteUnhealthyReportsErrorButStillWrites(t *testing.T) {
	ha := fakeHA(t, "ha-token", http.StatusUnauthorized)
	defer ha.Close()
	rows := greenRows()
	delete(rows, "tesla_odometer")
	in := fakeInfluxV2(t, &v2fake{entities: rows})
	defer in.Close()
	path := filepath.Join(t.TempDir(), "check-report.json")
	var out strings.Builder

	err := Write(context.Background(), testCfg(in.URL, ha.URL, 2), []config.Vehicle{testVehicle()}, path, &out)
	if err == nil || !strings.Contains(err.Error(), "odometer") {
		t.Fatalf("err = %v", err)
	}
	if _, rerr := os.ReadFile(path); rerr != nil {
		t.Errorf("report must be written even when unhealthy: %v", rerr)
	}
	if !strings.Contains(out.String(), "verdict: FAIL") {
		t.Errorf("table = %s", out.String())
	}
}

func TestRunGuards(t *testing.T) {
	if _, err := Run(context.Background(), nil, nil); err == nil {
		t.Error("nil config must error")
	}
	if _, err := Run(context.Background(), &config.Config{}, nil); err == nil {
		t.Error("no vehicles must error")
	}
}

// signalOf finds one signal in a vehicle report.
func signalOf(v VehicleReport, name string) SignalReport {
	for _, s := range v.Signals {
		if s.Signal == name {
			return s
		}
	}
	return SignalReport{Signal: name + " (absent)"}
}
