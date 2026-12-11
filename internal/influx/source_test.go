package influx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// ---------------------------------------------------------------- factory

func TestNewSourceSelectsImplementation(t *testing.T) {
	if _, err := NewSource(nil); err == nil {
		t.Fatal("nil config: want error")
	}
	for _, version := range []int{0, 3, -1} {
		_, err := NewSource(&config.Config{Influx: config.Influx{Version: version, URL: "http://x"}})
		if err == nil {
			t.Fatalf("version %d: want error", version)
		}
	}
	s, err := NewSource(&config.Config{Influx: config.Influx{Version: 1, URL: "http://x:8086"}})
	if err != nil {
		t.Fatalf("v1: %v", err)
	}
	if _, ok := s.(*SourceV1); !ok {
		t.Fatalf("version 1: got %T, want *SourceV1", s)
	}
	s2, err := NewSource(&config.Config{Influx: config.Influx{
		Version: 2, URL: "http://x:8086", Token: "t", Org: "home",
	}})
	if err != nil {
		t.Fatalf("v2: %v", err)
	}
	v2, ok := s2.(*SourceV2)
	if !ok {
		t.Fatalf("version 2: got %T, want *SourceV2", s2)
	}
	v2.Close()
}

func TestNewSourceValidates(t *testing.T) {
	if _, err := NewSource(&config.Config{Influx: config.Influx{Version: 1}}); err == nil {
		t.Fatal("v1 empty url: want error")
	}
	base := config.Influx{Version: 2, URL: "http://x:8086"}
	noToken := base
	if _, err := NewSource(&config.Config{Influx: noToken}); err == nil ||
		!strings.Contains(err.Error(), "token") {
		t.Fatalf("v2 no token: want token error, got %v", err)
	}
	noOrg := base
	noOrg.Token = "t"
	if _, err := NewSource(&config.Config{Influx: noOrg}); err == nil ||
		!strings.Contains(err.Error(), "org") {
		t.Fatalf("v2 no org: want org error, got %v", err)
	}
}

// ---------------------------------------------------------------- 1.x

const v1TwoSeries = `{"results":[{"statement_id":0,"series":[
  {"name":"soc","columns":["time","mean"],"values":[
    ["2026-12-01T00:00:00Z",81.5],["2026-12-01T00:01:00Z",80.25]]},
  {"name":"power","columns":["time","max"],"values":[["2026-12-01T00:00:00Z",12.3]]}
]}],"error":""}`

func TestSourceV1QueryFormatting(t *testing.T) {
	var gotMethod, gotPath string
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = r.ParseForm()
		gotForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, v1TwoSeries)
	}))
	defer srv.Close()

	src, err := NewSourceV1(&config.Influx{
		URL: srv.URL + "/", Bucket: "home_assistant", Token: "admin:s3cret",
	})
	if err != nil {
		t.Fatal(err)
	}
	const q = `SELECT mean("soc") FROM "home_assistant"."autogen"."rivian" WHERE time > now() - 1h`
	sets, err := src.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	// Request formatting: POST /query, form-encoded, db and u/p bound.
	if gotMethod != http.MethodPost || gotPath != "/query" {
		t.Errorf("request: %s %s, want POST /query", gotMethod, gotPath)
	}
	if got := gotForm.Get("q"); got != q {
		t.Errorf("q = %q, want the query verbatim", got)
	}
	if got := gotForm.Get("db"); got != "home_assistant" {
		t.Errorf("db = %q, want home_assistant (Bucket is the database on 1.x)", got)
	}
	if got := gotForm.Get("u"); got != "admin" {
		t.Errorf("u = %q, want admin", got)
	}
	if got := gotForm.Get("p"); got != "s3cret" {
		t.Errorf("p = %q, want s3cret", got)
	}
	// Response normalization: one result set per series, rows keyed by column.
	if len(sets) != 2 {
		t.Fatalf("got %d result sets, want 2 (one per series)", len(sets))
	}
	want0 := []map[string]interface{}{
		{"time": "2026-12-01T00:00:00Z", "mean": 81.5},
		{"time": "2026-12-01T00:01:00Z", "mean": 80.25},
	}
	want1 := []map[string]interface{}{
		{"time": "2026-12-01T00:00:00Z", "max": 12.3},
	}
	if !equalRows(sets[0], want0) {
		t.Errorf("series 0 rows = %v, want %v", sets[0], want0)
	}
	if !equalRows(sets[1], want1) {
		t.Errorf("series 1 rows = %v, want %v", sets[1], want1)
	}
}

func TestSourceV1QueryAuthVariants(t *testing.T) {
	cases := []struct {
		name         string
		token        string
		wantU, wantP string
	}{
		{"bare token", "tok123", "tok123", ""},
		{"no token", "", "", ""},
		{"user:pass", "u1:p2", "u1", "p2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotForm url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				gotForm = r.PostForm
				_, _ = io.WriteString(w, `{"results":[],"error":""}`)
			}))
			defer srv.Close()
			src, err := NewSourceV1(&config.Influx{URL: srv.URL, Token: tc.token})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := src.Query(context.Background(), "SHOW MEASUREMENTS"); err != nil {
				t.Fatal(err)
			}
			if got := gotForm.Get("u"); got != tc.wantU {
				t.Errorf("u = %q, want %q", got, tc.wantU)
			}
			if got := gotForm.Get("p"); got != tc.wantP {
				t.Errorf("p = %q, want %q", got, tc.wantP)
			}
			if got := gotForm.Get("db"); got != "" {
				t.Errorf("db = %q, want empty (no Bucket set)", got)
			}
		})
	}
}

