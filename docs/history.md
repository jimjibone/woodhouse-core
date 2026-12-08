# History

woodhouse-core records the history of device attribute values, events and
actions, and serves it to the webui (and any other user client) for charts and
logs. Everything lives in one embedded SQLite database; there is no external
time series service to run.

Code: `cmd/woodhouse-core/history`. API: `api/proto/v2/clients/history_service.proto`.
Webui: `webui/src/lib/history` and `webui/src/lib/components/wh/history`.

## Overview

```
bridges --StatusStream--> DeviceManager --device updates--> Recorder --batches--> Store (history.sqlite)
users / clients / groups --SendAction--> DeviceManager --action requests/responses--> Recorder
webui --HistoryService (gRPC-web)--> Service --> Store (+ ZoneManager for zone selectors)
```

- The **Recorder** subscribes to the device manager's update and action queues
  (unbounded, so a slow disk never blocks the core), works out what changed and
  writes it in batches.
- The **Store** owns the SQLite file: schema, writes, rollups, retention and
  reads.
- The **Service** implements `HistoryService` for user tokens (admin and user
  roles).

The recorder lives inside core, rather than being a client on the device
stream, because only core knows who sent an action.

## What is recorded

### Attributes

Each attribute is a **series**, identified by
`(device_id, endpoint_id, service_id, attribute_id)`, with its service type,
kind and unit captured when it is first seen.

How an attribute is recorded is its **history kind**, set per attribute in
`api/schema/services.yaml` with the `history:` key, or defaulted from its type:

| Kind | Meaning | Default for |
|---|---|---|
| `sample` | Numeric samples, aggregated as time-weighted mean, min, max, last | int, float, duration |
| `counter` | A monotonic total, aggregated as the increase (a drop is a reset) | none, set explicitly |
| `state` | Discrete values stored as transitions, drawn as bands | bool, enum, text |
| `none` | Not recorded | color, time, image, list, struct |

Notable schema overrides: `online.last_seen`, `update.progress`,
`update.remaining`, `media_playback.elapsed` and `.duration`,
`button.last_event` and `.last_duration` (the events cover these),
`sharing.code` and `.qr` and `info.web_url` are `none`;
`power_meter.energy` is a `counter`. Attributes of the open `generic` service,
or any attribute the schema does not describe, take the default for their type.

Value encoding: durations are stored as seconds (unit `seconds`); state values
are text (`"true"`/`"false"` for bools, the option for enums, decimal for an int
recorded as a state), at most 512 bytes.

Images are never stored. Old camera images are a job for the NVR (e.g. Frigate),
looked up by the time of a camera `detection` event.

To change what is recorded, edit the `history:` key in `services.yaml`, run
`task build-api` and rebuild core. The schema tests reject a kind that does not
fit the attribute's type.

### Events

Every event a bridge sends (button presses, rotary turns, motion `detected`,
camera `detection`, pairing results, ...) is stored with its fields. Events
replayed from the device manager's buffer are skipped, as they were recorded
when they first arrived.

### Actions

Every action request (attribute write or command) is stored with its params and
its origin, then updated with its final status (COMPLETE, TIMEOUT, ERROR, ...)
when that arrives. The origin is `user:<username>`, `client:<client id>`
(reactors) or `group:<group id>` (a group forwarding to its members), with the
user's, client's or group's display name at the time.

- An action refused before it is sent (an unknown attribute or command,
  invalid values, a read-only attribute) is stored with the error its sender
  got (`ERR_INVALID`, `ERR_READONLY`).
- Core ends every action its bridge does not finish, and that final status is
  stored and sent to the sender like any other: `TIMEOUT` when the bridge
  gives no status within 5 seconds, or no final status within 10 minutes of
  its last one (sleepy devices can keep an action queued until they wake);
  `CANCELED` when the bridge goes offline. A sender that disconnects does not
  cancel its action: it still runs and is recorded.

### Core runs

Each start of core is a **run**, with a heartbeat that keeps its stop time
current. The time between one run's stop and the next run's start is a **gap**:
nothing was recorded then. Values carry across it (a value holds until its next
recorded change); charts shade it so it is clear nothing was observed.

## Recording rules

