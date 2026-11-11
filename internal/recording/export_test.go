package recording

import (
	"reflect"
	"testing"

	"github.com/nikokozak/train-gap/rides"
)

// probe builds one sample. A negative rtt is a failed probe.
func probe(timeMS int64, rttMS int64, isReused bool) Sample {
	var sample Sample
	sample.TMS = timeMS
	if rttMS >= 0 {
		sample.Probe.OK = true
		sample.Probe.RTTMS = &rttMS
		sample.Probe.ReusedConnection = &isReused
	}
	return sample
}

func TestMeasuredDelays(t *testing.T) {
	samples := []Sample{
		probe(1_200, 80, true),   // Second 1. Second 0 has no probe: it takes the first value.
		probe(2_100, -1, false),  // Second 2: failed.
		probe(2_900, 300, false), // Second 2 again: a success wins. A new connection is three round trips.
		probe(3_000, -1, false),  // Second 3: failed. Second 4 has no probe: it keeps the failure.
	}
	want := []int{40, 40, 50, rides.NoService, rides.NoService}
	if got := measuredDelays(samples, 4_500, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("measuredDelays() = %v; want %v", got, want)
	}
}

// A download moved data from 1.5 s to 3.5 s: probes that ran then are crowded out. A crowded-out
// success keeps service but takes the last clean delay; a failure still counts.
func TestMeasuredDelaysSkipsCrowdedOutProbes(t *testing.T) {
	firstByteMS := int64(0)
	downloads := downloadWindows([]DownloadProbe{{TMS: 1_500, BytesReceived: 400_000, FirstByteMS: &firstByteMS, DurationMS: 2_000, Outcome: DownloadCutOff}})
	samples := []Sample{
		probe(0, 80, true),      // Second 0: clean, 40 ms each way.
		probe(1_000, 900, true), // Second 1: crowded out, so the 40 ms from before.
		probe(2_000, -1, false), // Second 2: failed during the download: still no service.
		probe(3_000, 700, true), // Second 3: crowded out after a failure: 40 ms, the last clean value.
		probe(4_000, 60, true),  // Second 4: clean again.
	}
	want := []int{40, 40, rides.NoService, 40, 30}
	if got := measuredDelays(samples, 5_000, downloads); !reflect.DeepEqual(got, want) {
		t.Fatalf("measuredDelays() = %v; want %v", got, want)
	}
}

// The recorder's first download starts with the ride, before any clean delay: the crowded-out
// seconds take the first clean delay after them, and a second without a probe follows suit.
func TestMeasuredDelaysAtTheStartOfARide(t *testing.T) {
	firstByteMS := int64(100)
	downloads := downloadWindows([]DownloadProbe{{TMS: 400, BytesReceived: 2_000_000, FirstByteMS: &firstByteMS, DurationMS: 2_200, Outcome: DownloadComplete}})
	samples := []Sample{
		probe(0, 600, true),     // Second 0: crowded out (300 ms each way, inflated).
		probe(1_000, 800, true), // Second 1: crowded out. Second 2 has no probe.
		probe(3_000, 80, true),  // Second 3: the first clean delay, 40 ms.
	}
	want := []int{40, 40, 40, 40}
	if got := measuredDelays(samples, 4_000, downloads); !reflect.DeepEqual(got, want) {
		t.Fatalf("measuredDelays() = %v; want %v", got, want)
	}
}

// A download that moved no data, as without service, crowds nothing out.
func TestDownloadWindowsNeedData(t *testing.T) {
	firstByteMS := int64(300)
	windows := downloadWindows([]DownloadProbe{
		{TMS: 10_000, DurationMS: 5, Outcome: DownloadError, Error: "URLError -1009"},
		{TMS: 20_000, DurationMS: 2_000, Outcome: DownloadCutOff}, // No response in 2 s.
		{TMS: 30_000, BytesReceived: 500_000, FirstByteMS: &firstByteMS, DurationMS: 2_000, Outcome: DownloadCutOff},
	})
	if want := []TimeSpan{{StartMS: 30_300, EndMS: 32_000}}; !reflect.DeepEqual(windows, want) {
		t.Fatalf("downloadWindows() = %v; want %v", windows, want)
	}
}

