package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validConfig = `
ha:
  url: http://homeassistant.local:8123
  token: ha-token
influx:
  version: 2
  url: http://influxdb:8086
  token: influx-token
  org: home
  bucket: home_assistant
`

const validVehicles = `
vehicles:
  - id: rivian
    name: "Rivian"
    make: rivian
    accent: amber
    usable_kwh: 135
    signals:
      soc: sensor.rivian_battery_state_of_charge
      location: device_tracker.rivian_location
    gear_map: { park: ["P", "park"], drive: ["D", "R", "N"] }
`

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func loadPair(t *testing.T, cfg, veh string) (*Config, []Vehicle, error) {
	t.Helper()
	return LoadFrom(cfg, veh)
}

func TestLoadFromValid(t *testing.T) {
	dir := t.TempDir()
	cfg, vs, err := loadPair(t,
		write(t, dir, "config.yaml", validConfig),
		write(t, dir, "vehicles.yaml", validVehicles))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HA.URL != "http://homeassistant.local:8123" || cfg.HA.Token != "ha-token" {
		t.Errorf("ha = %+v", cfg.HA)
	}
	if cfg.Influx.Version != 2 || cfg.Influx.Org != "home" || cfg.Influx.Bucket != "home_assistant" {
		t.Errorf("influx = %+v", cfg.Influx)
	}
	if len(vs) != 1 {
		t.Fatalf("vehicles = %d", len(vs))
	}
	v := vs[0]
	if v.ID != "rivian" || v.Name != "Rivian" || v.Make != "rivian" || v.Accent != "amber" {
		t.Errorf("vehicle = %+v", v)
	}
	if v.UsableKWh != 135 {
		t.Errorf("usable_kwh = %v", v.UsableKWh)
	}
	if v.Signals["soc"] != "sensor.rivian_battery_state_of_charge" {
		t.Errorf("signals = %v", v.Signals)
	}
	if len(v.GearMap["drive"]) != 3 {
		t.Errorf("gear_map = %v", v.GearMap)
	}
}

func TestDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, vs, err := loadPair(t,
		write(t, dir, "config.yaml", "ha:\n  url: http://ha:8123\n  token: t\ninflux:\n  url: http://influx:8086\n  token: t\n"),
		write(t, dir, "vehicles.yaml", "vehicles:\n  - id: tesla\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Influx.Version != 2 {
		t.Errorf("version default = %d, want 2", cfg.Influx.Version)
	}
	if cfg.Influx.ProcessedBucket != "odo" {
		t.Errorf("processed_bucket default = %q, want odo", cfg.Influx.ProcessedBucket)
	}
	if cfg.Server.Listen != ":8787" {
		t.Errorf("listen default = %q", cfg.Server.Listen)
	}
	if cfg.Processor.PollIntervalSec != 60 || cfg.Processor.MergeGapMin != 3 {
		t.Errorf("processor defaults = %+v", cfg.Processor)
	}
	if vs[0].Name != "tesla" {
		t.Errorf("name should default to id, got %q", vs[0].Name)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Setenv("ODO_HA_URL", "http://env-ha:8123")
	t.Setenv("ODO_HA_TOKEN", "env-token")
	t.Setenv("ODO_INFLUX_URL", "http://env-influx:8086")
	t.Setenv("ODO_INFLUX_VERSION", "1")
	dir := t.TempDir()
	cfg, _, err := loadPair(t,
		write(t, dir, "config.yaml", validConfig),
		write(t, dir, "vehicles.yaml", validVehicles))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HA.URL != "http://env-ha:8123" || cfg.HA.Token != "env-token" {
		t.Errorf("ha not overridden: %+v", cfg.HA)
	}
	if cfg.Influx.URL != "http://env-influx:8086" || cfg.Influx.Version != 1 {
		t.Errorf("influx not overridden: %+v", cfg.Influx)
	}
}

func TestEnvSatisfiesRequiredFields(t *testing.T) {
	t.Setenv("ODO_HA_URL", "http://env-ha:8123")
	t.Setenv("ODO_HA_TOKEN", "env-token")
	t.Setenv("ODO_INFLUX_TOKEN", "env-influx-token")
	dir := t.TempDir()
	// File omits everything the env vars supply.
	cfgOnly := "influx:\n  url: http://influx:8086\n"
	_, _, err := loadPair(t,
		write(t, dir, "config.yaml", cfgOnly),
		write(t, dir, "vehicles.yaml", validVehicles))
	if err != nil {
		t.Fatalf("env should satisfy required fields: %v", err)
	}
}

func TestEmptyEnvDoesNotOverride(t *testing.T) {
	t.Setenv("ODO_HA_URL", "")
	dir := t.TempDir()
	cfg, _, err := loadPair(t,
		write(t, dir, "config.yaml", validConfig),
		write(t, dir, "vehicles.yaml", validVehicles))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HA.URL != "http://homeassistant.local:8123" {
		t.Errorf("empty env overrode the file: %q", cfg.HA.URL)
	}
}

func TestLoadDefaultPaths(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.yaml", validConfig)
	write(t, dir, "vehicles.yaml", validVehicles)
	t.Chdir(dir)
	cfg, vs, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HA.URL == "" || len(vs) != 1 {
		t.Errorf("Load() did not read ./config.yaml and ./vehicles.yaml")
	}
}

func TestLoadPathEnvVars(t *testing.T) {
	dir := t.TempDir()
	cfgPath := write(t, dir, "my-config.yaml", validConfig)
	vehPath := write(t, dir, "my-vehicles.yaml", validVehicles)
	t.Setenv("ODO_CONFIG_PATH", cfgPath)
	t.Setenv("ODO_VEHICLES_PATH", vehPath)
	if _, _, err := Load(); err != nil {
		t.Fatal(err)
	}
}

func TestMissingFiles(t *testing.T) {
	dir := t.TempDir()
	veh := write(t, dir, "vehicles.yaml", validVehicles)
	_, _, err := loadPair(t, filepath.Join(dir, "nope.yaml"), veh)
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "config.yaml.example") {
		t.Errorf("missing config error = %v", err)
	}
	cfg := write(t, dir, "config.yaml", validConfig)
	_, _, err = loadPair(t, cfg, filepath.Join(dir, "nope.yaml"))
	if err == nil || !strings.Contains(err.Error(), "vehicles.yaml.example") {
		t.Errorf("missing vehicles error = %v", err)
	}
}

