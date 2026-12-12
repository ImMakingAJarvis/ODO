package influx

import (
	"context"
	"encoding/json"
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

// The entity-scoped read (ODO-7): QueryEntity on both implementations,
// checked against recorded HA-schema fixtures in testdata/ served by
// fake servers, plus the Point/State/EntityTag helpers as pure units.

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

var (
	entStart = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	entEnd   = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
)

// ------------------------------------------------------------ 1.x

func TestV1QueryEntity(t *testing.T) {
	var gotQuery, gotDB, gotUser, gotPass string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/query" || r.Method != http.MethodPost {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		gotQuery, gotDB = r.FormValue("q"), r.FormValue("db")
		gotUser, gotPass = r.FormValue("u"), r.FormValue("p")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(readFixture(t, "v1_entity_query.json"))
	}))
	defer srv.Close()

	s, err := NewSourceV1(&config.Influx{Version: 1, URL: srv.URL, Bucket: "home_assistant", Token: "odo:secret"})
	if err != nil {
		t.Fatalf("NewSourceV1: %v", err)
	}
	pts, err := s.QueryEntity(context.Background(), "device_tracker.tesla_location", entStart, entEnd)
	if err != nil {
		t.Fatalf("QueryEntity: %v", err)
	}

	// The statement: entity_id tag without the domain, both time
	// bounds, every measurement, ordered.
	for _, want := range []string{
		`SELECT * FROM /.*/`,
		`"entity_id"='tesla_location'`,
		"time >= '2026-12-11T00:00:00Z'",
		"time < '2026-12-12T00:00:00Z'",
		"ORDER BY time ASC",
	} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query missing %q — got: %s", want, gotQuery)
		}
	}
	if gotDB != "home_assistant" || gotUser != "odo" || gotPass != "secret" {
		t.Errorf("db/u/p = %q/%q/%q", gotDB, gotUser, gotPass)
	}

	// Four points, oldest first, merged across the two series.
	if len(pts) != 4 {
		t.Fatalf("got %d points, want 4: %+v", len(pts), pts)
	}
	for i := 1; i < len(pts); i++ {
		if pts[i].Time.Before(pts[i-1].Time) {
			t.Errorf("points not time-ordered at %d: %s before %s", i, pts[i-1].Time, pts[i].Time)
		}
	}

	p0 := pts[0] // 08:00 — device_tracker fields
	if !p0.Time.Equal(mustTime(t, "2026-12-11T08:00:00Z")) {
		t.Errorf("p0 time = %s", p0.Time)
	}
	if p0.Measurement != "tesla_location" {
		t.Errorf("p0 measurement = %q", p0.Measurement)
	}
	if p0.Tags["entity_id"] != "tesla_location" || p0.Tags["domain"] != "device_tracker" {
		t.Errorf("p0 tags = %v", p0.Tags)
	}
	lat, ok := p0.Float("latitude")
	if !ok || lat != 37.7749 {
		t.Errorf("p0 latitude = %v (%v)", lat, ok)
	}
	lon, _ := p0.Float("longitude")
	if lon != -122.4194 {
		t.Errorf("p0 longitude = %v", lon)
	}
	if acc, _ := p0.Float("gps_accuracy"); acc != 9.0 {
		t.Errorf("p0 gps_accuracy = %v", acc)
	}
	if name, ok := p0.String("friendly_name_str"); !ok || name != "Tesla Location" {
		t.Errorf("p0 friendly_name_str = %q (%v)", name, ok)
	}

	p1 := pts[1] // 08:01 — non-numeric state on the other series
	if p1.Measurement != "default" {
		t.Errorf("p1 measurement = %q", p1.Measurement)
	}
	if st, ok := State(p1); !ok || st != "home" {
		t.Errorf("p1 State = %q (%v)", st, ok)
	}
	if pts[2].Measurement != "default" {
		t.Errorf("p2 measurement = %q", pts[2].Measurement)
	}
	if st, _ := State(pts[2]); st != "not_home" {
		t.Errorf("p2 State = %q", st)
	}

	p3 := pts[3] // 08:05 — nanosecond timestamp preserved
	if !p3.Time.Equal(mustTime(t, "2026-12-11T08:05:00.123456789Z")) {
		t.Errorf("p3 time = %s, want nanoseconds kept", p3.Time)
	}
}