- **Changes only.** Bridges resend whole services, so the recorder keeps the
  last value of every series and writes a row only when the value changes.
  Between rows the value holds (step interpolation).
- **Nothing at start.** The last values are loaded from the database when core
  starts, so the full state bridges resend on reconnect writes nothing unless
  it differs. Devices that have been offline for weeks get no new rows.
- **Timestamps.** A row is stamped with the attribute's own time: the device's
  sample time when the bridge gives one, otherwise the time core received it. A
  time more than a minute in the future is taken to be a wrong clock and
  replaced by the receive time.
- **Same millisecond.** Rows are keyed by series and millisecond. Several changes
  in one millisecond are kept, in order, one millisecond apart.
- **Late samples.** A sample older than the newest one is stored but does not
  become the current value for change detection.
- **Batches.** Rows are written in one transaction every 2 seconds or every
  1000 rows, whichever comes first, to keep commits (and flash wear) low. If
  the database refuses writes, up to 100000 rows are held in memory and the
  oldest are dropped past that.

## Storage

The database is `history.sqlite` in the core config directory (the
`--config-dir` path, `woodhouse.db` by default), created owner-only (0600). It
uses WAL mode, so `history.sqlite-wal` and `history.sqlite-shm` sit next to it
while core runs. It is separate from the core's JSON/YAML state so it can be
deleted, moved to other storage or excluded from backups on its own.

| Table | Holds |
|---|---|
| `series` | One row per series: ids, service type, kind, unit |
| `samples` | Raw numeric values `(series_id, ts_ms) -> value` (sample and counter kinds) |
| `states` | State transitions `(series_id, ts_ms) -> value` |
| `rollup_1m`, `rollup_1h` | Per bucket: mean, min, max, last, increase, count |
| `events` | Events with their fields (protobuf) |
| `actions` | Actions with the request (protobuf), origin, status and times |
| `runs` | Core run start and stop times |
| `meta` | Schema version and rollup watermarks |

Times are milliseconds since the Unix epoch, UTC. The schema is versioned in
`meta` and migrated on open.

### Rollups

A job every minute summarises closed minutes of raw samples into `rollup_1m`,
and closed hours of minutes into `rollup_1h`, each from a watermark kept in
`meta` (so restarts neither redo nor skip work).

- `mean` is time-weighted, using the value carried in from before the bucket,
  over the time core was running (time inside gaps is not weighted).
- `min` and `max` include the carried-in value when it held for part of the
  bucket. `count` is the number of raw rows.
- `increase` (counters) is the sum of positive deltas; a drop counts as a reset
  and adds the new value.
- Only buckets with raw rows get a row: a quiet series carries its value.
- The last 5 minutes are re-rolled on every run, and a sample written behind
  the watermark (up to 7 days late) makes its minutes and hours be rebuilt.

### Retention

A job every hour deletes old rows in small batches. The newest raw sample or
state of every series is always kept, however old, so the current value
survives and restarts seed correctly.

| Data | Default |
|---|---|
| Raw `samples` | 30 days |
| `rollup_1m` | 365 days |
| `rollup_1h` | forever |
| `states` | forever (they are sparse) |
| `events`, `actions` | 365 days |

## Configuration

In `woodhouse.yaml` (all optional; durations are Go duration strings, `0s` means
forever):

```yaml
history:
  enabled: true
  retention:
    raw: 720h
    rollup-1m: 8760h
    rollup-1h: 0s
    states: 0s
    events: 8760h
    actions: 8760h
```

With `enabled: false`, or if the database cannot be opened, core still starts:
nothing is recorded and `HistoryService` answers `FailedPrecondition`, which the
webui takes as "no history" and hides its History sections.

To start history from scratch, stop core and delete `history.sqlite*` from the
config directory.

## API: HistoryService

| RPC | Returns |
|---|---|
| `ListSeries(selector)` | Matching series with kind, unit, first and last time |
| `QuerySeries(selectors, start_ms, end_ms, max_points)` | Values of the matching series over the range |
| `QueryEvents(selector, start_ms, end_ms, limit, page_token)` | Events, newest first |
| `QueryActions(selector, start_ms, end_ms, limit, page_token)` | Actions, newest first |

