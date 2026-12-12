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
- Status: **Nathan approved "yes, infinite" on Discord 2026-12-12, and the fix
  LANDED 2026-12-12T10:47:24Z.** The earlier apply attempt was blocked because
  `odo-influx-token` is read-only (`401 write:orgs/.../buckets/... is
  unauthorized`); Nathan then added a write-capable secret `influx-rw` (confirmed
  on Discord: "is the rw key"). Applied with
  `PATCH /api/v2/buckets/da9ff399ff5fff4e` body `{"retentionRules":[{"everySeconds":0}]}`
  — retention only stops future expiry, nothing deleted or shrunk.
- Verified two ways (10:47Z): independent `GET /buckets/da9ff399ff5fff4e` with the
  read-only token returns `everySeconds: 0` (infinite), and `odo check` re-run
  reports `Retention (homeassistant): infinite ✅` with
  `check-report.json → retention.infinite: true`.

### Everything else Gate 0 checked is already correct — no fix needed

| §4 Phase-1 item | Verdict | Evidence |
|---|---|---|
| Merge `include.entity_globs` (*tesla*, *rivian*) | **not needed** | Both cars' entities are already written to Influx (e.g. `solcamper_odometer` has 2627 pts since 2026-11-01; Tesla soc/range/odometer/location all present). No include filtering is dropping them. |
| Remove latitude/longitude from `ignore_attributes` | **not needed** | `latitude`/`longitude` fields are present on `solcamper_location` and `silver_monkey_location_tracker`. `ignore_attributes` is not stripping them. |
| Retention → infinite | **was NEEDED — APPLIED 2026-12-12** (above) | `everySeconds: 0` verified by API read + `odo check` ✅. |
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
2026-12-12) and supplied a write credential (`influx-rw` secret); **the fix landed
2026-12-12T10:47:24Z and is verified** (`odo check` → `Retention (homeassistant):
infinite ✅`, [`check-report-postfix.json`](check-report-postfix.json)). Every other
Phase-1 item is already satisfied or a physical/hardware fact (report-only), so no
other HA/Influx change was made — the acceptance rule "no change without a recorded
Discord go" holds with exactly one recorded go and exactly one landed change.

## Gate 1 status

- **Retention:** ✅ infinite (applied + verified; post-fix report attached).
- **Signal freshness:** deferred — both cars were asleep at check time (Rivian
  drive-state stale since 2026-11-30, Tesla last point 2026-12-11 ~22:18 local).
  This is the acceptance criterion's "car asleep — re-check after the next drive"
  case: re-run `odo check` after the next drive and confirm the required signals
  show ✅ with points newer than 30 min.

## Artifacts & re-run

- [`check-report.json`](check-report.json) — raw `odo check` output, Gate 0 (no secrets).
- [`check-report-postfix.json`](check-report-postfix.json) — `odo check` re-run after
  the retention fix landed (2026-12-12T10:47Z): `retention.infinite: true`.
- [`vehicles.yaml`](vehicles.yaml) — hand-written vehicle map for both cars
  (`odo discover`'s car regex does not match the "SolCamper"/"Silver Monkey" names,
  so this was mapped from the live HA `/api/states` dump). Pack sizes are
  `TODO(nathan)`.
- [`config.yaml.example`](config.yaml.example) — run config with env-based tokens.

```sh
export ODO_HA_TOKEN=… ODO_INFLUX_TOKEN=…
odo check -config config.yaml -vehicles vehicles.yaml -out check-report.json
```