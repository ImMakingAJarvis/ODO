// Package influx is ODO's read path to InfluxDB.
//
// One Source interface, two implementations picked at runtime from the
// config (spec §2): SourceV1 speaks the InfluxDB 1.x HTTP API over
// plain net/http, SourceV2 speaks InfluxDB 2.x through
// github.com/influxdata/influxdb-client-go. Everything that reads
// telemetry — the processor, `odo check`, the API — should go through
// Source so the version switch stays in one place.
//
// Query results are normalized to [][]map[string]interface{}: the outer
// slice holds one result set per series (1.x) or per Flux table (2.x),
// the inner slice holds the rows, and each row maps a column name to
// its value. Values arrive as they come off the wire — float64, string,
// bool, nil, and time.Time for Flux dateTime columns — so callers
// convert rather than the package guessing types.
package influx

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
)

// Source reads from an InfluxDB server. Implementations are safe for
// concurrent use (SourceV2's client is; SourceV1's http.Client is).
type Source interface {
	// Query runs query — InfluxQL on a 1.x source, Flux on a 2.x one —
	// and returns every result set it produced. An empty result is an
	// empty (possibly nil) slice, not an error.
	Query(ctx context.Context, query string) ([][]map[string]interface{}, error)

	// Ping reports whether the server is up and answering. 1.x: GET
	// /ping; 2.x: the client's ping through the generated API.
	Ping(ctx context.Context) error

	// QueryEntity returns every point HA recorded for one entity
	// between start (inclusive) and end (exclusive), oldest first —
	// the entity-scoped read the processor, check and API all need
	// (spec §2, §3.3). entityID may carry its domain (sensor.foo) or
	// not; the tag filter uses the id without the domain. Each Point
	// carries the measurement, the tag set (entity_id, domain, …) and
	// the fields pivoted onto one instant: HA's numeric state as
	// "value", a non-numeric state as "state", attributes as fields
	// (strings with a _str suffix), and a device_tracker's location
	// as latitude/longitude.
	QueryEntity(ctx context.Context, entityID string, start, end time.Time) ([]Point, error)
}

// NewSource picks the implementation from cfg.Influx.Version: 1 →
// SourceV1, 2 → SourceV2. It validates only what the clients themselves
// need (URL, and for 2.x the token and org); run config.Load for the
// full config validation.
func NewSource(cfg *config.Config) (Source, error) {
	if cfg == nil {
		return nil, errors.New("influx: nil config")
	}
	switch cfg.Influx.Version {
	case 1:
		return NewSourceV1(&cfg.Influx)
	case 2:
		return NewSourceV2(&cfg.Influx)
	default:
		return nil, fmt.Errorf("influx: unsupported influx.version %d — must be 1 (InfluxQL) or 2 (Flux)", cfg.Influx.Version)
	}
}
