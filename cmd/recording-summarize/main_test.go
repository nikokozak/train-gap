package main

import (
	"testing"

	"github.com/nikokozak/train-gap/internal/recording"
)

// Run k goes from route[k] to route[k+1]; the stops fill the ride around the runs.
func TestLabelRuns(t *testing.T) {
	route := []recording.RouteStation{{ID: "A", Name: "Alpha"}, {ID: "B", Name: "Bravo"}, {ID: "C", Name: "Charlie"}}
	runs := []recording.TimeSpan{{StartMS: 20_000, EndMS: 80_000}, {StartMS: 95_000, EndMS: 155_000}}

	ride := recording.TimeSpan{StartMS: 5_000, EndMS: 170_000} // Walks before 5 s and from 170 s are left out.
	segments, stops := labelRuns(route, runs, ride, nil)
	if len(segments) != 2 || segments[1].FromStationName != "Bravo" || segments[1].ToStationName != "Charlie" || segments[1].DurationMS != 60_000 {
		t.Fatalf("segments = %+v; want Alpha->Bravo, Bravo->Charlie", segments)
	}
	wantStops := []struct {
		stationID      string
		startMS, endMS int64
	}{{"A", 5_000, 20_000}, {"B", 80_000, 95_000}, {"C", 155_000, 170_000}}
	if len(stops) != len(wantStops) {
		t.Fatalf("stops = %+v; want 3", stops)
	}
	for index, want := range wantStops {
		if stops[index].StationID != want.stationID || stops[index].StartTMS != want.startMS || stops[index].EndTMS != want.endMS {
			t.Fatalf("stop %d = %+v; want %+v", index, stops[index], want)
		}
	}
}

// Each request counts in the window it was sent in; a nil round trip is a lost request.
func TestUDPStatsBetween(t *testing.T) {
	milliseconds := func(value int64) *int64 { return &value }
	probes := []recording.UDPProbe{
		{TMS: 0, IntervalMS: 200, RTTMS: []*int64{milliseconds(30), nil, milliseconds(50), milliseconds(40), nil}},
		{TMS: 1_000, IntervalMS: 200, RTTMS: []*int64{nil, nil, nil, nil, nil}}, // A tunnel.
	}
	tests := []struct {
		name                   string
		startMS, endMS         int64
		wantRequests, wantLost int
		wantMedianMS           int64 // 0 when no request was answered.
	}{
		{"whole ride", 0, 2_000, 10, 7, 40},
		{"first second", 0, 1_000, 5, 2, 40},
		{"requests sent at 400 and 600 ms", 400, 700, 2, 0, 40}, // The lower middle value.
		{"the tunnel", 1_000, 2_000, 5, 5, 0},
	}
	for _, test := range tests {
		stats := udpStatsBetween(probes, test.startMS, test.endMS)
		medianMS := int64(0)
		if stats.UDPRTTP50MS != nil {
			medianMS = *stats.UDPRTTP50MS
		}
		if stats.UDPRequests != test.wantRequests || stats.UDPRequests-stats.UDPReplies != test.wantLost || medianMS != test.wantMedianMS {
			t.Errorf("%s: %d requests, %d lost, median %d ms; want %d, %d, %d", test.name,
				stats.UDPRequests, stats.UDPRequests-stats.UDPReplies, medianMS, test.wantRequests, test.wantLost, test.wantMedianMS)
		}
	}
}

// A complete probe is fast but has no speed; a cut-off probe with data has one; others count neither.
func TestDownloadStatsOf(t *testing.T) {
	milliseconds := func(value int64) *int64 { return &value }
	probes := []recording.DownloadProbe{
		{Outcome: recording.DownloadComplete, BytesReceived: 2_000_000, FirstByteMS: milliseconds(80), DurationMS: 400},
		{Outcome: recording.DownloadCutOff, BytesReceived: 250_000, FirstByteMS: milliseconds(0), DurationMS: 2_000},   // 1000 kbit/s
		{Outcome: recording.DownloadCutOff, BytesReceived: 50_000, FirstByteMS: milliseconds(400), DurationMS: 2_000},  // 250 kbit/s
		{Outcome: recording.DownloadCutOff, BytesReceived: 1_000_000, FirstByteMS: milliseconds(0), DurationMS: 2_000}, // 4000 kbit/s
		{Outcome: recording.DownloadError, Error: "URLError -1009"},
	}
	stats := downloadStatsOf(probes)
	if stats.DownloadProbes != 5 || stats.DownloadComplete != 1 || stats.DownloadMeasured != 3 {
		t.Fatalf("stats = %+v; want 5 probes, 1 complete, 3 measured", stats)
	}
	if *stats.DownloadKbpsP50 != 1_000 || *stats.DownloadKbpsMin != 250 {
		t.Fatalf("p50 %d, slowest %d kbit/s; want 1000, 250", *stats.DownloadKbpsP50, *stats.DownloadKbpsMin)
	}
}
