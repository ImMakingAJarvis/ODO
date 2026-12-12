package influx

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	influxdb2 "github.com/influxdata/influxdb-client-go/v2"
	"github.com/influxdata/influxdb-client-go/v2/api"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// SourceV2 is the InfluxDB 2.x implementation: Flux queries through
// github.com/influxdata/influxdb-client-go (spec §2). The org is bound
// at construction (config: Influx.Org); queries run against it.
//
// Values keep the types the Flux CSV dialect converts to: float64 for
// double/long columns, time.Time for RFC3339 timestamps, string, bool,
// nil for empty.
type SourceV2 struct {
	client   influxdb2.Client
	queryAPI api.QueryAPI
	org      string
	bucket   string
}

// NewSourceV2 validates the 2.x connection settings and builds the
// client. config.Validate requires the token for 2.x; the org is
// required here too because every Flux query is org-scoped.
func NewSourceV2(cfg *config.Influx) (*SourceV2, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("influx: influx.url is required — set it in config.yaml or export ODO_INFLUX_URL")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("influx: influx.token is required for InfluxDB 2.x — export ODO_INFLUX_TOKEN or set it in config.yaml")
	}
	if strings.TrimSpace(cfg.Org) == "" {
		return nil, errors.New("influx: influx.org is required for InfluxDB 2.x — set it in config.yaml (the org your bucket belongs to)")
	}
	client := influxdb2.NewClient(cfg.URL, cfg.Token)
	return &SourceV2{
		client:   client,
		queryAPI: client.QueryAPI(cfg.Org),
		org:      cfg.Org,
		bucket:   strings.TrimSpace(cfg.Bucket),
	}, nil
}

// Query runs the Flux query and returns one result set per Flux table,
// in table order. Each row is the record's full column map (result,
// table, _start, _stop, _time, _value, _field, _measurement plus any
// group keys and pivot columns).
func (s *SourceV2) Query(ctx context.Context, query string) ([][]map[string]interface{}, error) {
	result, err := s.queryAPI.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("influx: v2 query: %w", err)
	}
	defer result.Close()

	var sets [][]map[string]interface{}
	var current []map[string]interface{}
	lastPos := -1
	for result.Next() {
		if pos := result.TablePosition(); pos != lastPos {
			if current != nil {
				sets = append(sets, current)
			}
			current = nil
			lastPos = pos
		}
		current = append(current, result.Record().Values())
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("influx: v2 query: %w", err)
	}
	if current != nil {
		sets = append(sets, current)
	}
	return sets, nil
}

// QueryEntity reads one entity's points over [start, end) with Flux:
// the raw bucket ranged and filtered on the entity_id tag (the id
// without its domain, spec §3.3). Flux answers one record per field,
// so records are pivoted onto Points — one per (measurement, time),
// every field of that instant merged in — and the stream is sorted
// oldest first (measurement breaks ties deterministically).
func (s *SourceV2) QueryEntity(ctx context.Context, entityID string, start, end time.Time) ([]Point, error) {
	if err := errEntityRange(entityID, start, end); err != nil {
		return nil, err
	}
	if s.bucket == "" {
		return nil, errors.New("influx: v2 entity query: influx.bucket is required — it names the raw-telemetry bucket HA writes")
	}
	flux := fmt.Sprintf("from(bucket:%q) |> range(start:%s, stop:%s) |> filter(fn: (r) => r.entity_id == %q)",
		s.bucket,
		start.UTC().Format(time.RFC3339Nano),
		end.UTC().Format(time.RFC3339Nano),
		EntityTag(entityID))
	result, err := s.queryAPI.Query(ctx, flux)
	if err != nil {
		return nil, fmt.Errorf("influx: v2 entity query: %w", err)
	}
	defer result.Close()

	type pkey struct {
		t time.Time
		m string
	}
	var order []pkey
	byKey := map[pkey]*Point{}
	for result.Next() {
		rec := result.Record()
		k := pkey{t: rec.Time(), m: rec.Measurement()}
		p, ok := byKey[k]
		if !ok {
			p = &Point{Time: rec.Time(), Measurement: rec.Measurement(), Tags: map[string]string{}, Fields: map[string]interface{}{}}
			byKey[k] = p
			order = append(order, k)
		}
		for name, v := range rec.Values() {
			if strings.HasPrefix(name, "_") || name == "result" || name == "table" {
				continue
			}
			if sv, ok := v.(string); ok {
				p.Tags[name] = sv
			}
		}
		if field := rec.Field(); field != "" && !strings.HasPrefix(field, "_") {
			if v := rec.Value(); v != nil {
				p.Fields[field] = v
			}
		}
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("influx: v2 entity query: %w", err)
	}
	pts := make([]Point, 0, len(order))
	for _, k := range order {
		pts = append(pts, *byKey[k])
	}
	sort.SliceStable(pts, func(i, j int) bool {
		if !pts[i].Time.Equal(pts[j].Time) {
			return pts[i].Time.Before(pts[j].Time)
		}
		return pts[i].Measurement < pts[j].Measurement
	})
	return pts, nil
}

// Ping is the 2.x probe: the client's ping (GET /ping through the
// generated API). Ready() is the heavier /health check `odo check`
// uses itself; Ping is the light one for a Source.
func (s *SourceV2) Ping(ctx context.Context) error {
	ok, err := s.client.Ping(ctx)
	if err != nil {
		return fmt.Errorf("influx: v2 ping: %w", err)
	}
	if !ok {
		return errors.New("influx: v2 ping: server did not answer")
	}
	return nil
}

// Close releases the client's connections. Source does not declare
// Close; type-assert (*influx.SourceV2) when the caller owns the
// source's lifetime.
func (s *SourceV2) Close() {
	s.client.Close()
}
