// Package config loads ODO's two YAML files — config.yaml (Home
// Assistant + InfluxDB connection, server, processor tuning) and
// vehicles.yaml (per-car signal maps) — overlays environment variables
// on top of the file values, and validates the result.
//
// File resolution (Load):
//
//	config.yaml    <- ODO_CONFIG_PATH, or ./config.yaml
//	vehicles.yaml  <- ODO_VEHICLES_PATH, or ./vehicles.yaml
//
// Environment overlay (a non-empty env var wins over the file):
//
//	ODO_HA_URL, ODO_HA_TOKEN, ODO_INFLUX_URL, ODO_INFLUX_VERSION
//
// plus ODO_INFLUX_TOKEN, so the InfluxDB secret can also stay out of
// the repo (spec §0.6: secrets live in the env file, never in config).
//
// Both files are parsed strictly: an unknown key is an error, so typos
// in config.yaml fail loudly instead of being silently ignored.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Default file names, used when the path env vars are unset.
const (
	DefaultConfigPath   = "config.yaml"
	DefaultVehiclesPath = "vehicles.yaml"
)

// Config is the parsed config.yaml.
type Config struct {
	HA        HA        `yaml:"ha"`
	Influx    Influx    `yaml:"influx"`
	Server    Server    `yaml:"server"`
	Processor Processor `yaml:"processor"`
}

// HA is the Home Assistant connection. The token is a long-lived access
// token (Profile → Security); prefer ODO_HA_TOKEN over the file.
type HA struct {
	URL   string `yaml:"url"`
	Token string `yaml:"token"`
}

// Influx is the InfluxDB connection. Version picks the client: 1 for
// InfluxDB 1.x (Bucket is then the database), 2 for InfluxDB 2.x (Org +
// Bucket). ProcessedBucket is where `odo rebuild` and the processor
// write derived events (spec v1.1 §5.7); it defaults to "odo".
type Influx struct {
	Version         int    `yaml:"version"`
	URL             string `yaml:"url"`
	Token           string `yaml:"token"`
	Org             string `yaml:"org"`
	Bucket          string `yaml:"bucket"`
	ProcessedBucket string `yaml:"processed_bucket"`
}

// Server is the HTTP listen address (the deploy uses port 8787).
type Server struct {
	Listen string `yaml:"listen"`
}

// Processor tunes the drive/charge state machines. MergeGapMin is the
// spec §5.2 drive-merge gap: two drives separated by less than this
// many minutes are one drive.
type Processor struct {
	PollIntervalSec int     `yaml:"poll_interval_sec"`
	MergeGapMin     float64 `yaml:"merge_gap_min"`
}

// Vehicle is one entry of vehicles.yaml (spec §3.5). Signals maps a
// canonical signal name (soc, range, odometer, location, gear,
// charging_state, …) to its HA entity_id; missing optional signals
// degrade gracefully (spec §5.6). GearMap/ChargingMap map canonical
// states to the raw state strings each integration reports.
type Vehicle struct {
	ID          string              `yaml:"id"` // slug used in URLs and the store
	Name        string              `yaml:"name"`
	Make        string              `yaml:"make"`
	Accent      string              `yaml:"accent"` // amber | coral (spec §7 tokens)
	UsableKWh   KWh                 `yaml:"usable_kwh"`
	Signals     map[string]string   `yaml:"signals"`
	GearMap     map[string][]string `yaml:"gear_map"`
	ChargingMap map[string][]string `yaml:"charging_map"`
}

// vehiclesFile is the top level of vehicles.yaml.
type vehiclesFile struct {
	Vehicles []Vehicle `yaml:"vehicles"`
}

// KWh is a battery pack capacity in kWh. The spec lets a user leave a
// TODO(nathan) placeholder where a real number goes; a placeholder (or
// an empty value) loads as 0, and energy estimates skip until a real
// capacity is filled in.
type KWh float64

// UnmarshalYAML accepts a number, or any placeholder string.
func (k *KWh) UnmarshalYAML(node *yaml.Node) error {
	var f float64
	if err := node.Decode(&f); err == nil {
		*k = KWh(f)
		return nil
	}
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("usable_kwh: expected a number or a TODO placeholder, got %q", node.Value)
	}
	*k = 0 // TODO(nathan) placeholder — see the type doc
	return nil
}

// Load reads config.yaml and vehicles.yaml from the paths named by
// ODO_CONFIG_PATH and ODO_VEHICLES_PATH, or from the working directory
// when those are unset. Environment variables overlay the file values
// (see the package doc). The returned Config is validated.
func Load() (*Config, []Vehicle, error) {
	return LoadFrom(
		envOr("ODO_CONFIG_PATH", DefaultConfigPath),
		envOr("ODO_VEHICLES_PATH", DefaultVehiclesPath),
	)
}

