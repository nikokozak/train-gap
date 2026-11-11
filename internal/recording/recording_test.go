package recording

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeRecording writes events as NDJSON, plus any raw lines, and returns the file path.
func writeRecording(t *testing.T, events []any, rawLines ...string) string {
	t.Helper()
	var lines []string
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(encoded))
	}
	lines = append(lines, rawLines...)
	path := filepath.Join(t.TempDir(), "ride.ndjson")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Read must use the exact JSON names the iPhone app writes (RecorderEvents.swift). A wrong tag
// would otherwise skip detection or drop the end station silently.
func TestReadNewRecorderEvents(t *testing.T) {
	events := []any{map[string]any{
		"type": "session_start", "v": 1, "session_id": "test", "started_at": "2026-10-03T12:00:00.250Z",
		"line_id": "X", "from_station_id": "A", "direction": "forward", "udp_probe_server": "stun.example.com:3478",
		"download_probe": map[string]any{"url": "https://speed.cloudflare.com/__down?bytes=2000000", "byte_limit": 2_000_000, "response_time_limit_ms": 5_000, "time_limit_ms": 2_000, "interval_ms": 10_000},
		"route_stations": []map[string]string{{"id": "A", "name": "Alpha"}, {"id": "B", "name": "Bravo"}, {"id": "C", "name": "Charlie"}},
	}}
	batches, samples := syntheticRide(stationTunnelStation(phase{15, quietJolt, true}, phase{40, runningJolt, false})...)
	for index, batch := range batches {
		events = append(events,
			struct {
				Type string `json:"type"`
				MotionBatch
			}{"motion", batch},
			map[string]any{"type": "sample", "t_ms": samples[index].TMS, "path": map[string]any{"status": "satisfied"},
				"probe": map[string]any{"ok": samples[index].Probe.OK, "rtt_ms": 50, "reused_connection": true}},
		)
	}
	events = append(events,
		map[string]any{"type": "mark", "t_ms": 85_000},
		map[string]any{"type": "udp_probe", "t_ms": 1_000, "interval_ms": 200, "rtt_ms": []any{31, nil, 40}},
		map[string]any{"type": "session_end", "t_ms": 175_000, "ended_at": "2026-10-03T12:03:00Z", "end_station_id": "C", "end_station_name": "Charlie"},
		map[string]any{"type": "note", "added_at": "2026-10-03T13:00:00Z", "text": "phone in a pocket"},
	)
	path := writeRecording(t, events,
		// As the recorder wrote them in the simulator (2026-11-05); the second with a slower link.
		`{"outcome":"complete","first_byte_ms":151,"duration_ms":668,"type":"download_probe","t_ms":428,"bytes_received":2000000}`,
		`{"t_ms":10446,"duration_ms":2001,"outcome":"cut_off","bytes_received":250000,"type":"download_probe","first_byte_ms":71}`,
		`{"type":"sample","t_ms":176000,"pro`) // Cut off by a crash.

	recording, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if recording.DamagedLines != 1 || len(recording.Motion) != len(batches) || len(recording.Samples) != len(samples) {
		t.Fatalf("damaged %d, motion %d, samples %d; want 1, %d, %d", recording.DamagedLines, len(recording.Motion), len(recording.Samples), len(batches), len(samples))
	}
	if reused := recording.Samples[0].Probe.ReusedConnection; reused == nil || !*reused {
		t.Fatalf("reused_connection not read")
	}
	if recording.Start.UDPProbeServer != "stun.example.com:3478" || len(recording.UDPProbes) != 1 {
		t.Fatalf("udp_probe_server %q, %d udp_probe events; want stun.example.com:3478, 1", recording.Start.UDPProbeServer, len(recording.UDPProbes))
	}
	if probe := recording.UDPProbes[0]; probe.IntervalMS != 200 || len(probe.RTTMS) != 3 || *probe.RTTMS[0] != 31 || probe.RTTMS[1] != nil {
		t.Fatalf("udp_probe = %+v; want interval 200 and round trips [31, lost, 40]", probe)
	}
	if settings := recording.Start.DownloadProbe; settings == nil || settings.ByteLimit != 2_000_000 || settings.ResponseTimeLimitMS != 5_000 || settings.TimeLimitMS != 2_000 || settings.IntervalMS != 10_000 {
		t.Fatalf("download_probe settings = %+v; want 2 MB, 5 s for the response, 2 s for the body, every 10 s", settings)
	}
	if len(recording.DownloadProbes) != 2 || recording.DownloadProbes[0].Outcome != DownloadComplete || recording.DownloadProbes[1].TMS != 10_446 {
		t.Fatalf("download probes = %+v; want the two written", recording.DownloadProbes)
	}
	if speed, isMeasured := recording.DownloadProbes[1].KilobitsPerSecond(); !isMeasured || speed != 250_000*8/(2_001-71) {
		t.Fatalf("cut-off probe speed = %d kbit/s (measured %v); want %d", speed, isMeasured, 250_000*8/(2_001-71))
	}
	if len(recording.Notes) != 1 || recording.Notes[0].Text != "phone in a pocket" {
		t.Fatalf("notes = %+v; want the one added after the ride", recording.Notes)
	}
	if recording.EndMS() != 175_000 {
		t.Fatalf("EndMS() = %d; want 175000", recording.EndMS())
	}

	detection := DetectStops(recording, DefaultSettings)
	// The mark at 85 s is in the one stop between the runs, so the marks place the stops.
	if detection.Status != StatusMarked || detection.TunnelGaps != 2 || len(detection.Runs) != 2 {
		t.Fatalf("detection = %+v; want marked with 2 tunnel gaps and 2 runs", detection)
	}
	if detection.MarksNearStops != 1 {
		t.Fatalf("marks near stops = %d; want 1", detection.MarksNearStops)
	}
}