// A measured speed holds until the next probe, for at most one interval; other probes mean no limit.
func TestMeasuredDownloadKbps(t *testing.T) {
	milliseconds := func(value int64) *int64 { return &value }
	probes := []DownloadProbe{
		{TMS: 20_000, BytesReceived: 10, FirstByteMS: milliseconds(0), DurationMS: 2_000, Outcome: DownloadCutOff}, // 0 kbit/s, kept as 1.
		{TMS: 0, BytesReceived: 250_000, FirstByteMS: milliseconds(0), DurationMS: 2_000, Outcome: DownloadCutOff}, // 1000 kbit/s.
		{TMS: 10_000, BytesReceived: 2_000_000, FirstByteMS: milliseconds(50), DurationMS: 300, Outcome: DownloadComplete},
		{TMS: 30_000, Outcome: DownloadError, Error: "URLError -1009"},
	}
	got := measuredDownloadKbps(probes, 10_000, 36)
	for second, speed := range got {
		want := 0
		switch {
		case second < 10:
			want = 1_000
		case second >= 20 && second < 30:
			want = 1
		}
		if speed != want {
			t.Fatalf("second %d: %d kbit/s; want %d (all: %v)", second, speed, want, got)
		}
	}
}

// A probe that started before the download's first byte but was still running when the data
// flowed queued behind it too.
func TestMeasuredDelaysCatchesProbesStillRunning(t *testing.T) {
	firstByteMS := int64(1_600)
	downloads := downloadWindows([]DownloadProbe{{TMS: 1_000, BytesReceived: 300_000, FirstByteMS: &firstByteMS, DurationMS: 2_000, Outcome: DownloadCutOff}})
	samples := []Sample{
		probe(0, 80, true),       // Second 0: clean, 40 ms.
		probe(1_000, 1900, true), // Second 1: ran 1.0-2.9 s, into the data from 2.6 s: crowded out.
		probe(2_000, 120, true),  // Second 2: ran 2.0-2.12 s, before the data: clean, 60 ms.
	}
	want := []int{40, 40, 60}
	if got := measuredDelays(samples, 3_000, downloads); !reflect.DeepEqual(got, want) {
		t.Fatalf("measuredDelays() = %v; want %v", got, want)
	}
}

// Each burst's loss holds until the next; a burst whose replies or deadlines ran into a download is
// left out.
func TestMeasuredUDPLoss(t *testing.T) {
	milliseconds := func(value int64) *int64 { return &value }
	answered, lost := milliseconds(30), (*int64)(nil)
	probes := []UDPProbe{
		{TMS: 0, IntervalMS: 200, RTTMS: []*int64{answered, lost, answered, answered, answered}},         // 20%; waits until 2.2 s.
		{TMS: 1_000, IntervalMS: 200, RTTMS: []*int64{answered, answered, answered, answered, answered}}, // Ends at 1.83 s.
		{TMS: 2_000, IntervalMS: 200, RTTMS: []*int64{lost, lost, lost, lost, lost}},                     // Waits until 4.8 s: left out.
		{TMS: 4_000, IntervalMS: 200, RTTMS: []*int64{lost, lost, lost, lost, lost}},                     // 100%, after the download.
	}
	downloads := []TimeSpan{{StartMS: 3_500, EndMS: 4_000}}
	want := []int{20, 0, 0, 0, 100, 100}
	if got := measuredUDPLoss(probes, downloads, 6); !reflect.DeepEqual(got, want) {
		t.Fatalf("measuredUDPLoss() = %v; want %v", got, want)
	}
}

