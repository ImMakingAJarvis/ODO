package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// fakeStore is an in-memory Store for the handler tests: it returns
// canned results and records the query it was called with.
type fakeStore struct {
	statuses    []VehicleStatus
	drives      []Drive
	charges     []Charge
	battery     BatteryHealth
	report      HealthReport
	err         error
	lastDrives  *DriveQuery
	lastCharges *ChargeQuery
}

func (f *fakeStore) LiveStatus(context.Context, string) ([]VehicleStatus, error) {
	return f.statuses, f.err
}
func (f *fakeStore) Drives(_ context.Context, q DriveQuery) ([]Drive, error) {
	f.lastDrives = &q
	return f.drives, f.err
}
func (f *fakeStore) Charges(_ context.Context, q ChargeQuery) ([]Charge, error) {
	f.lastCharges = &q
	return f.charges, f.err
}
func (f *fakeStore) Battery(context.Context, string) (BatteryHealth, error) {
	return f.battery, f.err
}
func (f *fakeStore) Health(context.Context) (HealthReport, error) {
	return f.report, f.err
}

// testAPI builds an API with one configured vehicle and the given
// store; the vehicle has no live status by default.
func testAPI(store Store) *API {
	return New(store, nil, []config.Vehicle{
		{ID: "tesla", Name: "Test Tesla", Make: "tesla", Accent: "amber", UsableKWh: 75},
	})
}

func do(t *testing.T, h http.Handler, method, target string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	return v
}

func TestVehiclesMergesConfigAndStatus(t *testing.T) {
	soc := 81.5
	fresh := time.Now().Add(-5 * time.Minute)
	st := &fakeStore{statuses: []VehicleStatus{
		{VehicleID: "tesla", Soc: &soc, State: "parked", LastSeen: &fresh},
	}}
	resp := do(t, testAPI(st).Mux(), http.MethodGet, "/api/vehicles")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	vs := decode[[]Vehicle](t, resp)
	if len(vs) != 1 {
		t.Fatalf("got %d vehicles, want 1", len(vs))
	}
	v := vs[0]
	if v.ID != "tesla" || v.Name != "Test Tesla" || v.UsableKWh != 75 {
		t.Errorf("vehicle = %+v", v)
	}
	if v.Status.Soc == nil || *v.Status.Soc != 81.5 {
		t.Errorf("soc = %v, want 81.5", v.Status.Soc)
	}
	if v.Stale {
		t.Error("fresh status marked stale")
	}
}

func TestVehiclesStaleAndNoData(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	f := &fakeStore{statuses: []VehicleStatus{
		{VehicleID: "tesla", State: "parked", LastSeen: &old},
	}}
	var vs []Vehicle
	vs = decode[[]Vehicle](t, do(t, testAPI(f).Mux(), http.MethodGet, "/api/vehicles"))
	if !vs[0].Stale {
		t.Error("1h-old non-asleep status not marked stale")
	}
	// A vehicle with no status row is no_data, never stale.
	f2 := &fakeStore{}
	vs2 := decode[[]Vehicle](t, do(t, testAPI(f2).Mux(), http.MethodGet, "/api/vehicles"))
	if vs2[0].Status.State != "no_data" || vs2[0].Stale {
		t.Errorf("no-status vehicle = %+v", vs2[0])
	}
}

func TestDrivesFiltersAndDateRange(t *testing.T) {
	f := &fakeStore{drives: []Drive{{ID: "d1", VehicleID: "tesla", Miles: 12.5}}}
	resp := do(t, testAPI(f).Mux(), http.MethodGet, "/api/drives?vehicle_id=tesla&from=2026-12-01&to=2026-12-09")
	ds := decode[[]Drive](t, resp)
	if len(ds) != 1 || ds[0].ID != "d1" {
		t.Fatalf("drives = %+v", ds)
	}
	q := f.lastDrives
	if q == nil || q.VehicleID != "tesla" {
		t.Fatalf("store got %+v, want vehicle_id tesla", q)
	}
	if q.From.Format("2006-01-02") != "2026-12-01" || q.To.Format("2006-01-02") != "2026-12-09" {
		t.Errorf("range = %v..%v", q.From, q.To)
	}
}

func TestDrivesVehicleAliasAndAll(t *testing.T) {
	f := &fakeStore{}
	do(t, testAPI(f).Mux(), http.MethodGet, "/api/drives?vehicle=tesla")
	if f.lastDrives.VehicleID != "tesla" {
		t.Errorf("vehicle alias not read: %+v", f.lastDrives)
	}
	do(t, testAPI(f).Mux(), http.MethodGet, "/api/drives?vehicle=all")
	if f.lastDrives.VehicleID != "" {
		t.Errorf("vehicle=all not cleared: %+v", f.lastDrives)
	}
}