A **selector** matches on any of `device_ids`, `endpoint_id` (with exactly one
device), `zone_id`, `service_types`, `service_ids` and `ids` (attribute ids for
series, event ids for events). Set fields are ANDed, entries of one field ORed.
`zone_id` is resolved at query time against the zone's current members,
including endpoints that override their device's zone. So "all temperatures in
the bedroom" needs no device ids:

```json
{"selectors": [{"zone_id": "<zone id>", "service_types": ["TEMPERATURE"], "ids": ["temperature"]}],
 "start_ms": "<now - 24h>", "max_points": 500}
```

### Resolution and buckets

`QuerySeries` aims for at most `max_points` points per series (default 1000).
The bucket size is the span over the points wanted, rounded up to a standard
step: 1s, 2s, 5s, 10s, 15s, 30s, 1m, 2m, 5m, 10m, 15m, 30m, 1h, 2h, 3h, 6h,
12h, 1d, 2d, 7d, 14d, 28d. The source is the finest tier that has data back to
the range start:

| Bucket | Source (`resolution`) |
|---|---|
| under a minute | raw samples (`RAW`) |
| a minute up to an hour | `rollup_1m` (`MINUTE`) |
| an hour or more | `rollup_1h` (`HOUR`) |

A raw series with no more samples than fit is returned as recorded
(`bucket_ms` 0); otherwise it is aggregated on the fly into buckets
(`bucket_ms` set). Rollup rows are merged into the bucket size the same way.
The part of the range after the rollup watermark is filled from raw samples, so
the current minute or hour is always included.

Buckets are aligned to multiples of their size (the first is cut to start at
`start_ms`), not to the range start. A live chart's start moves on every
refresh; with aligned buckets the same samples always fall in the same buckets,
so history does not reshuffle as the window slides.

Other details of the response:

- A value recorded before `start_ms` is included as the first point (numeric) or
  transition (state), stamped at `start_ms`, gaps or not.
- State series are returned as raw transitions (at most 10000 per series).
- `gaps` lists core downtime inside the range.
- At most 500 series can be queried at once.

### Trying it from the command line

`whctl` treats `HistoryService` as a user service:

```sh
whctl call HistoryService/ListSeries '{"selector": {"device_ids": ["<device id>"]}}'
whctl call HistoryService/QueryEvents '{"selector": {"zone_id": "<zone id>"}, "limit": 20}'
```

## Webui

Device and zone pages have a History section (`history-section.svelte`):

- Charts are planned from the series that exist (`ListSeries`): per-service
  presets on device pages (thermostat temperature and setpoint with a
  heating-demand band, light, power and energy, ...), and families across
  devices on zone pages (Temperature, Humidity, Power, an Activity band chart).
  Secondary series go into a collapsed Diagnostics / More block, queried only
  when opened.
- Rendering uses uPlot: lines, counter increases as bars, state lanes, event
  markers and shaded gaps. Lines and lanes hold their last value up to now and
  across gaps.
- **Settings** (attributes the schema marks writable, `perms: rw`: brightness,
  setpoints, volume, ...) are stepped lines. When bucketed they plot each
  bucket's last value, never a mean that was never set, and get no band.
- **Readings** (read-only attributes) are interpolated lines. When bucketed
  they plot the mean, with a shaded band between each bucket's min and max so
  short peaks stay visible; the tooltip shows them as `(min x, max y)`.
- Range presets 1h, 24h, 7d, 30d, 1y, and drag to zoom.
- **Live:** presets refresh every 5s (1h), 15s (24h), 1m (7d), 5m (30d) or 15m
  (1y) while the tab is visible, and at once on returning to it. A refresh
  updates the charts in place (no rebuild), so the cursor and tooltip survive.
  The Live button pauses it; a zoomed range is fixed.
- All charts in a section share one crosshair; the tooltip shows on the chart
  under the pointer, with each series' value at that time.
- Events and actions logs, paged, also refreshed while live (as long as only
  the first page is loaded).

## Limitations

- Actions for an unknown device, or one with no bridge, are not recorded (there
  is no device to file them under).
- A sample more than 7 days late is stored but its rollups are not rebuilt.
- Raw storage costs roughly 20 to 40 bytes a row. If raw retention needs to
  grow a lot, older raw rows could be compressed into per-series daily blobs
  inside the same database.
