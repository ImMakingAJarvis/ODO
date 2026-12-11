// Package discover drafts vehicles.yaml from Home Assistant (spec
// §3.2): GET /api/states, keep the car entities, map each one to a
// canonical signal (soc, range, odometer, …), group the matches per
// car and render the result as vehicles.yaml.
//
// The entity ids the integrations publish are guesses in the spec's
// table — discovery always uses the real ids found in the instance.
// Missing optional signals degrade gracefully (§5.6); a vehicle whose
// required signals are incomplete is still drafted, and Write reports
// what is missing on stderr so `odo check` can confirm after a review.
package discover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ImMakingAJarvis/odo/internal/config"
	"go.yaml.in/yaml/v3"
)

// httpTimeout bounds the /api/states call so `odo discover` never
// hangs on a dead host (same bound as internal/check).
const httpTimeout = 15 * time.Second

// maxStatesBody caps the response read: a large HA instance has
// thousands of entities, but /api/states should stay well under this.
const maxStatesBody = 64 << 20 // 64 MiB

// carRE is the spec §3.2 filter: an entity is a car entity when its
// entity_id or friendly_name mentions the car (case-insensitive).
var carRE = regexp.MustCompile(`(?i)tesla|rivian|r1t|r1s|r2|model_?[3ysx]|cybertruck`)

// rivianRE picks the make for a car key ("rivian", "r1t", …).
var rivianRE = regexp.MustCompile(`(?i)rivian|^r1[ts]$|^r2$`)

// carKeyRE extracts the car key from an entity_id or friendly_name:
// the same filter as carRE but with the longest alternatives first
// ("tesla model y" wins over "tesla"), so every entity of one car
// groups under the same id. carRE stays the plain filter.
var carKeyRE = regexp.MustCompile(`(?i)rivian|r1t|r1s|r2|cybertruck|tesla[_ ]?model[_ ]?[3ysx]|tesla`)

// requiredSignals are the ✱ signals of spec §3.2 — v1 does not work
// without them (same list internal/check uses).
var requiredSignals = []string{"soc", "range", "odometer", "location", "gear", "charging_state"}

// state is one element of GET /api/states.
type state struct {
	EntityID   string                 `json:"entity_id"`
	State      string                 `json:"state"`
	Attributes map[string]interface{} `json:"attributes"`
}

// pattern maps an entity-name suffix to a canonical signal (spec
// §3.2 table). Suffixes are matched against the entity name (the part
// after the domain dot) as a trailing segment, longest first, so
// "…_charger_power" maps to charger_power and not to power. domains,
// when set, restricts the entity's HA domain.
type pattern struct {
	signal   string
	domains  []string
	suffixes []string
}

// patterns is the signal table, most specific entries first. The
// per-make examples from the spec are all covered; the generic
// fallbacks (_range, _power, …) catch the ids an integration actually
// publishes when they differ from the table's guesses.
var patterns = []pattern{
	{signal: "soc", suffixes: []string{"_battery_level", "_battery_state_of_charge", "_state_of_charge", "_soc"}},
	{signal: "range", suffixes: []string{"_battery_range", "_estimated_vehicle_range", "_battery_remaining_range", "_remaining_range", "_range"}},
	{signal: "odometer", suffixes: []string{"_odometer", "_vehicle_mileage", "_mileage"}},
	{signal: "location", domains: []string{"device_tracker"}, suffixes: []string{"_location_tracker", "_location", ""}},
	{signal: "gear", suffixes: []string{"_shift_state", "_gear_selector", "_gear"}},
	{signal: "charging_state", suffixes: []string{"_charger_state", "_charging_state", "_charge_state", "_charging"}},
	{signal: "plugged_in", domains: []string{"binary_sensor"}, suffixes: []string{"_charge_cable_connected", "_charge_cable", "_charger_connection", "_plugged_in"}},
	{signal: "charger_power", suffixes: []string{"_charger_power", "_charging_power"}},
	{signal: "energy_added", suffixes: []string{"_charge_energy_added", "_charging_energy_delivered", "_energy_added"}},
	{signal: "charge_limit", suffixes: []string{"_charge_limit"}},
	{signal: "speed", suffixes: []string{"_speed"}},
	{signal: "power", suffixes: []string{"_power"}},
	{signal: "elevation", suffixes: []string{"_altitude", "_elevation"}},
	{signal: "power_state", suffixes: []string{"_power_state"}},
	{signal: "temp_inside", suffixes: []string{"_inside_temperature", "_temperature_inside", "_cabin_temperature"}},
	{signal: "temp_outside", suffixes: []string{"_outside_temperature", "_temperature_outside", "_ambient_temperature"}},
	{signal: "locked", suffixes: []string{"_locked_state", "_lock"}},
	{signal: "sw_version", suffixes: []string{"_ota_status_current_version", "_current_version", "_software_update"}},
}

