package influx

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
