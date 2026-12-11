# ODO — Vehicle Logbook for Rivian + Tesla

A self-hosted replacement for TeslaFi / ElectraFi. ODO reads vehicle
telemetry that Home Assistant already writes to InfluxDB and works out
drives, charging sessions, idle drain, sleep, software updates and
battery health, then shows them in a web UI.

**Owner:** Nathan · **Builder:** homeAI · **Plan:** the ODO epic in the
Plane `jarvis` workspace (`http://111.1.2.222:8088`, project ODO) ·
**Spec:** the ODO-1 epic description, version 1.1 (storage re-plan
2026-12-10: everything lives in InfluxDB, no SQLite).

## Overview

ODO answers, at a glance: *Where are the cars, how charged, what are
they doing? What did I drive this week, what did charging cost, is my
battery healthy?* It keeps every piece of vehicle telemetry HA can see,
detects drives and charges as events, and gives each drive its own page
with a speed-coloured route and each charge a curve (kW against SOC),
a cost, and a battery-health trend over time.

**Non-goals (v1):** controlling the cars (HA already does that), talking
to the Tesla or Rivian clouds directly (HA is the only source), and
multi-user accounts (LAN only, single user).

**Why a separate app and not an HA dashboard (decided, don't revisit):**
HA dashboards show entity states and history. They can't detect drives
and charges and store them as events, give each drive its own page, plot
a charge curve, let you edit a charge's cost, or rebuild history. ODO
runs on its own and shows up *inside* HA as a sidebar page
([HA Integration](#ha-integration)), so it still feels like part of HA.

**Honest limit:** ODO can only be as detailed as HA's polling. If an
integration updates every 10 minutes while driving, routes will be
coarse. `odo check` measures and reports this.

## Status

Under construction via the ODO epic's task chain, one Plane item per
round. Landed so far: the Go module, configuration loading
(`internal/config`, `config.yaml.example`, `vehicles.yaml.example`),
the embedded web UI shell (`internal/web` + `internal/api`, served by
`odo serve`), the CLI (`cmd/odo`: `serve` runs for real; `check`
(`internal/check`, ODO-31) and `discover` (`internal/discover`,
ODO-30) run for real; `rebuild` stays wired-but-stubbed until
ODO-28/33), and the spec (epic description, v1.1). The processor,
JSON API and Dockerfile/CI land in later tasks.

## Architecture

```
 Tesla integration ─┐
                    ├─► Home Assistant ──(InfluxDB integration, on every state change)──► InfluxDB  (raw telemetry, source of truth)
 Rivian (HACS) ─────┘         │                                                             │
                              │ REST /api/states (discovery only)                           │ read-only queries
                              ▼                                                             ▼
                        ┌──────────────────────────── odo (one Go binary, Docker) ────────────────────────────┐
                        │  discover  → vehicles.yaml (signal → entity_id map)                                   │
                        │  processor → every 60 s: read new points, run state machines, upsert events           │
                        │  store     → InfluxDB db "odo" (derived events; rebuildable from raw telemetry)        │
                        │  api       → JSON over HTTP                                                           │
                        │  web       → static UI embedded with go:embed (vanilla JS, no build step)             │
                        └───────────────────────────────────────────────────────────────────────────────────────┘
```

Key decisions (spec §2 — do not change without asking the owner):

- **Raw data stays in HA's InfluxDB.** ODO never writes raw telemetry
  anywhere else, and never talks to the car clouds.
- **Processed events go to InfluxDB too** (owner decision 2026-12-10:
  "Everything should be in an actual database" — SQLite is out). The
  processor writes drives, charges, idles, spans and the rest into a
  dedicated database/bucket named `odo` (infinite retention), one
  measurement per event kind. The processed store is a **cache**:
  `odo rebuild` regenerates it entirely from the raw measurements.
  User edits and places live in their own measurements and survive
  rebuilds. Grafana reads `odo` directly.
- **Language:** Go (version pinned in `go.mod`). InfluxDB access via
  `influxdata/influxdb-client-go/v2` (2.x) with a v1 HTTP fallback,
  chosen at runtime from config. Standard `net/http` for the API.
- **Frontend:** plain HTML + ES modules, no bundler, embedded into the
  binary with `go:embed` (`internal/web`). Vendored libs in
  `internal/web/static/vendor/`: uPlot (charts), Leaflet (maps), Geist
  fonts. The planned top-level `web/` directory became
  `internal/web/static/` because `go:embed` cannot reach files outside
  its own package directory. Map tiles: CARTO `dark_all`/`light_all`
  with attribution.
- **Deploy:** Docker container on the Synology (always on), port
  `8787`, volume `/data`, restart policy `unless-stopped`.

**Measurements in the `odo` bucket** (tags → time; the processor is the
only writer, so point identity makes upserts structural):

| measurement | tags → time | key fields |
|---|---|---|
| `odo_drives` / `odo_charges` / `odo_idles` | vehicle, kind → start_ts | end_ts, soc, energy/cost, place, curve stats |
| `odo_charge_curve` | vehicle, charge_start → sample ts | power_kw, soc |
| `odo_spans` | vehicle, state → start_ts | end_ts |
| `odo_sw_updates`, `odo_health` | vehicle → ts / day | versions, odometer, est capacity |
| `odo_places`, `odo_geocode_cache`, `odo_checkpoints` | — | **never deleted by rebuild** |
| `odo_user_edits` | vehicle, kind, target, field → edited_ts | value (survives rebuild, re-applied) |

Polylines are not stored — the detail view re-reads the route from the
raw series at request time, and `rebuild` re-derives it.

**Repo layout** (planned):

```
odo/
  cmd/odo/main.go              # subcommands: serve, discover, check, rebuild
  internal/config/             # load config.yaml + vehicles.yaml + env   [landed]
  internal/influx/             # Source interface; v1 + v2 implementations
  internal/discover/           # HA REST discovery → vehicles.yaml draft
  internal/check/              # Phase 0 health report
  internal/proc/               # state machines: drive, charge, idle, sleep, sw
  internal/store/              # InfluxDB processed store: odo_* measurements
  internal/api/                # HTTP handlers
  internal/geo/                # haversine, polyline encode, geofence match, simplify
  internal/web/                # embedded web UI: embed.go (FS) + static/ (site root)
  internal/web/static/         # index.html, css/, js/*.js, vendor/ — served at "/"
  testdata/                    # recorded Influx exports for tests
  Dockerfile  docker-compose.yml  README.md
```

## Setup

### From Go (development)

Requirements: a Go toolchain matching `go.mod` (1.26 at the time of
writing), and a `config.yaml` + `vehicles.yaml` (see
[Configuration](#configuration)).

```sh
git clone https://github.com/ImMakingAJarvis/ODO.git
cd ODO
cp config.yaml.example config.yaml    # fill in; see Configuration
cp vehicles.yaml.example vehicles.yaml
go build ./...
go test ./...
```

Run the CLI from the repo root, or point `ODO_CONFIG_PATH` /
`ODO_VEHICLES_PATH` at your files:

```sh
go run ./cmd/odo check
```

### With Docker (deployment)

The planned image is a multi-stage build (`golang` build →
`gcr.io/distroless/static` run), `EXPOSE 8787`, volume `/data` holding
`config.yaml` and `vehicles.yaml` — there is **no local database file**;
raw and processed data both live in InfluxDB. `docker-compose.yml` runs
it on the Synology with the environment from the NAS secrets file and
`restart: unless-stopped`:

```sh
docker compose up -d          # on the Synology, from the checkout
```

The Dockerfile and compose file land with the deploy task in the epic's
chain; until then, build and run from Go as above.

Health and metrics (planned, spec §10): `GET /healthz` returns 200 only
if InfluxDB is reachable and the processor ran in the last 3 minutes;
`GET /metrics` exposes Prometheus metrics (points read, events written,
processor lag seconds) for the existing Grafana.

## Configuration

Two YAML files plus an environment overlay. Copy the examples and fill
in; secrets go in environment variables (or the NAS secrets file),
**never in the repo**.

### `config.yaml`

```yaml
ha:
  url: http://111.1.2.200        # Home Assistant base URL, no trailing slash
  token: CHANGE_ME               # long-lived access token; prefer ODO_HA_TOKEN

influx:
  version: 2                     # 2 (Org + Bucket) or 1 (database); default 2
  url: http://111.1.2.222:8086   # your InfluxDB host
  token: CHANGE_ME               # prefer ODO_INFLUX_TOKEN
  org: home                      # InfluxDB 2.x org (raw telemetry)
  bucket: home_assistant         # InfluxDB 2.x bucket (raw telemetry)
  processed_bucket: odo          # derived events; default: odo

server:
  listen: ":8787"                # default

processor:
  poll_interval_sec: 60          # default; spec §2
  merge_gap_min: 3               # two drives < this apart merge; spec §5.2
```

### `vehicles.yaml`

One entry per car. Required signals: `soc`, `range`, `odometer`,
`location`, `gear`, `charging_state`; optional ones (`plugged_in`,
`charger_power`, `charge_limit`, `speed`, …) degrade gracefully when
missing. `gear_map`/`charging_map` translate the raw state strings your
integration emits into canonical states. `accent` is `amber` or `coral`
(the UI car colours). `usable_kwh` is the pack's usable capacity, used
for energy estimates. `odo discover` drafts this file from your HA
instance; see the example file for the full shape.

### Environment variables

A non-empty variable wins over the file value; unset/empty leaves the
file alone.

| variable | meaning |
|---|---|
| `ODO_HA_URL` | Home Assistant base URL |
| `ODO_HA_TOKEN` | HA long-lived access token (secret) |
| `ODO_INFLUX_URL` | InfluxDB base URL |
| `ODO_INFLUX_TOKEN` | InfluxDB token (secret) |
| `ODO_INFLUX_VERSION` | `1` or `2` |
| `ODO_CONFIG_PATH` | path to `config.yaml` (default `./config.yaml`) |
| `ODO_VEHICLES_PATH` | path to `vehicles.yaml` (default `./vehicles.yaml`) |

On the NAS these live in the agent env file referenced by
`docker-compose.yml` — not in the repo, not in `config.yaml`.

## Usage (CLI commands)

The binary is `odo` (`cmd/odo`; spec §2). All four subcommands exist;
`serve`, `check` and `discover` run today, and `rebuild` exits with a
note naming the task whose engine fills it until it lands:

| command | what it does |
|---|---|
| `odo check` | Phase 0 health report: required signals per vehicle, data freshness, polling rate; prints a table and writes `check-report.json`. Also served live at `GET /api/health` (Settings → Data in the UI). |
| `odo discover` | Reads HA `/api/states` and drafts `vehicles.yaml` (signal → entity_id map) for your cars. |
| `odo serve` | Runs the API + web UI on `:8787` and the processor loop (every 60 s: read new raw points, run state machines, upsert events, advance checkpoint). |
| `odo rebuild [--vehicle id] [--since date]` | Wipes and regenerates derived events from the raw telemetry. See [below](#rebuild-and-data-consistency). |

Typical flow after install: `odo discover` → review `vehicles.yaml` →
`odo check` (fix what it flags, re-run until ✅) → `odo serve`.

## Rebuild and data consistency

**`odo rebuild` is the guarantee that the processed store is a cache,
not a source of truth.** Raw telemetry in HA's InfluxDB is the only
source of truth; everything in the `odo` bucket is derived from it and
can be regenerated at any time:

- `odo rebuild` deletes points by predicate (measurement + optional
  `--vehicle` + optional `--since` window) and regenerates events by
  running the same state machines over the raw series as the live loop.
  It must give results identical to the live loop — this is tested.
- **User data survives:** `odo_places`, `odo_user_edits`,
  `odo_checkpoints` and `odo_geocode_cache` are never deleted. Tags,
  notes and manual charge costs are stored as points in
  `odo_user_edits` and re-applied onto the fresh events after
  regeneration, so an edit never silently disappears.
- **When to rebuild:** after fixing HA logging (missing signals,
  exclusions, a restart), after changing detection settings
  (`merge_gap_min`, gear/charging maps), or whenever events look wrong
  (a drive split in two, a missing charge). Rebuild is idempotent.
- **Why it matters:** because the store is rebuildable, a corrupted or
  wrongly-derived `odo` bucket is never fatal — you lose nothing but
  compute time — and backups of derived data can be treated as
  optional (see [Backup](#backup)).

## HA Integration

ODO is read-only with respect to Home Assistant: it uses HA's REST API
for discovery only and reads telemetry from HA's InfluxDB. It never
changes HA config and never restarts HA (spec §0: anything that touches
HA needs the owner's go-ahead first).

**Sidebar setup** — add ODO to the HA sidebar as an iframe panel. In
`configuration.yaml`:

```yaml
panel_iframe:
  odo:
    title: ODO
    icon: mdi:car-clock
    url: http://111.1.2.222:8787   # the host ODO runs on (Synology)
```

Restart HA, then the **ODO** entry appears in the sidebar (on mobile:
the sidebar menu). The UI is also reachable directly at
`http://111.1.2.222:8787` from the LAN — ODO is LAN-only by design and
has no auth of its own; do not expose it to the internet.

The web UI is a PWA (manifest lands with the web tasks) and works on
the iPhone and on desktop.

## Backup

There is **no local database file** to copy — everything lives in
InfluxDB:

- **Raw telemetry** (HA's database/bucket): already covered by the NAS
  backup policy for InfluxDB. This is the source of truth; keep it.
- **Derived events** (the `odo` bucket): small, and losing it costs one
  `odo rebuild`. Include it in the InfluxDB snapshot/replication if
  convenient, but it is rebuildable.
- **User data** (`odo_user_edits`, `odo_places`, `odo_geocode_cache`,
  `odo_checkpoints` — measurements inside the `odo` bucket): **must be
  included** in whatever backs up the `odo` bucket. These are things
  Nathan typed in; they cannot be regenerated. (A full `odo` bucket
  snapshot covers them.)
- **Config** (`config.yaml`, `vehicles.yaml` in `/data`): small text
  files; back them up with the compose stack. Secrets stay in the NAS
  secrets file — back that up too, and never commit it.

## Troubleshooting

### InfluxDB connection failures

The most common failure. Checklist, in order:

1. **Reachability:** `curl -s <ODO_INFLUX_URL>/healthz` (2.x) or
   `/ping` (1.x) from the ODO host/container. Wrong host, firewall, or
   InfluxDB down. `odo check` reports reachability first.
2. **Version mismatch:** `ODO_INFLUX_VERSION` / `influx.version` must
   match the server — `2` means Org + Bucket, `1` means database. A 2.x
   server queried with 1.x semantics (or vice versa) fails auth or
   returns nothing.
3. **Token:** expired or wrong-scope token → 401. For 2.x the token
   needs **read** on the raw bucket and **read/write** on the `odo`
   bucket (the processor writes derived events).
4. **Org/bucket names:** typos in `org`, `bucket`, or
   `processed_bucket` read as "no data" rather than an error — verify
   with `odo check` and in the InfluxDB UI.
5. **Container networking:** in Docker, `localhost` inside the container
   is not the NAS. Use the NAS LAN address (or the compose network name)
   in `ODO_INFLUX_URL`.

### HA returns 401 / discovery finds nothing

`ODO_HA_TOKEN` must be a **long-lived access token** (HA profile →
Security), not a short-lived session token. Check `ha.url` has no
trailing slash.

### A signal is missing or stale (`odo check` flags it)

- Entity excluded from HA's InfluxDB integration: add the globs to the
  `include:` block of the `influxdb:` config in `configuration.yaml`
  (spec §4) — needs an HA restart and the owner's go-ahead.
- Location attributes missing: `latitude`/`longitude` must not be in
  `ignore_attributes`.
- Retention too short: never shrink or delete existing data; propose
  infinite retention to the owner.
- Car asleep: fine — check again after the next drive.

### Events look wrong (split drives, missing charges)

First re-run `odo check` (stale or missing signals are the usual cause).
If the raw data is fine, adjust the detection settings
(`merge_gap_min`, `gear_map`/`charging_map`) and run `odo rebuild` —
user edits and places survive it.

### Routes are coarse

ODO is only as detailed as HA's polling rate (see Overview). `odo
check` reports the polling interval; switching integrations is the
owner's call, not ODO's.

### Processor lag / stuck

`GET /healthz` is 200 only if InfluxDB is reachable and the processor
ran in the last 3 minutes; `GET /metrics` shows processor lag seconds.
The planned Discord alert fires when lag exceeds 15 min or a required
signal has no data for over 24 h while the car isn't asleep.

## Build

```sh
go build ./...
go test ./...
```

## License

MIT — see [LICENSE](LICENSE).