// tireDirs maps the direction tokens of a tire-pressure entity name to
// the canonical per-wheel signals (spec §3.2, optional).
var tireDirs = []struct {
	signal string
	tokens []string
}{
	{"tire_fl", []string{"front_left", "frontleft", "front-left", "fl"}},
	{"tire_fr", []string{"front_right", "frontright", "front-right", "fr"}},
	{"tire_rl", []string{"rear_left", "rearleft", "rear-left", "rl"}},
	{"tire_rr", []string{"rear_right", "rearright", "rear-right", "rr"}},
}

// ---------------------------------------------------------------- HTTP

// fetchStates GETs cfg.HA.URL + /api/states with the bearer token and
// decodes the state list. Non-200, unreadable and non-JSON bodies are
// errors; 401/403 carry the long-lived-token hint (README: "HA returns
// 401 / discovery finds nothing").
func fetchStates(ctx context.Context, cfg *config.Config) ([]state, error) {
	if strings.TrimSpace(cfg.HA.URL) == "" {
		return nil, errors.New("discover: ha.url is required — set it in config.yaml or export ODO_HA_URL")
	}
	if strings.TrimSpace(cfg.HA.Token) == "" {
		return nil, errors.New("discover: ha.token is required — export ODO_HA_TOKEN (a long-lived access token)")
	}
	url := strings.TrimRight(cfg.HA.URL, "/") + "/api/states"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("discover: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.HA.Token)

	client := &http.Client{Timeout: httpTimeout}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("discover: GET %s: %w", url, ctx.Err())
		}
		return nil, fmt.Errorf("discover: GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatesBody))
	if err != nil {
		return nil, fmt.Errorf("discover: read %s: %w", url, err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("discover: HA returned %s — ODO_HA_TOKEN must be a long-lived access token (HA profile → Security), not a session token", resp.Status)
	case resp.StatusCode != http.StatusOK:
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, fmt.Errorf("discover: HA returned %s: %s", resp.Status, snippet)
	}

	var states []state
	if err := json.Unmarshal(body, &states); err != nil {
		return nil, fmt.Errorf("discover: parse %s JSON: %w", url, err)
	}
	return states, nil
}

// Discover fetches HA's /api/states and returns one Vehicle per car
// found, with Signals mapped to the canonical names (spec §3.2). It is
// an error when the request fails or no car entities exist at all — a
// draft with nothing in it would only confuse.
func Discover(ctx context.Context, cfg *config.Config) ([]config.Vehicle, error) {
	if cfg == nil {
		return nil, errors.New("discover: nil config")
	}
	states, err := fetchStates(ctx, cfg)
	if err != nil {
		return nil, err
	}
	vs := MatchCarVehicles(states)
	if len(vs) == 0 {
		return nil, fmt.Errorf("discover: no car entities in %s /api/states — is the Tesla/Rivian integration loaded? (filter: %s)", cfg.HA.URL, carRE.String())
	}
	return vs, nil
}

// ---------------------------------------------------------------- match

// match is one entity mapped to a canonical signal of one car.
type match struct {
	carKey   string // car identity, lowercased (see matchEntity)
	signal   string
	entityID string
}

// matchEntity applies the §3.2 car filter and the signal table to one
// state. The longest matching suffix wins ("…_charger_power" is
// charger_power, not power). The car key comes from the car token in
// the entity_id or friendly_name ("tesla_model_y"), NOT from stripping
// the signal suffix — stripping would split one car into several ids
// ("tesla_model_y" vs "tesla_model_y_estimated"). Entities that are
// not car entities, and car entities that match no signal, are
// skipped.
func matchEntity(st state) (match, bool) {
	domain, name, ok := strings.Cut(st.EntityID, ".")
	if !ok || name == "" {
		return match{}, false
	}
	friendly, _ := st.Attributes["friendly_name"].(string)
	if !carRE.MatchString(st.EntityID) && !carRE.MatchString(friendly) {
		return match{}, false
	}

	best, bestSuffix := match{}, ""
	for _, p := range patterns {
		if len(p.domains) > 0 && !hasString(p.domains, domain) {
			continue
		}
		for _, s := range p.suffixes {
			if s == "" {
				// Whole-name match (device_tracker.<car>): the
				// weakest candidate — any suffixed match wins.
				if domain == "device_tracker" && bestSuffix == "" && best.signal == "" {
					best = match{signal: p.signal}
				}
				continue
			}
			if strings.HasSuffix(name, s) && len(s) >= len(bestSuffix) {
				best, bestSuffix = match{signal: p.signal, entityID: st.EntityID}, s
			}
		}
	}
	if best.signal == "" && bestSuffix == "" {
		if sig := tireSignal(name); sig != "" {
			best = match{signal: sig, entityID: st.EntityID}
		}
	}
	if best.signal == "" {
		return match{}, false
	}
	if best.entityID == "" { // bare device_tracker: set above
		best.entityID = st.EntityID
	}

	// Car key: the car token in the entity_id, else in the friendly
	// name, else the name minus the signal suffix.
	best.carKey = carToken(st.EntityID)
	if best.carKey == "" {
		best.carKey = carToken(friendly)
	}
	if best.carKey == "" && bestSuffix != "" {
		best.carKey = strings.TrimSuffix(name, bestSuffix)
	}
	best.carKey = strings.ToLower(best.carKey)
	return best, true
}

// tireSignal maps a tire-pressure entity name to its wheel signal.
func tireSignal(name string) string {
	if !strings.Contains(name, "tire") && !strings.Contains(name, "tpms") {
		return ""
	}
	segs := strings.Split(strings.ToLower(name), "_")
	for _, d := range tireDirs {
		for _, tok := range d.tokens {
			if strings.Contains(name, tok) || hasString(segs, tok) {
				return d.signal
			}
		}
	}
	return ""
}

// carToken extracts the car key from one string: the longest car-regex
// match ("tesla_model_y" over "tesla"), with spaces folded to
// underscores.
func carToken(s string) string {
	if m := carKeyRE.FindString(strings.ToLower(s)); m != "" {
		return strings.ReplaceAll(m, " ", "_")
	}
	return ""
}

// MatchCarVehicles is the pure matching core of Discover: it filters
// the states to car entities, maps each to a canonical signal, groups
// by car and renders one Vehicle per car. The result is deterministic
// (cars sorted by id, signals per car in table order). When two
// entities of one car match the same signal, the first in /api/states
// order wins.
func MatchCarVehicles(states []state) []config.Vehicle {
	byCar := map[string][]match{}
	var order []string
	for _, st := range states {
		m, ok := matchEntity(st)
		if !ok {
			continue
		}
		if _, seen := byCar[m.carKey]; !seen {
			order = append(order, m.carKey)
		}
		byCar[m.carKey] = append(byCar[m.carKey], m)
	}
	sort.Strings(order)

	vs := make([]config.Vehicle, 0, len(order))
	for _, key := range order {
		v := config.Vehicle{
			ID:          key,
			Name:        humanize(key),
			Make:        makeOf(key),
			Signals:     map[string]string{},
			GearMap:     defaultGearMap(),
			ChargingMap: defaultChargingMap(),
		}
		if v.Make == "rivian" {
			v.Accent = "amber"
		} else {
			v.Accent = "coral"
		}
		for _, m := range byCar[key] {
			if _, dup := v.Signals[m.signal]; !dup {
				v.Signals[m.signal] = m.entityID
			}
		}
		vs = append(vs, v)
	}
	return vs
}

func makeOf(carKey string) string {
	if rivianRE.MatchString(carKey) {
		return "rivian"
	}
	return "tesla"
}

// humanize turns a car key into a display name: "tesla_model_y" →
// "Tesla Model Y", "r1t" → "R1T". Drafts are reviewed by the owner,
// so an imperfect name is fine — the id is what the store uses.
func humanize(key string) string {
	upper := map[string]string{"r1t": "R1T", "r1s": "R1S", "r2": "R2", "tesla": "Tesla", "rivian": "Rivian", "cybertruck": "Cybertruck"}
	parts := strings.Split(key, "_")
	for i, p := range parts {
		if u, ok := upper[p]; ok {
			parts[i] = u
		} else if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func defaultGearMap() map[string][]string {
	return map[string][]string{
		"park":    {"P", "park", "parked"},
		"drive":   {"D", "drive"},
		"reverse": {"R", "reverse"},
		"neutral": {"N", "neutral"},
	}
}

func defaultChargingMap() map[string][]string {
	return map[string][]string{
		"charging": {"charging", "charging_active", "Charging"},
		"complete": {"complete", "charging_complete", "Complete"},
	}
}

// ---------------------------------------------------------------- draft

// vehiclesFile is the top level of vehicles.yaml (the config package
// keeps its own copy unexported; the shape is identical, so a draft
// loads back with config.LoadFrom's strict parser).
type vehiclesFile struct {
	Vehicles []config.Vehicle `yaml:"vehicles"`
}

const draftHeader = `# ODO vehicles.yaml — drafted by "odo discover" (spec §3.2).
# Review the entity ids against your HA instance, fill in usable_kwh
# (a 0 loads but skips energy estimates), and keep the signals you
# need: required are soc, range, odometer, location, gear,
# charging_state; optional ones degrade gracefully when missing.
`

// Draft renders the vehicles as vehicles.yaml content. yaml.v3 sorts
// map keys, so the output is deterministic.
func Draft(vs []config.Vehicle) ([]byte, error) {
	data, err := yaml.Marshal(vehiclesFile{Vehicles: vs})
	if err != nil {
		return nil, fmt.Errorf("discover: marshal vehicles.yaml: %w", err)
	}
	return append([]byte(draftHeader), data...), nil
}

// Write is the `odo discover` engine: it discovers the cars, merges
// them into the existing vehicles (user-edited fields — name, accent,
// usable_kwh, the maps — win; discovered entity ids update the signal
// map; cars discovery finds that no existing entry covers are
// appended), and writes the result to outPath. It prints a one-line
// summary and a warning per missing required signal to stderr.
func Write(ctx context.Context, cfg *config.Config, existing []config.Vehicle, outPath string) error {
	found, err := Discover(ctx, cfg)
	if err != nil {
		return err
	}
	merged := Merge(existing, found)

	data, err := Draft(merged)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(outPath); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("discover: create %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return fmt.Errorf("discover: write %s: %w", outPath, err)
	}

	fmt.Fprintf(os.Stderr, "odo discover: wrote %d vehicle(s) to %s\n", len(merged), outPath)
	for _, v := range found {
		for _, sig := range requiredSignals {
			if _, ok := v.Signals[sig]; !ok {
				fmt.Fprintf(os.Stderr, "odo discover: warning: %s: required signal %s not found in HA — add it by hand or enable the entity\n", v.ID, sig)
			}
		}
	}
	return nil
}

// Merge folds the discovered vehicles into the existing ones: a
// discovered car updates the signal map of the first existing vehicle
// of the same make (or id) and keeps every signal discovery did not
// find; a discovered car no existing entry covers is appended. The
// existing vehicles' other fields are never touched.
func Merge(existing, found []config.Vehicle) []config.Vehicle {
	out := append([]config.Vehicle(nil), existing...)
	// used[i] tracks whether existing vehicle i already took a
	// discovered car; it grows with out so the scan below stays in
	// bounds when a discovered car is appended.
	used := make([]bool, len(out))
	for _, f := range found {
		idx := -1
		for i := range out {
			if used[i] {
				continue
			}
			if out[i].Make == f.Make || strings.EqualFold(out[i].ID, f.ID) {
				idx = i
				break
			}
		}
		if idx < 0 {
			out = append(out, f)
			used = append(used, true) // the appended car is its own match
			continue
		}
		used[idx] = true
		e := &out[idx]
		if e.Signals == nil {
			e.Signals = map[string]string{}
		}
		for sig, id := range f.Signals {
			e.Signals[sig] = id
		}
	}
	return out
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}