// LoadFrom is Load with explicit paths. It applies the same environment
// overlay, defaults and validation, so tests (and callers that resolve
// paths themselves) get identical behaviour.
func LoadFrom(configPath, vehiclesPath string) (*Config, []Vehicle, error) {
	cfgData, err := readFile(configPath, DefaultConfigPath, "ODO_CONFIG_PATH")
	if err != nil {
		return nil, nil, err
	}
	var cfg Config
	if err := unmarshal(cfgData, configPath, &cfg); err != nil {
		return nil, nil, err
	}

	vehData, err := readFile(vehiclesPath, DefaultVehiclesPath, "ODO_VEHICLES_PATH")
	if err != nil {
		return nil, nil, err
	}
	var vf vehiclesFile
	if err := unmarshal(vehData, vehiclesPath, &vf); err != nil {
		return nil, nil, err
	}

	if err := applyEnv(&cfg); err != nil {
		return nil, nil, err
	}
	applyDefaults(&cfg, vf.Vehicles)
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	if err := validateVehicles(vf.Vehicles); err != nil {
		return nil, nil, err
	}
	return &cfg, vf.Vehicles, nil
}

// Validate checks the required fields and returns a descriptive error
// naming the field and the env var that can supply it.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.HA.URL) == "" {
		return errors.New("config: ha.url is required — set it in config.yaml or export ODO_HA_URL (see config.yaml.example)")
	}
	if strings.TrimSpace(c.HA.Token) == "" {
		return errors.New("config: ha.token is required — export ODO_HA_TOKEN or set it in config.yaml (long-lived access token; secrets stay out of the repo)")
	}
	if strings.TrimSpace(c.Influx.URL) == "" {
		return errors.New("config: influx.url is required — set it in config.yaml or export ODO_INFLUX_URL")
	}
	switch c.Influx.Version {
	case 1, 2:
	default:
		return fmt.Errorf("config: influx.version must be 1 or 2, got %d", c.Influx.Version)
	}
	if c.Influx.Version == 2 && strings.TrimSpace(c.Influx.Token) == "" {
		return errors.New("config: influx.token is required for InfluxDB 2.x — export ODO_INFLUX_TOKEN or set it in config.yaml")
	}
	return nil
}

func validateVehicles(vs []Vehicle) error {
	if len(vs) == 0 {
		return errors.New("config: vehicles.yaml defines no vehicles — add at least one (see vehicles.yaml.example)")
	}
	seen := make(map[string]bool, len(vs))
	for i, v := range vs {
		if strings.TrimSpace(v.ID) == "" {
			return fmt.Errorf("config: vehicles[%d]: id is required (the slug used in URLs and the store)", i)
		}
		if seen[v.ID] {
			return fmt.Errorf("config: vehicles[%d]: duplicate id %q — ids must be unique", i, v.ID)
		}
		seen[v.ID] = true
		switch v.Accent {
		case "", "amber", "coral":
		default:
			return fmt.Errorf("config: vehicle %q: accent must be amber or coral (spec §7 tokens), got %q", v.ID, v.Accent)
		}
	}
	return nil
}

// applyEnv overlays the environment on the file-loaded config; a non-empty
// var wins, an unset or empty one leaves the file value alone.
func applyEnv(c *Config) error {
	if v := os.Getenv("ODO_HA_URL"); v != "" {
		c.HA.URL = v
	}
	if v := os.Getenv("ODO_HA_TOKEN"); v != "" {
		c.HA.Token = v
	}
	if v := os.Getenv("ODO_INFLUX_URL"); v != "" {
		c.Influx.URL = v
	}
	if v := os.Getenv("ODO_INFLUX_TOKEN"); v != "" {
		c.Influx.Token = v
	}
	if v := os.Getenv("ODO_INFLUX_VERSION"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || (n != 1 && n != 2) {
			return fmt.Errorf("config: ODO_INFLUX_VERSION must be 1 or 2, got %q", v)
		}
		c.Influx.Version = n
	}
	return nil
}

// applyDefaults fills the zero-valued fields with the documented
// defaults, after the env overlay so an explicit value always wins.
func applyDefaults(c *Config, vs []Vehicle) {
	if c.Influx.Version == 0 {
		c.Influx.Version = 2 // HA's InfluxDB integration writes 2.x
	}
	if c.Influx.ProcessedBucket == "" {
		c.Influx.ProcessedBucket = "odo"
	}
	if c.Server.Listen == "" {
		c.Server.Listen = ":8787"
	}
	if c.Processor.PollIntervalSec == 0 {
		c.Processor.PollIntervalSec = 60 // spec §2: the processor ticks every 60 s
	}
	if c.Processor.MergeGapMin == 0 {
		c.Processor.MergeGapMin = 3 // spec §5.2
	}
	for i := range vs {
		if vs[i].Name == "" {
			vs[i].Name = vs[i].ID
		}
	}
}

func readFile(path, defaultName, pathEnv string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config: %s: not found — copy %s.example to %s, or set %s to your file", path, defaultName, path, pathEnv)
		}
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	return b, nil
}

func unmarshal(data []byte, path string, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // strict: typos in the YAML are errors, not silence
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty file: zero values; Validate reports what is missing
		}
		return fmt.Errorf("config: parse %s: %w", path, err)
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