func TestSourceV1QueryErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		wantIn string
	}{
		{"server error field", 200, `{"results":[],"error":"unable to parse 'SHOW'"}`, "unable to parse"},
		{"statement error", 200, `{"results":[{"statement_id":0,"error":"field not found"}]}`, "field not found"},
		{"unauthorized", 401, `{"error":"insufficient credentials"}`, "401"},
		{"garbage body", 200, `not json`, "decode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			src, err := NewSourceV1(&config.Influx{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = src.Query(context.Background(), "SELECT 1")
			if err == nil || !strings.Contains(err.Error(), tc.wantIn) {
				t.Fatalf("Query error = %v, want one containing %q", err, tc.wantIn)
			}
		})
	}
}

func TestSourceV1QueryEmptyResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"statement_id":0}],"error":""}`)
	}))
	defer srv.Close()
	src, _ := NewSourceV1(&config.Influx{URL: srv.URL})
	sets, err := src.Query(context.Background(), "SELECT * FROM empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) != 0 {
		t.Fatalf("got %d sets, want 0", len(sets))
	}
}

func TestSourceV1Ping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ping" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent) // 1.x answers 204 on /ping
	}))
	defer srv.Close()
	src, _ := NewSourceV1(&config.Influx{URL: srv.URL})
	if err := src.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer bad.Close()
	src2, _ := NewSourceV1(&config.Influx{URL: bad.URL})
	if err := src2.Ping(context.Background()); err == nil {
		t.Fatal("ping against 401: want error")
	}
}

// ---------------------------------------------------------------- 2.x

// fluxTwoTables is a canned InfluxDB 2.x CSV response (the dialect the
// client parses): two tables, one series each.
const fluxTwoTables = `#datatype,string,long,dateTime:RFC3339,dateTime:RFC3339,dateTime:RFC3339,double,string,string
#group,false,false,true,true,false,false,true,true
#default,_result,,,,,,,
,result,table,_start,_stop,_time,_value,_field,_measurement
,,0,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,2026-12-01T00:00:00Z,81.5,soc,rivian
,,0,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,2026-12-01T00:01:00Z,80.25,soc,rivian
#datatype,string,long,dateTime:RFC3339,dateTime:RFC3339,dateTime:RFC3339,double,string,string
#group,false,false,true,true,false,false,true,true
#default,_result,,,,,,,
,result,table,_start,_stop,_time,_value,_field,_measurement
,,1,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,2026-12-01T00:00:00Z,12.3,kW,tesla
`

func TestSourceV2QueryFormatting(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotOrg string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotOrg = r.URL.Query().Get("org")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/csv")
		_, _ = io.WriteString(w, fluxTwoTables)
	}))
	defer srv.Close()

	src, err := NewSourceV2(&config.Influx{URL: srv.URL, Token: "test-token", Org: "home"})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const q = `from(bucket:"home_assistant") |> range(start:-1h) |> mean()`
	sets, err := src.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	// Request formatting: POST /api/v2/query, token auth, org bound.
	if gotMethod != http.MethodPost || gotPath != "/api/v2/query" {
		t.Errorf("request: %s %s, want POST /api/v2/query", gotMethod, gotPath)
	}
	if gotAuth != "Token test-token" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Token test-token")
	}
	if gotOrg != "home" {
		t.Errorf("org = %q, want home", gotOrg)
	}
	// The body is a JSON envelope {"query": "..."} — decode it rather
	// than matching the raw text (the client escapes ">").
	var envelope struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(gotBody), &envelope); err != nil {
		t.Fatalf("body is not the query envelope: %v (%q)", err, gotBody)
	}
	if envelope.Query != q {
		t.Errorf("body query = %q, want the flux query verbatim", envelope.Query)
	}
	// Response normalization: one result set per table, typed values.
	if len(sets) != 2 {
		t.Fatalf("got %d result sets, want 2 (one per Flux table)", len(sets))
	}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	stop := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	want0 := []map[string]interface{}{
		{"result": "_result", "table": int64(0), "_start": t0, "_stop": stop, "_time": t0, "_value": 81.5, "_field": "soc", "_measurement": "rivian"},
		{"result": "_result", "table": int64(0), "_start": t0, "_stop": stop, "_time": t1, "_value": 80.25, "_field": "soc", "_measurement": "rivian"},
	}
	want1 := []map[string]interface{}{
		{"result": "_result", "table": int64(1), "_start": t0, "_stop": stop, "_time": t0, "_value": 12.3, "_field": "kW", "_measurement": "tesla"},
	}
	if !equalRows(sets[0], want0) {
		t.Errorf("table 0 rows = %v,\nwant %v", sets[0], want0)
	}
	if !equalRows(sets[1], want1) {
		t.Errorf("table 1 rows = %v,\nwant %v", sets[1], want1)
	}
}

func TestSourceV2QueryServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":"invalid","message":"unresolved reference soc"}`)
	}))
	defer srv.Close()
	src, err := NewSourceV2(&config.Influx{URL: srv.URL, Token: "t", Org: "home"})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Query(context.Background(), `from(bucket:"x")`); err == nil {
		t.Fatal("400 response: want error")
	}
}

func TestSourceV2Ping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	src, err := NewSourceV2(&config.Influx{URL: srv.URL, Token: "t", Org: "home"})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	src2, _ := NewSourceV2(&config.Influx{URL: bad.URL, Token: "t", Org: "home"})
	defer src2.Close()
	if err := src2.Ping(context.Background()); err == nil {
		t.Fatal("ping against 500: want error")
	}
}

// ---------------------------------------------------------------- helpers

func equalRows(got, want []map[string]interface{}) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if len(got[i]) != len(want[i]) {
			return false
		}
		for k, wv := range want[i] {
			gv, ok := got[i][k]
			if !ok || gv != wv {
				return false
			}
		}
	}
	return true
}
