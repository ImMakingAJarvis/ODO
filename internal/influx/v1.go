package influx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// maxBody bounds how much of a response we read, so a server that
// streams garbage cannot exhaust memory.
const maxBody = 64 << 20 // 64 MiB

// SourceV1 is the InfluxDB 1.x implementation: InfluxQL over the
// server's /query HTTP endpoint with plain net/http (no client
// library — 1.x has no official Go client worth the dependency).
//
// The database is bound at construction from config: Influx.Bucket is
// the database on 1.x (config.yaml.example). An empty Bucket leaves
// the database to the query itself.
//
// Authentication follows the convention internal/check established: a
// token of the form "user:password" is split into the u/p parameters;
// a bare token is sent as u=<token> with no password (1.x has no token
// auth of its own, and some setups run without auth).
type SourceV1 struct {
	baseURL string // trimmed of trailing "/"
	db      string
	user    string
	pass    string
	client  *http.Client
}

// NewSourceV1 validates the 1.x connection settings and returns the
// source. Callers should put their own deadline on ctx; the client
// imposes none of its own so long rebuild queries are not cut short.
func NewSourceV1(cfg *config.Influx) (*SourceV1, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("influx: influx.url is required — set it in config.yaml or export ODO_INFLUX_URL")
	}
	s := &SourceV1{
		baseURL: strings.TrimRight(cfg.URL, "/"),
		db:      strings.TrimSpace(cfg.Bucket),
		client:  &http.Client{},
	}
	if t := strings.TrimSpace(cfg.Token); t != "" {
		if u, p, ok := strings.Cut(t, ":"); ok {
			s.user, s.pass = u, p
		} else {
			s.user = t
		}
	}
	return s, nil
}

// v1Response is the JSON envelope InfluxDB 1.x returns from /query.
type v1Response struct {
	Results []v1Result `json:"results"`
	Error   string     `json:"error"`
}

type v1Result struct {
	StatementID int        `json:"statement_id"`
	Series      []v1Series `json:"series"`
	Error       string     `json:"error"`
}

type v1Series struct {
	Name    string          `json:"name"`
	Columns []string        `json:"columns"`
	Values  [][]interface{} `json:"values"`
}

// Query POSTs the InfluxQL to /query and flattens the response: one
// result set per series, in statement then series order. The series
// name is not carried in the row maps — recover the measurement from
// the query. Values keep their JSON types: float64 for numbers,
// string for timestamps and text, bool, nil for nulls.
func (s *SourceV1) Query(ctx context.Context, query string) ([][]map[string]interface{}, error) {
	out, err := s.post(ctx, query)
	if err != nil {
		return nil, err
	}
	var sets [][]map[string]interface{}
	for _, r := range out.Results {
		if r.Error != "" {
			return nil, fmt.Errorf("influx: v1 query: statement %d: %s", r.StatementID, r.Error)
		}
		for _, ser := range r.Series {
			sets = append(sets, ser.rows())
		}
	}
	return sets, nil
}