// A recorded ride A -> B -> C becomes stops and runs with whole seconds, and keeps only the month.
func TestToRide(t *testing.T) {
	batches, samples := syntheticRide(stationTunnelStation(phase{15, quietJolt, true}, phase{40, runningJolt, false})...)
	for index := range samples {
		if samples[index].Probe.OK {
			samples[index] = probe(samples[index].TMS, 50, true)
		}
	}
	stopTapMS := int64(175_000)
	recorded := Recording{
		Start: SessionStart{
			StartedAt:     "2026-10-03T12:00:00.250Z",
			LineID:        "X",
			Carrier:       "Verizon",
			RouteStations: []RouteStation{{"A", "Alpha"}, {"B", "Bravo"}, {"C", "Charlie"}},
		},
		Motion:  batches,
		Samples: samples,
		End:     SessionEnd{TMS: &stopTapMS, EndStationID: "C"},
	}

	ride, detection, err := ToRide(recorded)
	if err != nil {
		t.Fatal(err)
	}
	if detection.Status != StatusMatched || ride.LineID != "X" || ride.Month != "2026-10" || ride.Carrier != "Verizon" {
		t.Fatalf("ride = %+v, status %s; want line X, month 2026-10, Verizon, matched", ride, detection.Status)
	}
	type step struct {
		station, from, to string
		seconds           int
	}
	var got []step
	for _, phase := range ride.Phases {
		got = append(got, step{phase.StationID, phase.FromID, phase.ToID, len(phase.DelayMS)})
	}
	// Runs from stop detection: 20-80 s and 95-155 s; the ride ends with the Stop tap at 175 s.
	want := []step{{"A", "", "", 20}, {"", "A", "B", 60}, {"B", "", "", 15}, {"", "B", "C", 60}, {"C", "", "", 20}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("phases = %+v; want %+v", got, want)
	}
	// The tunnel is 20-60 s into the ride: 30 s is 10 s into the first run.
	if delay := ride.Phases[1].DelayMS[10]; delay != rides.NoService {
		t.Fatalf("in the tunnel: delay %d; want no service", delay)
	}
	if ride.Phases[0].DownloadKbps != nil || ride.Phases[0].UDPLossPercent != nil {
		t.Fatalf("a recording without download or UDP probes gave %+v; want neither", ride.Phases[0])
	}
	if delay := ride.Phases[2].DelayMS[5]; delay != 25 {
		t.Fatalf("at B: delay %d ms; want 25 (half the 50 ms round trip)", delay)
	}
}

// The rider walked for 30 s before the ride, and tapped Stop long after walking off the train.
// The ride file starts after the first walk and ends where the second begins.
func TestToRideLeavesOutWalks(t *testing.T) {
	phases := []phase{{30, walkingJolt, true}}
	phases = append(phases, stationTunnelStation(phase{15, quietJolt, true}, phase{40, runningJolt, false})...)
	phases = append(phases, phase{40, walkingJolt, true}, phase{60, movingInCarJolt, true})
	batches, samples := syntheticRide(phases...)
	recorded := Recording{
		Start: SessionStart{
			StartedAt:     "2026-10-03T12:00:00Z",
			LineID:        "X",
			RouteStations: []RouteStation{{"A", "Alpha"}, {"B", "Bravo"}, {"C", "Charlie"}},
		},
		Motion:  batches,
		Samples: samples,
		End:     SessionEnd{EndStationID: "C"},
	}
	ride, _, err := ToRide(recorded)
	if err != nil {
		t.Fatal(err)
	}
	var seconds []int
	for _, phase := range ride.Phases {
		seconds = append(seconds, len(phase.DelayMS))
	}
	// As in TestToRide, without the 30 s walk before and everything from 205 s on.
	if want := []int{20, 60, 15, 60, 20}; !reflect.DeepEqual(seconds, want) {
		t.Fatalf("phase lengths = %v s; want %v s", seconds, want)
	}
}