func TestDrivesBadDateIs400(t *testing.T) {
	resp := do(t, testAPI(&fakeStore{}).Mux(), http.MethodGet, "/api/drives?from=not-a-date")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	e := decode[map[string]string](t, resp)
	if e["error"] == "" {
		t.Error("400 body has no error message")
	}
}

func TestChargesPassthrough(t *testing.T) {
	end := time.Now()
	f := &fakeStore{charges: []Charge{{ID: "c1", VehicleID: "tesla", End: &end, KWhAdded: 42.1}}}
	cs := decode[[]Charge](t, do(t, testAPI(f).Mux(), http.MethodGet, "/api/charges?vehicle_id=tesla"))
	if len(cs) != 1 || cs[0].ID != "c1" || cs[0].KWhAdded != 42.1 {
		t.Fatalf("charges = %+v", cs)
	}
	if f.lastCharges == nil || f.lastCharges.VehicleID != "tesla" {
		t.Errorf("store query = %+v", f.lastCharges)
	}
}

func TestBatteryRequiresVehicle(t *testing.T) {
	resp := do(t, testAPI(&fakeStore{}).Mux(), http.MethodGet, "/api/battery")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	capKWh := 68.2
	f := &fakeStore{battery: BatteryHealth{VehicleID: "tesla", CapacityKWh: &capKWh}}
	bh := decode[BatteryHealth](t, do(t, testAPI(f).Mux(), http.MethodGet, "/api/battery?vehicle_id=tesla"))
	if bh.VehicleID != "tesla" || bh.CapacityKWh == nil || *bh.CapacityKWh != 68.2 {
		t.Errorf("battery = %+v", bh)
	}
}

func TestHealthEndpoint(t *testing.T) {
	f := &fakeStore{report: HealthReport{OK: true, Vehicles: []VehicleHealth{{VehicleID: "tesla", OK: true}}}}
	r := decode[HealthReport](t, do(t, testAPI(f).Mux(), http.MethodGet, "/api/health"))
	if !r.OK || len(r.Vehicles) != 1 {
		t.Errorf("report = %+v", r)
	}
}

func TestStoreErrorIs502(t *testing.T) {
	f := &fakeStore{err: errors.New("influx down")}
	resp := do(t, testAPI(f).Mux(), http.MethodGet, "/api/drives")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
}

func TestNilStoreIs503(t *testing.T) {
	for _, path := range []string{"/api/vehicles", "/api/drives", "/api/charges", "/api/battery?vehicle_id=x", "/api/health"} {
		resp := do(t, testAPI(nil).Mux(), http.MethodGet, path)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want 503", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestPostIs405(t *testing.T) {
	resp := do(t, testAPI(&fakeStore{}).Mux(), http.MethodPost, "/api/drives")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow = %q, want GET listed", allow)
	}
}

func TestJSONContentType(t *testing.T) {
	resp := do(t, testAPI(&fakeStore{}).Mux(), http.MethodGet, "/api/health")
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestCORSPreflight(t *testing.T) {
	resp := do(t, testAPI(&fakeStore{}).Mux(), http.MethodOptions, "/api/drives")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if o := resp.Header.Get("Access-Control-Allow-Origin"); o != "*" {
		t.Errorf("Allow-Origin = %q", o)
	}
	if m := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(m, "GET") {
		t.Errorf("Allow-Methods = %q", m)
	}
}

func TestLoggingMiddleware(t *testing.T) {
	var sb strings.Builder
	a := testAPI(&fakeStore{})
	a.Log = log.New(&sb, "", 0)
	do(t, a.Mux(), http.MethodGet, "/api/health")
	out := sb.String()
	if !strings.Contains(out, "GET /api/health") || !strings.Contains(out, "-> 200") {
		t.Errorf("log = %q, want method/path and status", out)
	}
}

func TestMuxServesStaticAndAPI(t *testing.T) {
	h := testAPI(&fakeStore{}).Mux()
	if resp := do(t, h, http.MethodGet, "/"); resp.StatusCode != http.StatusOK {
		t.Errorf("GET / = %d, want 200", resp.StatusCode)
	}
	resp := do(t, h, http.MethodGet, "/api/nope")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/nope = %d, want 404", resp.StatusCode)
	}
}