// post runs one InfluxQL statement and decodes the envelope, keeping
// the series names Query flattens away.
func (s *SourceV1) post(ctx context.Context, query string) (*v1Response, error) {
	form := url.Values{"q": {query}}
	if s.db != "" {
		form.Set("db", s.db)
	}
	if s.user != "" {
		form.Set("u", s.user)
	}
	if s.pass != "" {
		form.Set("p", s.pass)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("influx: v1 query: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("influx: v1 query: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("influx: v1 query: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("influx: v1 query: %s: %s", resp.Status, bodySnippet(body))
	}
	var out v1Response
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("influx: v1 query: decode response: %w", err)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("influx: v1 query: %s", out.Error)
	}
	return &out, nil
}

// haV1Tags are the tag keys HA's InfluxDB integration writes (spec
// §3.3): entity_id (the id without its domain) and domain. A 1.x
// `SELECT *` response does not mark which columns are tags, so every
// other column is treated as a field. A tag key HA adds later would
// surface as a field — a documented limitation, not a silent wrong.
var haV1Tags = map[string]bool{"entity_id": true, "domain": true}

// QueryEntity reads one entity's points over [start, end) with
// InfluxQL: SELECT * across every measurement (the unit is the
// measurement by default, so it cannot be assumed — spec §3.3),
// filtered on the entity_id tag, ordered by time. Rows are converted
// to Points (measurement from the series name, entity_id/domain to
// Tags, everything else to Fields) and the stream is sorted oldest
// first.
func (s *SourceV1) QueryEntity(ctx context.Context, entityID string, start, end time.Time) ([]Point, error) {
	if err := errEntityRange(entityID, start, end); err != nil {
		return nil, err
	}
	q := fmt.Sprintf("SELECT * FROM /.*/ WHERE \"entity_id\"=%s AND time >= %s AND time < %s ORDER BY time ASC",
		quoteInfluxQL(EntityTag(entityID)),
		quoteInfluxQL(start.UTC().Format(time.RFC3339Nano)),
		quoteInfluxQL(end.UTC().Format(time.RFC3339Nano)))
	out, err := s.post(ctx, q)
	if err != nil {
		return nil, err
	}
	var pts []Point
	for _, r := range out.Results {
		if r.Error != "" {
			return nil, fmt.Errorf("influx: v1 query: statement %d: %s", r.StatementID, r.Error)
		}
		for _, ser := range r.Series {
			sp, err := ser.points()
			if err != nil {
				return nil, err
			}
			pts = append(pts, sp...)
		}
	}
	sortPoints(pts)
	return pts, nil
}

// quoteInfluxQL renders s as a single-quoted string literal, doubling
// any embedded quotes.
func quoteInfluxQL(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// points converts one series' grid to Points: the time column is the
// timestamp, known HA tag columns go to Tags, every other column to
// Fields. Rows with an unparseable timestamp are skipped — InfluxDB
// always writes RFC3339, so a skip means a corrupt response.
func (ser v1Series) points() ([]Point, error) {
	timeIdx := -1
	for i, c := range ser.Columns {
		if c == "time" {
			timeIdx = i
			break
		}
	}
	if timeIdx < 0 {
		return nil, fmt.Errorf("influx: v1 series %q: no time column", ser.Name)
	}
	pts := make([]Point, 0, len(ser.Values))
	for _, v := range ser.Values {
		if timeIdx >= len(v) {
			continue
		}
		ts, ok := v[timeIdx].(string)
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		p := Point{
			Time:        t,
			Measurement: ser.Name,
			Tags:        map[string]string{},
			Fields:      map[string]interface{}{},
		}
		for i, c := range ser.Columns {
			if i == timeIdx || i >= len(v) || v[i] == nil {
				continue
			}
			if haV1Tags[c] {
				if s, ok := v[i].(string); ok {
					p.Tags[c] = s
				}
				continue
			}
			p.Fields[c] = v[i]
		}
		pts = append(pts, p)
	}
	return pts, nil
}

// Ping is the 1.x probe: GET /ping. InfluxDB 1.x answers 204 No
// Content (server version in X-Influxdb-Version); any other status is
// an error. The endpoint needs no credentials.
func (s *SourceV1) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/ping", nil)
	if err != nil {
		return fmt.Errorf("influx: v1 ping: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("influx: v1 ping: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("influx: v1 ping: %s", resp.Status)
	}
	return nil
}

// rows converts one series' column/value grid into row maps.
func (ser v1Series) rows() []map[string]interface{} {
	rows := make([]map[string]interface{}, 0, len(ser.Values))
	for _, v := range ser.Values {
		row := make(map[string]interface{}, len(ser.Columns))
		for i, c := range ser.Columns {
			if i < len(v) {
				row[c] = v[i]
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// bodySnippet trims a response body for error messages.
func bodySnippet(b []byte) string {
	t := strings.TrimSpace(string(b))
	if len(t) > 200 {
		t = t[:200] + "…"
	}
	return t
}
