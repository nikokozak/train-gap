# Recordings (real subway measurements)

Each ride in Train-Gap starts as a recording from the iPhone app [Train-Gap Recorder](https://github.com/nikokozak/train-gap-recorder). Its README explains how to install it, record a ride, and share the file. A recording is one NDJSON event per line, as defined in `schemas/recording.v1.schema.json`. This page explains how Train-Gap turns a recording into a ride.

The recorder records evidence, not station labels: the probes, the motion, and your start and end stations. After the ride, `recording-summarize` finds the stops in the motion trace and labels them from your start and end stations. Each recording includes the line and station names in `session_start`, so the tools do not need the recorder's station list.

## What’s in the NDJSON

One event per line. `t_ms` is milliseconds since the session started. The clock keeps counting while the phone sleeps, so time the app did not run shows as a gap in the data.
- `session_start`: route, start station, the stations in ride order (`route_stations`), carrier, probe URLs, STUN server (`udp_probe_server`), download probe settings (`download_probe`), motion rate
- `sample`: one network probe per second, plus network path and radio type (LTE, NR)
- `udp_probe`: one second of UDP requests (see below)
- `download_probe`: one download of up to 2 MB, every 10 s (see below)
- `motion`: one second of accelerometer readings (20 Hz, milli-g, gravity removed)
- `mark`: the rider tapped Station (`"kind": "station"`) or Anomaly (`"kind": "anomaly"`). Recordings before 2026-10-14 have no `kind`: a station mark.
- `session_end`: Stop time, end station (absent for "Not sure"), the note typed at Finish, and a summary
- `note`: a note added after the ride, in Sessions. It comes after `session_end`; there can be several.

Recordings from before 2026-10 contain `station_depart`, `station_arrive`, and `undo` markers instead of `motion` and `mark`.

### Probe semantics (rate-limit friendly)

Each `sample` includes an HTTP probe:
- A probe starts every second on a fixed clock. A slow probe does not delay the next one, so probes can overlap and samples can appear out of `t_ms` order.
- A **small probe set** (multiple URLs) is used and rotated round-robin.
- If we get *any* HTTP response, `probe.ok=true` (even non-2xx).
- If an endpoint returns **HTTP 429**, it is recorded as `probe.error="rate_limited"` and that URL is temporarily backed off.
- Only transport failures and timeouts (4 s) result in `probe.ok=false`.
- `reused_connection=false` means `rtt_ms` includes DNS, TCP, and TLS setup, for example the first probe after a blackout.

### UDP probe (packet loss)

The HTTP probe goes over TCP, which resends lost packets, so it shows delay but not loss. Calls, voice, and games feel the loss. The recorder also sends a STUN Binding request (the small "what is my address" request that WebRTC uses) to `stun.cloudflare.com:3478` five times a second:
- Each `udp_probe` event has the requests of one second, `interval_ms` (200) apart from `t_ms`. `rtt_ms` has one entry per request: the round trip, or `null` when no reply came within 2 s.
- A request is also lost when the phone has no network path at all. The recorder does not queue it.
- If 10 requests in a row are lost while the HTTP probe gets through, the recorder opens a new UDP flow. After a tunnel, the carrier can give the phone a new address.
- The summary shows the loss and round trips for the ride, each segment, and each stop. Recordings before 2026-10-14 have no UDP probe.

The STUN server sees the phone's public address, as the HTTP probe URLs do. Its reply contains that address; the recorder does not save it.

### Download probe (speed)

The HTTP probe is a tiny request, so it shows the delay but not how fast data can flow. Every 10 s, the recorder downloads up to 2 MB from Cloudflare's speed test server (`speed.cloudflare.com`). The response may take up to 5 s: in a weak signal, a new connection alone can take several seconds. After the response, the body runs at most 2 s:
- `outcome` `cut_off`: a time limit stopped it. With `first_byte_ms`, the body ran its 2 s, so the link was slow: `bytes_received` over the time after `first_byte_ms` is the speed. Without it, no response came in 5 s.
- `outcome` `complete`: all 2 MB arrived within 2 s of the response, so the link was faster than 8 Mbit/s. The probe cannot tell how much faster.
- `outcome` `error`: it failed: for example without service, or the server answered with an error (`"error": "HTTP 429"`) or a body shorter than 2 MB (`"short body"`). Only a full 2 MB body counts as `complete`.
- On a fast link this uses up to 180 MB in a 15-minute ride; in tunnels, much less. The rider can turn the probe off in the recorder's setup. Recordings before 2026-11-05 have no download probe.

While a download's data flows, it fills the link, and the other probes queue behind it. So the ride export does not use their readings that ran while a download's data flowed, from its first byte to its end (a download that moved no data crowds out nothing): a delay probe that got through keeps its service but takes the delay measured before the download (or, at the start of a ride, the first one after it), and a UDP burst takes the loss of the second before.

## Summarize a recording

```bash
go run ./cmd/recording-summarize -- path/to/session.ndjson
```

JSON output (segments and stops with times and probe statistics):

```bash
go run ./cmd/recording-summarize --json -- path/to/session.ndjson
```

### How stops are found

Your start and end stations give the number of segments. The summarizer then finds where the stops are, using two kinds of evidence:
- **Motion.** A running train makes the phone jolt; a stopped train does not. The jolt is measured relative to the ride's own typical level, so it does not matter whether the phone is in your hand or your pocket.
- **Service.** Stations have cell service. On lines without tunnel coverage, each tunnel shows as one long stretch of failed probes. A quiet stretch without service is a train crawling in a tunnel, not a stop.
- **Station marks**, if you tapped **Station** when the doors opened. A run never contains a mark (more than 3 s from its ends), so each mark falls in a stop. Marks outweigh tunnels: a station with weak service can look like a tunnel. If you chose "Not sure" at the end, or stopped from the lock screen, each marked stop counts as one run: tap at every stop up to and including the one where you get off, but not at the start. A mark tapped by mistake makes this count wrong; then the tunnel count is tried too, and the fit with a mark at every stop wins.
- **Walking.** Walking jolts much harder than a train: 300 mg or more for at least 10 s. You are not on the train while you walk, so the ride lies between walks. A walk to the train before the first run, and a walk off it if you tap Stop late, are left out of the ride, with everything after that walk. The summary shows the ride that is left ("ride: 0:00 to 15:58").

It chooses the stops that fit both best over the whole ride. Motion after the Stop tap is ignored.

Stay in one car. A walk at a station in the middle of the ride (for example, to change cars) prevents `matched`.

The result is in `stop_detection.status`:
- `marked`: your station marks place the stops; every stop between two runs has one. This is the most reliable case.
- `matched`: the number of tunnels without service equals the number of segments. Each segment contains one tunnel; motion places the stops. This is the reliable case.
- `motion_only`: the tunnels did not match the count (a tunnel with service, elevated track, or an express train passing stations). Motion and service place the stops. Check the stop list.
- `unverified_end`: you chose "Not sure". Your marked stops or the tunnel count give the number of segments, but not every stop has a mark.
- `count_unknown`: "Not sure", with no marks, and the tunnels do not give a count. No labels.
- `no_fit`: no split fits the time limits. Check the end station.
- `no_motion`: the recording has no motion data.

### Checking and tuning (calibration ride)

On a calibration ride, tap **Station** when the doors open at each station. The summary then reports how many station marks fall in detected stops ("station marks near detected stops"). A mark is near a stop when it is within 3 s of it. If you walk off the train as the doors open, that last mark will not count.

To see the evidence second by second:

```bash
go run ./cmd/recording-summarize -energy -- path/to/session.ndjson > energy.csv
```

Each row is one second: the jolt, the smoothed jolt, the jolt relative to the ride's typical level (stops are well below 1), service (`1` a probe got through, `0` probes failed), `mark` (`station` or `anomaly`) where you tapped a mark button, and `walking` (`1` for walking). The flags `-min-stop-s`, `-min-segment-s`, `-smooth-s`, and `-tunnel-gap-s` change the limits.

## Ride your recording

```bash
train-gap --ride path/to/session.ndjson
train-gap run --ride path/to/session.ndjson -- npm test
```

Train-Gap finds the stops as above and plays the ride as it was recorded. Each second gets the result of the probe that started in it:
- A failed probe is a second without service. Connections stall through it.
- A successful probe sets the added delay to half its round-trip time. A probe on a new connection includes TCP and TLS setup, so it counts as three round trips.
- A download probe that was cut off limits the download speed of all connections together, as the phone has one radio link, until the next probe (at most 10 s). A probe that finished, or failed, sets no limit.
- The share of UDP requests lost in a second is the loss that the UDP relay (`--udp`) applies in that second.

The stop detection status must be `marked`, `matched`, `motion_only`, or `unverified_end`.

## Add your ride to Train-Gap

Rides in [`rides/`](../rides/) ship with Train-Gap. To add yours:

1) Export it:

   ```bash
   go run ./cmd/ride-export path/to/session.ndjson
   ```

   This writes `rides/<line>-<from>-to-<to>-<month>-<id>.json`. If stop detection was not `marked` or `matched`, the tool says so; check the stops with `recording-summarize` first.
2) Try it: `go run . --ride <name>`.
3) Open a pull request with the new file. `go test ./rides` checks that it plays on its line.

A ride file keeps the line, the stations, the stops and runs, the month, the carrier, and values for each second: the delay in milliseconds, or `-1` for no service; and, if the recording measured them, the download speed in kbit/s (`0` for no limit) and the UDP loss in percent. It leaves out the day and time, the device, the session ID, the probe URLs, and the motion data. A route that you ride every day still shows roughly where you live or work; share only the rides that you are comfortable with.

## Station dataset

`internal/lines/lines.json` is the station dataset. The simulator embeds it, and the recorder app has a copy for its station picker. Station IDs are GTFS stop IDs, so recordings and the simulator use the same IDs.

To rebuild it from the [MTA GTFS zip](https://new.mta.info/developers):

```bash
go run ./cmd/lines-gtfs -in /path/to/google_transit.zip -replace-existing
```

Rides refer to stations by these IDs, and each run must join two neighbouring stations of the line. After a rebuild, `go test ./rides` checks that every ride still fits. Copy the new file to the recorder too (see its README).
