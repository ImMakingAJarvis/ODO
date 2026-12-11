package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
	"go.yaml.in/yaml/v3"
)

// ---------------------------------------------------------------- fixtures

// rivianFixture is the entity set a Rivian integration would publish
// (ids per the spec §3.2 example table, plus tire sensors).
var rivianFixture = []state{
	{EntityID: "sensor.r1t_battery_level", State: "72"},
	{EntityID: "sensor.r1t_battery_range", State: "210"},
	{EntityID: "sensor.r1t_odometer", State: "12345"},
	{EntityID: "device_tracker.r1t_location_tracker", State: "home",
		Attributes: map[string]interface{}{"latitude": 1.0, "longitude": 2.0}},
	{EntityID: "sensor.r1t_shift_state", State: "P"},
	{EntityID: "sensor.r1t_charger_state", State: "Charging"},
	{EntityID: "sensor.r1t_charge_energy_added", State: "12.3"},
	{EntityID: "sensor.r1t_tire_pressure_front_left", State: "2.9"},
	{EntityID: "sensor.r1t_tire_pressure_rear_right", State: "3.1"},
	{EntityID: "binary_sensor.r1t_charge_cable_connected", State: "on"},
	// not a car entity — must be ignored:
	{EntityID: "sensor.living_room_temperature", State: "21"},
	{EntityID: "light.porch", State: "off"},
}

// teslaFixture is a Tesla integration's entity set (generic ids).
var teslaFixture = []state{
	{EntityID: "sensor.tesla_model_y_battery_level", State: "80",
		Attributes: map[string]interface{}{"friendly_name": "Tesla Model Y Battery Level"}},
	{EntityID: "sensor.tesla_model_y_estimated_battery_range", State: "240"},
	{EntityID: "sensor.tesla_model_y_odometer", State: "9000"},
	{EntityID: "device_tracker.tesla_model_y", State: "work"},
	{EntityID: "sensor.tesla_model_y_shift_state", State: "D"},
	{EntityID: "sensor.tesla_model_y_charging_state", State: "Complete"},
	{EntityID: "sensor.tesla_model_y_ota_update_current_version", State: "2026.44.5"},
}

// testConfig builds a minimal valid config pointed at url.
func testConfig(url, token string) *config.Config {
	return &config.Config{
		HA:     config.HA{URL: url, Token: token},
		Influx: config.Influx{Version: 2, URL: "http://influx.test", Token: "t", Org: "home", Bucket: "home_assistant"},
	}
}

// statesServer serves a fixed /api/states payload.
func statesServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func writeStates(t *testing.T, states []state) http.HandlerFunc {
	t.Helper()
	body, err := json.Marshal(states)
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/states" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, string(body))
	}
}

// ---------------------------------------------------------------- HTTP

func TestFetchStatesOK(t *testing.T) {
	srv := statesServer(t, writeStates(t, rivianFixture))
	cfg := testConfig(srv.URL, "tok")
	states, err := fetchStates(context.Background(), cfg)
	if err != nil {
		t.Fatalf("fetchStates: %v", err)
	}
	if len(states) != len(rivianFixture) {
		t.Errorf("got %d states, want %d", len(states), len(rivianFixture))
	}
}

func TestFetchStatesSendsBearerToken(t *testing.T) {
	var got string
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		fmt.Fprint(w, `[]`)
	})
	if _, err := fetchStates(context.Background(), testConfig(srv.URL, "secret-tok")); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer secret-tok" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer secret-tok")
	}
}

func TestFetchStatesTrimsTrailingSlash(t *testing.T) {
	var path string
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		fmt.Fprint(w, `[]`)
	})
	cfg := testConfig(srv.URL+"/", "tok")
	if _, err := fetchStates(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if path != "/api/states" {
		t.Errorf("path = %q, want /api/states (no double slash)", path)
	}
}

func TestFetchStatesUnauthorized(t *testing.T) {
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
	})
	_, err := fetchStates(context.Background(), testConfig(srv.URL, "bad"))
	if err == nil || !strings.Contains(err.Error(), "long-lived access token") {
		t.Errorf("err = %v, want the long-lived-token hint", err)
	}
}

func TestFetchStatesHTTPError(t *testing.T) {
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gateway exploded", http.StatusBadGateway)
	})
	_, err := fetchStates(context.Background(), testConfig(srv.URL, "tok"))
	if err == nil || !strings.Contains(err.Error(), "gateway exploded") {
		t.Errorf("err = %v, want status + body snippet", err)
	}
}

