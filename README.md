# ODO — Vehicle Logbook for Rivian + Tesla

A self-hosted replacement for TeslaFi / ElectraFi. ODO reads vehicle
telemetry that Home Assistant already writes to InfluxDB and works out
drives, charging sessions, idle drain, sleep, software updates and
battery health, then shows them in a web UI.

**Owner:** Nathan · **Builder:** homeAI · **Plan:** the ODO epic in the
Plane `jarvis` workspace (`http://111.1.2.222:8088`, project ODO).

## Status

Scaffold only — `go.mod` with the two required dependencies
(`modernc.org/sqlite`, `influxdb-client-go/v2`). The internal packages
(`config`, `store`, `influx`, `geo`, `proc`, …) and the web UI land via
the epic's task chain, one Plane item per round.

## Layout (planned)

    internal/config    configuration loading (config.yaml, vehicles.yaml)
    internal/store     SQLite schema + upserts (drives, charges, idles, …)
    internal/influx    InfluxDB source interface (v1 HTTP + v2 client)
    internal/geo       haversine, polyline, geofence, geocoding
    internal/proc      drive/charge/idle/sleep state machines
    cmd/odo            CLI (process, rebuild, check, serve, …)
    web/               web UI (PWA)

## Build

    go build ./...
    go test ./...