func TestValidateRequired(t *testing.T) {
	tests := []struct {
		name, yaml, want string
	}{
		{"no ha url", "ha:\n  token: t\ninflux:\n  url: u\n  token: t\n", "ha.url"},
		{"no ha token", "ha:\n  url: u\ninflux:\n  url: u\n  token: t\n", "ha.token"},
		{"no influx url", "ha:\n  url: u\n  token: t\ninflux:\n  token: t\n", "influx.url"},
		{"v2 no token", "ha:\n  url: u\n  token: t\ninflux:\n  url: u\n  version: 2\n", "influx.token"},
		{"bad version", "ha:\n  url: u\n  token: t\ninflux:\n  url: u\n  version: 3\n  token: t\n", "influx.version"},
	}
	dir := t.TempDir()
	veh := write(t, dir, "vehicles.yaml", validVehicles)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := loadPair(t, write(t, dir, "config.yaml", tt.yaml), veh)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestBadVersionEnv(t *testing.T) {
	t.Setenv("ODO_INFLUX_VERSION", "seven")
	dir := t.TempDir()
	_, _, err := loadPair(t,
		write(t, dir, "config.yaml", validConfig),
		write(t, dir, "vehicles.yaml", validVehicles))
	if err == nil || !strings.Contains(err.Error(), "ODO_INFLUX_VERSION") {
		t.Errorf("error = %v", err)
	}
}

func TestVehicleValidation(t *testing.T) {
	dir := t.TempDir()
	cfg := write(t, dir, "config.yaml", validConfig)
	tests := []struct{ name, yaml, want string }{
		{"empty id", "vehicles:\n  - name: x\n", "id is required"},
		{"duplicate id", "vehicles:\n  - id: a\n  - id: a\n", "duplicate id"},
		{"bad accent", "vehicles:\n  - id: a\n    accent: blue\n", "accent"},
		{"no vehicles", "vehicles: []\n", "no vehicles"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := loadPair(t, cfg, write(t, dir, "vehicles.yaml", tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestKWhPlaceholder(t *testing.T) {
	dir := t.TempDir()
	cfg := write(t, dir, "config.yaml", validConfig)
	_, vs, err := loadPair(t, cfg, write(t, dir, "vehicles.yaml",
		"vehicles:\n  - id: rivian\n    usable_kwh: TODO(nathan)\n"))
	if err != nil {
		t.Fatalf("TODO(nathan) placeholder should load: %v", err)
	}
	if vs[0].UsableKWh != 0 {
		t.Errorf("placeholder should load as 0, got %v", vs[0].UsableKWh)
	}
}

func TestBadYAML(t *testing.T) {
	dir := t.TempDir()
	veh := write(t, dir, "vehicles.yaml", validVehicles)
	_, _, err := loadPair(t, write(t, dir, "config.yaml", "ha: [unclosed\n  - x"), veh)
	if err == nil || !strings.Contains(err.Error(), "parse") {
		t.Errorf("error = %v, want a parse error", err)
	}
	// Strict parsing: an unknown key is an error, not silence.
	_, _, err = loadPair(t, write(t, dir, "config.yaml", validConfig+"\nha2:\n  url: x\n"), veh)
	if err == nil || !strings.Contains(err.Error(), "ha2") {
		t.Errorf("unknown key should fail: %v", err)
	}
}

// TestExamplesParse guards the repo-root templates: copying them and
// filling in the marked values must load.
func TestExamplesParse(t *testing.T) {
	root := "../.."
	cfgData, err := os.ReadFile(filepath.Join(root, "config.yaml.example"))
	if err != nil {
		t.Skipf("examples not present: %v", err)
	}
	vehData, err := os.ReadFile(filepath.Join(root, "vehicles.yaml.example"))
	if err != nil {
		t.Skipf("examples not present: %v", err)
	}
	dir := t.TempDir()
	cfg, vs, err := loadPair(t, write(t, dir, "config.yaml", string(cfgData)), write(t, dir, "vehicles.yaml", string(vehData)))
	if err != nil {
		t.Fatalf("examples must load as-is: %v", err)
	}
	if len(vs) == 0 {
		t.Error("example vehicles.yaml defines no vehicles")
	}
	_ = cfg
}