func TestFetchStatesBadJSON(t *testing.T) {
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html>not json</html>`)
	})
	_, err := fetchStates(context.Background(), testConfig(srv.URL, "tok"))
	if err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("err = %v, want a parse error", err)
	}
}

func TestFetchStatesContextDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := statesServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := fetchStates(ctx, testConfig(srv.URL, "tok"))
	if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("err = %v, want the deadline error", err)
	}
}

func TestFetchStatesMissingURLorToken(t *testing.T) {
	if _, err := fetchStates(context.Background(), testConfig("", "tok")); err == nil || !strings.Contains(err.Error(), "ha.url") {
		t.Errorf("empty url: err = %v, want it to name ha.url", err)
	}
	if _, err := fetchStates(context.Background(), testConfig("http://x", "")); err == nil || !strings.Contains(err.Error(), "ha.token") {
		t.Errorf("empty token: err = %v, want it to name ha.token", err)
	}
}

// ---------------------------------------------------------------- match

func TestMatchCarVehiclesRivian(t *testing.T) {
	vs := MatchCarVehicles(rivianFixture)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1: %+v", len(vs), vs)
	}
	v := vs[0]
	if v.ID != "r1t" || v.Make != "rivian" || v.Accent != "amber" {
		t.Errorf("id/make/accent = %q/%q/%q, want r1t/rivian/amber", v.ID, v.Make, v.Accent)
	}
	if v.Name != "R1T" {
		t.Errorf("name = %q, want R1T", v.Name)
	}
	want := map[string]string{
		"soc":                "sensor.r1t_battery_level",
		"range":              "sensor.r1t_battery_range",
		"odometer":           "sensor.r1t_odometer",
		"location":           "device_tracker.r1t_location_tracker",
		"gear":               "sensor.r1t_shift_state",
		"charging_state":     "sensor.r1t_charger_state",
		"energy_added":       "sensor.r1t_charge_energy_added",
		"tire_fl":            "sensor.r1t_tire_pressure_front_left",
		"tire_rr":            "sensor.r1t_tire_pressure_rear_right",
		"plugged_in":         "binary_sensor.r1t_charge_cable_connected",
	}
	for sig, id := range want {
		if got := v.Signals[sig]; got != id {
			t.Errorf("signals[%q] = %q, want %q", sig, got, id)
		}
	}
	if _, ok := v.GearMap["park"]; !ok {
		t.Error("gear_map not seeded with the example defaults")
	}
	if _, ok := v.ChargingMap["charging"]; !ok {
		t.Error("charging_map not seeded with the example defaults")
	}
	if v.UsableKWh != 0 {
		t.Errorf("usable_kwh = %v, want 0 (owner fills it)", v.UsableKWh)
	}
}

func TestMatchCarVehiclesTesla(t *testing.T) {
	vs := MatchCarVehicles(teslaFixture)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1: %+v", len(vs), vs)
	}
	v := vs[0]
	if v.ID != "tesla_model_y" || v.Make != "tesla" || v.Accent != "coral" {
		t.Errorf("id/make/accent = %q/%q/%q, want tesla_model_y/tesla/coral", v.ID, v.Make, v.Accent)
	}
	if v.Name != "Tesla Model Y" {
		t.Errorf("name = %q, want Tesla Model Y", v.Name)
	}
	if got := v.Signals["soc"]; got != "sensor.tesla_model_y_battery_level" {
		t.Errorf("soc = %q", got)
	}
	if got := v.Signals["range"]; got != "sensor.tesla_model_y_estimated_battery_range" {
		t.Errorf("range = %q (longest suffix must win over _range)", got)
	}
	if got := v.Signals["location"]; got != "device_tracker.tesla_model_y" {
		t.Errorf("bare device_tracker = %q (whole name is the car key)", got)
	}
	if got := v.Signals["sw_version"]; got != "sensor.tesla_model_y_ota_update_current_version" {
		t.Errorf("sw_version = %q", got)
	}
}

func TestMatchCarVehiclesChargerPowerNotPower(t *testing.T) {
	states := []state{
		{EntityID: "sensor.tesla_charger_power", State: "11.5"},
		{EntityID: "sensor.tesla_power", State: "0"},
	}
	vs := MatchCarVehicles(states)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1", len(vs))
	}
	if got := vs[0].Signals["charger_power"]; got != "sensor.tesla_charger_power" {
		t.Errorf("charger_power = %q", got)
	}
	if got := vs[0].Signals["power"]; got != "sensor.tesla_power" {
		t.Errorf("power = %q", got)
	}
}

func TestMatchCarVehiclesFriendlyNameOnly(t *testing.T) {
	// No car token in the entity_id, but the friendly_name says Tesla.
	states := []state{
		{EntityID: "sensor.my_battery_level", State: "50",
			Attributes: map[string]interface{}{"friendly_name": "Tesla Battery Level"}},
	}
	vs := MatchCarVehicles(states)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1", len(vs))
	}
	if vs[0].ID != "tesla" || vs[0].Make != "tesla" {
		t.Errorf("id/make = %q/%q, want tesla/tesla", vs[0].ID, vs[0].Make)
	}
	if vs[0].Signals["soc"] != "sensor.my_battery_level" {
		t.Errorf("soc = %q", vs[0].Signals["soc"])
	}
}

func TestMatchCarVehiclesTwoCarsOfOneMake(t *testing.T) {
	states := []state{
		{EntityID: "sensor.r1t_battery_level", State: "72"},
		{EntityID: "sensor.r1s_battery_level", State: "60"},
	}
	vs := MatchCarVehicles(states)
	if len(vs) != 2 {
		t.Fatalf("got %d vehicles, want 2", len(vs))
	}
	if vs[0].ID != "r1s" || vs[1].ID != "r1t" {
		t.Errorf("ids = %q,%q, want r1s,r1t (sorted)", vs[0].ID, vs[1].ID)
	}
}

func TestMatchCarVehiclesDuplicateFirstWins(t *testing.T) {
	states := []state{
		{EntityID: "sensor.tesla_battery_level", State: "50"},
		{EntityID: "sensor.tesla_battery_level_old", State: "99"},
	}
	vs := MatchCarVehicles(states)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1", len(vs))
	}
	if got := vs[0].Signals["soc"]; got != "sensor.tesla_battery_level" {
		t.Errorf("soc = %q, want the first match", got)
	}
}

func TestMatchCarVehiclesEmpty(t *testing.T) {
	if vs := MatchCarVehicles(nil); len(vs) != 0 {
		t.Errorf("got %d vehicles, want 0", len(vs))
	}
	vs := MatchCarVehicles([]state{{EntityID: "sensor.living_room_temperature", State: "21"}})
	if len(vs) != 0 {
		t.Errorf("non-car entities produced %d vehicles, want 0", len(vs))
	}
}

func TestDiscoverNoCarsErrors(t *testing.T) {
	srv := statesServer(t, writeStates(t, []state{{EntityID: "sensor.living_room_temperature", State: "21"}}))
	_, err := Discover(context.Background(), testConfig(srv.URL, "tok"))
	if err == nil || !strings.Contains(err.Error(), "no car entities") {
		t.Errorf("err = %v, want the no-cars error", err)
	}
}

func TestDiscoverNilConfig(t *testing.T) {
	if _, err := Discover(context.Background(), nil); err == nil {
		t.Error("nil config: want an error")
	}
}

func TestDiscoverEndToEnd(t *testing.T) {
	states := append(append([]state{}, rivianFixture...), teslaFixture...)
	srv := statesServer(t, writeStates(t, states))
	vs, err := Discover(context.Background(), testConfig(srv.URL, "tok"))
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(vs) != 2 || vs[0].ID != "r1t" || vs[1].ID != "tesla_model_y" {
		t.Errorf("got %v, want r1t + tesla_model_y", vs)
	}
}

// ---------------------------------------------------------------- draft

// TestDraftRoundTripsThroughConfig checks the draft is what the owner
// edits: strict-parsed by config.LoadFrom with signals intact.
func TestDraftRoundTripsThroughConfig(t *testing.T) {
	vs := MatchCarVehicles(rivianFixture)
	data, err := Draft(vs)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	dir := t.TempDir()
	vp := filepath.Join(dir, "vehicles.yaml")
	if err := os.WriteFile(vp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(dir, "config.yaml")
	os.WriteFile(cp, []byte("ha:\n  url: http://h\n  token: t\ninflux:\n  url: http://i\n  version: 2\n  token: t\n"), 0o600)

	_, loaded, err := config.LoadFrom(cp, vp)
	if err != nil {
		t.Fatalf("LoadFrom on the draft: %v\n%s", err, data)
	}
	if len(loaded) != 1 || loaded[0].Signals["soc"] != "sensor.r1t_battery_level" {
		t.Errorf("loaded = %+v, want the drafted signals", loaded)
	}
	if !strings.HasPrefix(string(data), "# ODO vehicles.yaml") {
		t.Errorf("draft missing the review header:\n%s", data)
	}
}

func TestDraftDeterministic(t *testing.T) {
	vs := MatchCarVehicles(teslaFixture)
	a, err := Draft(vs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Draft(vs)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Error("Draft is not deterministic")
	}
	// And the YAML is actually YAML: it parses back to the same map.
	var vf vehiclesFile
	if err := yaml.Unmarshal(a[len(draftHeader):], &vf); err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	if len(vf.Vehicles) != 1 {
		t.Errorf("re-parsed %d vehicles", len(vf.Vehicles))
	}
}

// ---------------------------------------------------------------- write

func TestWriteMergesIntoExisting(t *testing.T) {
	srv := statesServer(t, writeStates(t, teslaFixture))

	// An existing vehicles.yaml with user-edited fields the merge must
	// keep, plus a manual signal discovery will not find.
	existing := []config.Vehicle{{
		ID: "tesla", Name: "My Model Y", Make: "tesla", Accent: "coral",
		UsableKWh: 75,
		Signals:   map[string]string{"soc": "sensor.old_soc", "manual_thing": "sensor.manual"},
		GearMap:   map[string][]string{"park": {"P"}},
	}}
	out := filepath.Join(t.TempDir(), "sub", "vehicles.yaml")

	var stderr strings.Builder
	restore := redirectStderr(&stderr)
	err := Write(context.Background(), testConfig(srv.URL, "tok"), existing, out)
	restore()
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cp := filepath.Join(dir, "config.yaml")
	os.WriteFile(cp, []byte("ha:\n  url: http://h\n  token: t\ninflux:\n  url: http://i\n  version: 2\n  token: t\n"), 0o600)
	vp := filepath.Join(dir, "vehicles.yaml")
	os.WriteFile(vp, data, 0o600)
	loaded, _, err := config.LoadFrom(cp, vp)
	_ = loaded
	if err != nil {
		t.Fatalf("merged draft does not load: %v\n%s", err, data)
	}

	// Re-run the merge in memory to assert the fields (the file check
	// above proves strict-parseability; this proves the merge rules).
	found, err := Discover(context.Background(), testConfig(srv.URL, "tok"))
	if err != nil {
		t.Fatal(err)
	}
	merged := Merge(existing, found)
	if len(merged) != 1 {
		t.Fatalf("got %d vehicles, want 1 (merge, not append)", len(merged))
	}
	m := merged[0]
	if m.Name != "My Model Y" || m.UsableKWh != 75 {
		t.Errorf("user fields lost: %+v", m)
	}
	if got := m.Signals["soc"]; got != "sensor.tesla_model_y_battery_level" {
		t.Errorf("soc = %q, want the discovered id", got)
	}
	if got := m.Signals["manual_thing"]; got != "sensor.manual" {
		t.Errorf("manual signal lost: %q", got)
	}
	if got := m.Signals["range"]; got != "sensor.tesla_model_y_estimated_battery_range" {
		t.Errorf("discovered range missing: %+v", m.Signals)
	}
	if _, ok := m.GearMap["park"]; !ok {
		t.Error("user's gear_map lost")
	}
	if !strings.Contains(stderr.String(), "wrote 1 vehicle(s)") {
		t.Errorf("stderr = %q, want the summary line", stderr.String())
	}
}

func TestWriteAppendsNewCar(t *testing.T) {
	srv := statesServer(t, writeStates(t, teslaFixture))
	existing := []config.Vehicle{{ID: "r1t", Name: "R1T", Make: "rivian"}}
	out := filepath.Join(t.TempDir(), "vehicles.yaml")
	restore := redirectStderr(new(strings.Builder))
	err := Write(context.Background(), testConfig(srv.URL, "tok"), existing, out)
	restore()
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "id: tesla_model_y") {
		t.Errorf("new car not appended:\n%s", data)
	}
	if !strings.Contains(string(data), "id: r1t") {
		t.Errorf("existing car lost:\n%s", data)
	}
}

func TestWriteErrorLeavesFileAlone(t *testing.T) {
	out := filepath.Join(t.TempDir(), "vehicles.yaml")
	// Dead URL → Discover fails → nothing written.
	err := Write(context.Background(), testConfig("http://127.0.0.1:1", "tok"), nil, out)
	if err == nil {
		t.Fatal("want an error from the dead HA")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("file written despite the error")
	}
}

// redirectStderr swaps os.Stderr for the test's buffer; the returned
// func restores it.
func redirectStderr(b *strings.Builder) func() {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	os.Stderr = w
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				b.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	return func() {
		w.Close()
		os.Stderr = old
	}
}