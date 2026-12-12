# ODO Gate 0 — logging health check (ODO-6)

Run 2026-12-12 ~01:46 PST by `odo check` (job `plane-run_task-1b77d707`,
Plane ODO-6). Gate 0 is the spec §3 signal-presence / retention / cadence
audit that decides which Phase-1 (§4) logging fixes are actually needed.

## Environment (read-only probes)

| Piece | Value |
|---|---|
| Home Assistant | `http://111.1.2.200` (user `homeai`) |
| InfluxDB | 2.9.1 at `http://111.1.2.222:8086` (Synology) |
| Org / bucket | `homeassistant` / `homeassistant` (bucket id `da9ff399ff5fff4e`) |
| Cars | **SolCamper** = Rivian (Rivian Unofficial), **Silver Monkey** = Tesla (tesla_custom) |

Tokens came from env (`ODO_HA_TOKEN`, `ODO_INFLUX_TOKEN` = dashboard secret
`odo-influx-token`); none are stored in this repo.

## Result summary

`odo check` exit 0. Required signals = soc, range, odometer, location, gear,
charging_state. Full per-signal table in [`check-report.json`](check-report.json).

### One Phase-1 fix is actually missing

**Retention on the `homeassistant` bucket is 365 days, not infinite.**

- Live `retentionRules`: `[{type: expire, everySeconds: 31536000}]` (= 8760h).
- `check-report.json` → `retention: {infinite: false, retention_seconds: 31536000, red_flag: true}`.
- Spec §3.3.4 / §4 want retention infinite so the logbook never loses history.
- **Fix:** set that bucket's retention to infinite (`everySeconds: 0`). It deletes
  nothing and shrinks nothing — it only stops future expiry. This changes InfluxDB
  retention, so per spec §0 rule 3 it needs Nathan's "go" on Discord before landing.
- Status: **Nathan approved "yes, infinite" on Discord 2026-12-12.** Apply is
  **BLOCKED on infra access**: the only Influx credential (`odo-influx-token`) is
  read-only — `PATCH /api/v2/buckets/da9ff399ff5fff4e` returns
  `401 write:orgs/.../buckets/... is unauthorized`, and no write-capable Influx
  token exists in the secret store (`jarvis-secrets list`). Nathan needs to apply
  the retention change on the Synology (InfluxDB UI/API) or provide a write token;
  re-run `odo check` afterwards to confirm `infinite: true`.

### Everything else Gate 0 checked is already correct — no fix needed

| §4 Phase-1 item | Verdict | Evidence |
|---|---|---|
| Merge `include.entity_globs` (*tesla*, *rivian*) | **not needed** | Both cars' entities are already written to Influx (e.g. `solcamper_odometer` has 2627 pts since 2026-11-01; Tesla soc/range/odometer/location all present). No include filtering is dropping them. |
| Remove latitude/longitude from `ignore_attributes` | **not needed** | `latitude`/`longitude` fields are present on `solcamper_location` and `silver_monkey_location_tracker`. `ignore_attributes` is not stripping them. |
| Retention → infinite | **NEEDED** (above) | 365d now. |
| Enable disabled entities | **report-only** | See "gen2 hardware" below. |
| Stand up InfluxDB 2.7 | **skip** | InfluxDB 2.9.1 already running on the Synology. |
| Slow polling | **report-only** | Cadence p50/p90 recorded in the report; no config change. |

### Why some required signals read ❌ / ⚠️ (not a logging defect)

- **Rivian drive-state signals stale, not missing.** `sensor.solcamper_odometer`
  (7007.2 mi), `gear_selector` (park), `speed`, `locked_state` are **available in HA
  with real values** and **are in Influx** — but their last value is **2026-11-30**,
  outside the 7-day presence window, because **the car has been parked/asleep since
  then**. `soc`/`range`/`location` are fresh (HA polls them). This is the spec's
  "car asleep — re-check after next drive" case, not a config gap. Gate 1 freshness
  needs a re-check after the next drive.
- **Rivian charging / TPMS / charge-limit entities are `unavailable` in HA**
  (`solcamper_solcamper_charger_state`, `charger_connection`,
  `battery_state_of_charge_limit`, tire pressures, etc.). Nathan confirmed these are
  a **gen2 hardware limitation**, not a disableable setting — report-only, cannot be
  enabled.
- **Tesla required signals are present but ⚠️ (stale).** All Tesla signals have data;
  last seen ~2026-12-11 22:18 — the car was parked/asleep at check time. Same
  "re-check after next drive" case.

## Verdict

Gate 0 found **exactly one actionable Phase-1 logging fix**: set the `homeassistant`
bucket retention from 365d to infinite. Nathan approved it ("yes, infinite",
2026-12-12), but the apply is **blocked on infra access** — the `odo-influx-token`
is read-only and no write-capable Influx token is available (see above). Every other
Phase-1 item is already satisfied or a physical/hardware fact (report-only). Per the
ODO-6 conditional, retention is the only fix in scope; it is approved and ready to
land the moment a write credential exists. Gate-1 signal freshness still needs a
re-check after the next drive (both cars asleep at check time).

## Artifacts & re-run

- [`check-report.json`](check-report.json) — raw `odo check` output (no secrets).
- [`vehicles.yaml`](vehicles.yaml) — hand-written vehicle map for both cars
  (`odo discover`'s car regex does not match the "SolCamper"/"Silver Monkey" names,
  so this was mapped from the live HA `/api/states` dump). Pack sizes are
  `TODO(nathan)`.
- [`config.yaml.example`](config.yaml.example) — run config with env-based tokens.

```sh
export ODO_HA_TOKEN=… ODO_INFLUX_TOKEN=…
odo check -config config.yaml -vehicles vehicles.yaml -out check-report.json
```