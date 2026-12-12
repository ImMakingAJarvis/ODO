package influx

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Point is one InfluxDB point normalized across the 1.x and 2.x wire
// formats: when it happened, which measurement it came from, its tag
// set, and its fields.
//
// Home Assistant's InfluxDB schema (spec §3.3) maps onto Point like
// this:
//
//   - the entity_id tag holds the entity id WITHOUT its domain
//     (sensor.tesla_odometer → tesla_odometer); the domain tag holds
//     sensor, device_tracker, … — both land in Tags;
//   - a numeric state arrives as the field "value" (float64);
//   - a non-numeric state (gear "P", "Charging") arrives as the field
//     "state" (string);
//   - every attribute becomes a field; string attributes carry a
//     "_str" suffix (e.g. friendly_name_str, installed_version_str);
//   - a device_tracker's location is the fields "latitude" and
//     "longitude" (float64) on its series.
//
// QueryEntity returns points already pivoted onto this shape: one Point
// per (measurement, time), with every column of that instant merged
// into Fields.
type Point struct {
	Time        time.Time
	Measurement string
	Tags        map[string]string
	Fields      map[string]interface{}
}

// Float returns the named field as a float64. Booleans are rejected —
// HA writes numbers, and silently accepting true as 1 hides schema
// drift.
func (p Point) Float(name string) (float64, bool) {
	v, ok := p.Fields[name].(float64)
	return v, ok
}

// String returns the named field as text: strings as they are, numbers
// formatted without a trailing .0 where possible (HA's value fields are
// floats, e.g. 85.0 → "85").
func (p Point) String(name string) (string, bool) {
	switch v := p.Fields[name].(type) {
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}

// State returns the entity's state as text, following HA's schema: the
// "state" field when the state was non-numeric, otherwise the "value"
// field rendered as text. It reports false when neither is present.
func State(p Point) (string, bool) {
	if s, ok := p.String("state"); ok {
		return s, true
	}
	if v, ok := p.Float("value"); ok {
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// EntityTag maps an HA entity_id to its InfluxDB entity_id tag: the id
// without the domain (spec §3.3). An id with no dot is its own tag.
func EntityTag(entityID string) string {
	if i := strings.Index(entityID, "."); i >= 0 {
		return entityID[i+1:]
	}
	return entityID
}

// sortPoints orders points by time (ascending), keeping the incoming
// order of points that share a timestamp.
func sortPoints(pts []Point) {
	sort.SliceStable(pts, func(i, j int) bool { return pts[i].Time.Before(pts[j].Time) })
}

// errEntityRange rejects empty or inverted windows before they reach
// the server, where the error would be cryptic.
func errEntityRange(entityID string, start, end time.Time) error {
	if strings.TrimSpace(entityID) == "" {
		return fmt.Errorf("influx: entity query: empty entity id")
	}
	if !end.After(start) {
		return fmt.Errorf("influx: entity query for %q: end %s is not after start %s", entityID, end.Format(time.RFC3339), start.Format(time.RFC3339))
	}
	return nil
}