func TestV1QueryEntityServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"statement_id":0,"error":"field filter required"}],"error":""}`))
	}))
	defer srv.Close()
	s, _ := NewSourceV1(&config.Influx{Version: 1, URL: srv.URL, Bucket: "db"})
	_, err := s.QueryEntity(context.Background(), "tesla_odometer", entStart, entEnd)
	if err == nil || !strings.Contains(err.Error(), "field filter required") {
		t.Fatalf("want statement error, got %v", err)
	}
}

// ------------------------------------------------------------ 2.x

func TestV2QueryEntity(t *testing.T) {
	var gotQuery, gotOrg string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/query" || r.Method != http.MethodPost {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Token odo-token" {
			t.Errorf("Authorization = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotQuery, gotOrg = req.Query, r.URL.Query().Get("org")
		w.Header().Set("Content-Type", "application/csv")
		_, _ = w.Write(readFixture(t, "v2_entity_query.csv"))
	}))
	defer srv.Close()

	s, err := NewSourceV2(&config.Influx{Version: 2, URL: srv.URL, Token: "odo-token", Org: "home", Bucket: "home_assistant"})
	if err != nil {
		t.Fatalf("NewSourceV2: %v", err)
	}
	defer s.Close()

	pts, err := s.QueryEntity(context.Background(), "tesla_location", entStart, entEnd)
	if err != nil {
		t.Fatalf("QueryEntity: %v", err)
	}

	// The Flux statement: raw bucket, range bounds, entity_id filter.
	for _, want := range []string{
		`from(bucket:"home_assistant")`,
		"range(start:2026-12-11T00:00:00Z, stop:2026-12-12T00:00:00Z)",
		`r.entity_id == "tesla_location"`,
	} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("flux missing %q — got: %s", want, gotQuery)
		}
	}
	if gotOrg != "home" {
		t.Errorf("org = %q", gotOrg)
	}

	// Four field tables pivoted onto three instants, oldest first.
	if len(pts) != 3 {
		t.Fatalf("got %d points, want 3: %+v", len(pts), pts)
	}
	p0 := pts[0]
	if !p0.Time.Equal(mustTime(t, "2026-12-11T08:00:00Z")) {
		t.Errorf("p0 time = %s", p0.Time)
	}
	if p0.Measurement != "tesla_location" {
		t.Errorf("p0 measurement = %q", p0.Measurement)
	}
	if p0.Tags["entity_id"] != "tesla_location" || p0.Tags["domain"] != "device_tracker" {
		t.Errorf("p0 tags = %v", p0.Tags)
	}
	lat, ok := p0.Float("latitude")
	if !ok || lat != 37.7749 {
		t.Errorf("p0 latitude = %v (%v)", lat, ok)
	}
	if lon, _ := p0.Float("longitude"); lon != -122.4194 {
		t.Errorf("p0 longitude = %v", lon)
	}
	if st, ok := State(p0); !ok || st != "home" {
		t.Errorf("p0 State = %q (%v)", st, ok)
	}
	if name, _ := p0.String("friendly_name_str"); name != "Tesla Location" {
		t.Errorf("p0 friendly_name_str = %q", name)
	}
	if st, _ := State(pts[1]); st != "not_home" {
		t.Errorf("p1 State = %q (08:03 state-only instant)", st)
	}
	p2 := pts[2]
	if lat, ok := p2.Float("latitude"); !ok || lat != 37.7751 {
		t.Errorf("p2 latitude = %v (%v)", lat, ok)
	}
	if _, hasState := p2.Fields["state"]; hasState {
		t.Errorf("p2 should have no state field: %v", p2.Fields)
	}
}

func TestV2QueryEntityNeedsBucket(t *testing.T) {
	s, err := NewSourceV2(&config.Influx{Version: 2, URL: "http://x:8086", Token: "t", Org: "home"})
	if err != nil {
		t.Fatalf("NewSourceV2: %v", err)
	}
	defer s.Close()
	_, err = s.QueryEntity(context.Background(), "tesla_location", entStart, entEnd)
	if err == nil || !strings.Contains(err.Error(), "bucket") {
		t.Fatalf("want bucket error, got %v", err)
	}
}

// ------------------------------------------------------------ helpers

func TestEntityTag(t *testing.T) {
	for entity, want := range map[string]string{
		"sensor.tesla_odometer": "tesla_odometer",
		"device_tracker.car":    "car",
		"tesla_odometer":        "tesla_odometer",
		"binary_sensor.cable":   "cable",
		"":                      "",
		"update.tesla_update":   "tesla_update",
	} {
		if got := EntityTag(entity); got != want {
			t.Errorf("EntityTag(%q) = %q, want %q", entity, got, want)
		}
	}
}

func TestState(t *testing.T) {
	gear := Point{Fields: map[string]interface{}{"state": "P"}}
	if s, ok := State(gear); !ok || s != "P" {
		t.Errorf("State(gear) = %q (%v)", s, ok)
	}
	soc := Point{Fields: map[string]interface{}{"value": 85.0}}
	if s, ok := State(soc); !ok || s != "85" {
		t.Errorf("State(soc) = %q (%v)", s, ok)
	}
	both := Point{Fields: map[string]interface{}{"state": "Charging", "value": 12.5}}
	if s, _ := State(both); s != "Charging" {
		t.Errorf("state field wins over value: %q", s)
	}
	none := Point{Fields: map[string]interface{}{"latitude": 1.0}}
	if _, ok := State(none); ok {
		t.Error("State without value/state: want false")
	}
}

func TestPointAccessors(t *testing.T) {
	p := Point{Fields: map[string]interface{}{
		"n": 42.0, "s": "txt", "b": true, "nil": nil,
	}}
	if v, ok := p.Float("n"); !ok || v != 42 {
		t.Errorf("Float(n) = %v (%v)", v, ok)
	}
	if _, ok := p.Float("b"); ok {
		t.Error("Float must reject booleans")
	}
	if _, ok := p.Float("nil"); ok {
		t.Error("Float must reject nil")
	}
	if v, ok := p.Float("s"); ok {
		t.Errorf("Float must reject strings, got %v", v)
	}
	if v, ok := p.String("n"); !ok || v != "42" {
		t.Errorf("String(n) = %q (%v)", v, ok)
	}
	if v, _ := p.String("s"); v != "txt" {
		t.Errorf("String(s) = %q", v)
	}
	if v, _ := p.String("b"); v != "true" {
		t.Errorf("String(b) = %q", v)
	}
	if _, ok := p.String("nil"); ok {
		t.Error("String(nil): want false")
	}
}

func TestQueryEntityValidation(t *testing.T) {
	s, err := NewSourceV1(&config.Influx{Version: 1, URL: "http://127.0.0.1:1", Bucket: "db"})
	if err != nil {
		t.Fatalf("NewSourceV1: %v", err)
	}
	if _, err := s.QueryEntity(context.Background(), "", entStart, entEnd); err == nil {
		t.Error("empty entity id: want error")
	}
	if _, err := s.QueryEntity(context.Background(), "sensor.x", entStart, entStart); err == nil {
		t.Error("end == start: want error")
	}
	if _, err := s.QueryEntity(context.Background(), "sensor.x", entEnd, entStart); err == nil {
		t.Error("end before start: want error")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return ts
}
