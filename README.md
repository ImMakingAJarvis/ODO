# ODO — Vehicle Logbook for Rivian + Tesla

A self-hosted replacement for TeslaFi / ElectraFi. ODO reads vehicle
telemetry that Home Assistant already writes to InfluxDB and works out
drives, charging sessions, idle drain, sleep, software updates and
battery health, then shows them in a web UI.

**Owner:** Nathan · **Builder:** homeAI · **Plan:** the ODO epic in the
Plane `jarvis` workspace (`http://111.1.2.222:8088`, project ODO).

## Status

Scaffold only — `go.mod` with the InfluxDB client
(`influxdb-client-go/v2`). The internal packages (`config`, `store`,
`influx`, `geo`, `proc`, …) and the web UI land via the epic's task
chain, one Plane item per round.

## Storage (owner decision, 2026-12-10)

**"Everything should be in an actual database."** SQLite is out for ODO.

- **Raw telemetry** stays where it is: the InfluxDB database Home
  Assistant already writes to.
- **Processed events** (drives, charges, idles, spans, …) are written
  back to the same server in a dedicated database/bucket `odo`
  (infinite retention), one measurement per event kind — spec v1.1
  §5.7 (Plane: ODO epic). There is no local database file.
- **Rebuild**: `odo rebuild` regenerates the `odo` measurements from
  the raw ones by delete-by-predicate + rewrite. User edits and places
  live in their own measurements (`odo_user_edits`, `odo_places`,
  `odo_checkpoints`, `odo_geocode_cache`) and survive rebuilds.
- **Measurements** (tags → time; key fields):

        odo_drives / odo_charges / odo_idles   vehicle, kind → start_ts; end_ts, soc, energy/cost, place, …
        odo_charge_curve                       vehicle, charge_start → sample ts; power_kw, soc
        odo_spans                              vehicle, state → start_ts; end_ts
        odo_sw_updates, odo_health            vehicle → ts / day; versions, odometer, capacity
        odo_places, odo_geocode_cache, odo_checkpoints   never deleted by rebuild
        odo_user_edits                        vehicle, kind, target, field → edited_ts; value

  Polylines are not stored — they are re-read from the raw series at
  request time. The processor is the only writer; point identity
  (measurement, tags, time) makes upserts structural.

## Layout (planned)

    internal/config    configuration loading (config.yaml, vehicles.yaml)
    internal/store     InfluxDB processed store: odo_* measurements, upserts (drives, charges, idles, …)
    internal/influx    InfluxDB source interface (v1 HTTP + v2 client)
    internal/geo       haversine, polyline, geofence, geocoding
    internal/proc      drive/charge/idle/sleep state machines
    cmd/odo            CLI (process, rebuild, check, serve, …)
    web/               web UI (PWA)

## Build

    go build ./...
    go test ./...