// Recordings from before 2026-10: undo removes the last marker.
func TestReadLegacyMarkers(t *testing.T) {
	path := writeRecording(t, []any{
		map[string]any{"type": "station_depart", "t_ms": 1000, "station_id": "A"},
		map[string]any{"type": "station_arrive", "t_ms": 60_000, "station_id": "B"},
		map[string]any{"type": "undo", "t_ms": 61_000},
	})
	recording, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(recording.LegacyMarkers) != 1 || recording.LegacyMarkers[0].Kind != "station_depart" {
		t.Fatalf("legacy markers = %+v; want the depart only", recording.LegacyMarkers)
	}
}

// Only a probe that the time limit cut off, with data, measured a speed.
func TestDownloadProbeKilobitsPerSecond(t *testing.T) {
	milliseconds := func(value int64) *int64 { return &value }
	tests := []struct {
		name       string
		probe      DownloadProbe
		want       int64
		isMeasured bool
	}{
		{"cut off: 500 kB in 2 s after the response", DownloadProbe{BytesReceived: 500_000, FirstByteMS: milliseconds(100), DurationMS: 2_100, Outcome: DownloadCutOff}, 2_000, true},
		{"complete: faster than the probe can tell", DownloadProbe{BytesReceived: 2_000_000, FirstByteMS: milliseconds(80), DurationMS: 400, Outcome: DownloadComplete}, 0, false},
		{"cut off before the response", DownloadProbe{DurationMS: 2_000, Outcome: DownloadCutOff}, 0, false},
		{"cut off with a response and no body", DownloadProbe{FirstByteMS: milliseconds(1_900), DurationMS: 2_000, Outcome: DownloadCutOff}, 0, false},
		{"error", DownloadProbe{Outcome: DownloadError, Error: "URLError -1009"}, 0, false},
	}
	for _, test := range tests {
		got, isMeasured := test.probe.KilobitsPerSecond()
		if got != test.want || isMeasured != test.isMeasured {
			t.Errorf("%s: KilobitsPerSecond() = %d, %v; want %d, %v", test.name, got, isMeasured, test.want, test.isMeasured)
		}
	}
}
