package recording

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/nikokozak/train-gap/rides"
)

// A probe on a new connection takes about three round trips: TCP, TLS, and the request. On the
// 3-train rides (2026-10-13) such probes had a median of 237-261 ms, against 75-85 ms on a reused
// connection.
const roundTripsPerNewConnection = 3

// ToRide turns a recording into a ride: the detected stops and runs, each with the delay measured
// in every second of it. It leaves out the rider's walks before and after the ride
// (Detection.Ride), and what could identify the rider or is not needed: the day and time, the
// device, the session ID, the probe URLs, and the motion data.
func ToRide(recording Recording) (rides.Ride, Detection, error) {
	detection := DetectStops(recording, DefaultSettings)
	if detection.Runs == nil {
		return rides.Ride{}, detection, fmt.Errorf("cannot find the stops (stop detection: %s); see docs/recordings.md", detection.Status)
	}
	startedAt, err := time.Parse(time.RFC3339, recording.Start.StartedAt)
	if err != nil {
		return rides.Ride{}, detection, fmt.Errorf("session_start started_at: %w", err)
	}

	downloads := downloadWindows(recording.DownloadProbes)
	delays := measuredDelays(recording.Samples, detection.Ride.EndMS, downloads)
	toSecond := func(timeMS int64) int { return min(int((timeMS+500)/1000), len(delays)) }
	var downloadKbps, udpLossPercent []int // Nil when the recording did not measure them.
	if settings := recording.Start.DownloadProbe; settings != nil {
		downloadKbps = measuredDownloadKbps(recording.DownloadProbes, settings.IntervalMS, len(delays))
	}
	if len(recording.UDPProbes) > 0 {
		udpLossPercent = measuredUDPLoss(recording.UDPProbes, downloads, len(delays))
	}

	ride := rides.Ride{LineID: recording.Start.LineID, Month: startedAt.UTC().Format("2006-01"), Carrier: recording.Start.Carrier}
	addPhase := func(phase rides.Phase, startSecond, endSecond int) {
		if endSecond <= startSecond {
			return // A stop shorter than half a second is left out.
		}
		phase.DelayMS = slices.Clone(delays[startSecond:endSecond])
		if downloadKbps != nil {
			phase.DownloadKbps = slices.Clone(downloadKbps[startSecond:endSecond])
		}
		if udpLossPercent != nil {
			phase.UDPLossPercent = slices.Clone(udpLossPercent[startSecond:endSecond])
		}
		ride.Phases = append(ride.Phases, phase)
	}
	route := recording.Start.RouteStations
	previousEnd := toSecond(detection.Ride.StartMS)
	for position, run := range detection.Runs {
		start, end := toSecond(run.StartMS), toSecond(run.EndMS)
		addPhase(rides.Phase{StationID: route[position].ID}, previousEnd, start)
		addPhase(rides.Phase{FromID: route[position].ID, ToID: route[position+1].ID}, start, end)
		previousEnd = end
	}
	addPhase(rides.Phase{StationID: route[len(detection.Runs)].ID}, previousEnd, len(delays))
	return ride, detection, nil
}

// downloadWindows are the times when download probes moved data: from the first byte to the end.
// Data fills the link, so other probes that run then queue behind it. A probe that moved no data
// (no service, an error) crowded nothing out.
func downloadWindows(probes []DownloadProbe) []TimeSpan {
	var windows []TimeSpan
	for _, probe := range probes {
		if probe.BytesReceived <= 0 {
			continue
		}
		firstByteMS := int64(0)
		if probe.FirstByteMS != nil {
			firstByteMS = *probe.FirstByteMS
		}
		windows = append(windows, TimeSpan{StartMS: probe.TMS + firstByteMS, EndMS: probe.TMS + probe.DurationMS})
	}
	return windows
}

// overlapsDownload reports a reading that ran in [startMS, endMS) while a download moved data: the
// download crowded it out. A reading that started earlier but was still running counts too.
func overlapsDownload(startMS, endMS int64, downloads []TimeSpan) bool {
	for _, window := range downloads {
		if startMS < window.EndMS && endMS > window.StartMS {
			return true
		}
	}
	return false
}

// The recorder counts a STUN request lost when no reply came within this time (StunProber.replyTimeout).
const udpReplyTimeoutMS = 2000

// udpBurstEndMS is when a STUN burst's last reply came, or its last lost request gave up.
func udpBurstEndMS(probe UDPProbe) int64 {
	endMS := probe.TMS
	for index, roundTripMS := range probe.RTTMS {
		waitedMS := int64(udpReplyTimeoutMS)
		if roundTripMS != nil {
			waitedMS = *roundTripMS
		}
		endMS = max(endMS, probe.TMS+int64(index)*probe.IntervalMS+waitedMS)
	}
	return endMS
}

// measuredDelays returns the delay in each second of the ride, from the probe that started in it.
// A second without a probe keeps the value before it. A probe that got through during a download
// still shows service, but its delay is the download's queue, so it takes the last clean delay
// before it; in the first seconds of a ride, before any clean delay, the first one after it (the
// recorder's first download starts with the ride).
func measuredDelays(samples []Sample, endMS int64, downloads []TimeSpan) []int {
	secondCount := int((endMS + 999) / 1000)
	delays := make([]int, secondCount)
	hasProbe := make([]bool, secondCount)
	isCrowdedOut := make([]bool, secondCount)
	for _, sample := range samples {
		second := int(sample.TMS / 1000)
		if second < 0 || second >= secondCount {
			continue
		}
		delay := sample.delayMS()
		crowdedOut := delay != rides.NoService && overlapsDownload(sample.TMS, sample.TMS+*sample.Probe.RTTMS, downloads)
		// Probes overlap, so two can start in the same second: a success wins, and a clean success
		// wins over one that a download crowded out.
		if hasProbe[second] && (delay == rides.NoService || (crowdedOut && !isCrowdedOut[second] && delays[second] != rides.NoService)) {
			continue
		}
		delays[second], hasProbe[second], isCrowdedOut[second] = delay, true, crowdedOut
	}

	isClean := func(second int) bool {
		return hasProbe[second] && !isCrowdedOut[second] && delays[second] != rides.NoService
	}
	lastClean := rides.NoService // None yet.
	for second := range delays {
		if isClean(second) {
			lastClean = delays[second]
		} else if isCrowdedOut[second] && lastClean != rides.NoService {
			delays[second], isCrowdedOut[second] = lastClean, false
		}
	}
	nextClean := rides.NoService // Only crowded-out seconds before the first clean one are left.
	for second := secondCount - 1; second >= 0; second-- {
		if isClean(second) {
			nextClean = delays[second]
		} else if isCrowdedOut[second] && nextClean != rides.NoService {
			delays[second] = nextClean
		}
	}

	firstProbed := slices.Index(hasProbe, true)
	if firstProbed < 0 {
		for second := range delays {
			delays[second] = rides.NoService
		}
		return delays
	}
	for second := range delays {
		switch {
		case second < firstProbed:
			delays[second] = delays[firstProbed]
		case !hasProbe[second]:
			delays[second] = delays[second-1]
		}
	}
	return delays
}

// measuredDownloadKbps returns the download limit in each second, in kbit/s. A measured speed
// holds from its probe to the next, for at most one probe interval: a weak link changes quickly.
// 0 is no limit: before the first probe, and after a probe that finished (faster than it can
// tell) or measured nothing.
func measuredDownloadKbps(probes []DownloadProbe, intervalMS int64, secondCount int) []int {
	speeds := make([]int, secondCount)
	sorted := slices.SortedFunc(slices.Values(probes), func(a, b DownloadProbe) int { return cmp.Compare(a.TMS, b.TMS) })
	for index, probe := range sorted {
		speed, isMeasured := probe.KilobitsPerSecond()
		if !isMeasured {
			continue
		}
		endMS := probe.TMS + intervalMS
		if index+1 < len(sorted) {
			endMS = min(endMS, sorted[index+1].TMS)
		}
		for second := max(0, int(probe.TMS/1000)); second < min(secondCount, int(endMS/1000)); second++ {
			speeds[second] = max(1, int(speed)) // A measured 0 kbit/s must not read as "no limit".
		}
	}
	return speeds
}

// measuredUDPLoss returns the share of UDP requests lost in each second, in percent, from the
// STUN burst that started in it. A second without a burst, or whose burst a download crowded
// out, keeps the value before it; seconds before the first burst have no loss.
func measuredUDPLoss(probes []UDPProbe, downloads []TimeSpan, secondCount int) []int {
	loss := make([]int, secondCount)
	hasBurst := make([]bool, secondCount)
	for _, probe := range probes {
		second := int(probe.TMS / 1000)
		if second < 0 || second >= secondCount || len(probe.RTTMS) == 0 || overlapsDownload(probe.TMS, udpBurstEndMS(probe), downloads) {
			continue
		}
		lostCount := 0
		for _, roundTripMS := range probe.RTTMS {
			if roundTripMS == nil {
				lostCount++
			}
		}
		loss[second], hasBurst[second] = lostCount*100/len(probe.RTTMS), true
	}
	for second := 1; second < secondCount; second++ {
		if !hasBurst[second] {
			loss[second] = loss[second-1]
		}
	}
	return loss
}

// delayMS is what the probe measured: half a round trip, the delay in each direction. The proxy
// adds it once each way, so one round trip adds the full round trip.
func (sample Sample) delayMS() int {
	if !sample.Probe.OK || sample.Probe.RTTMS == nil {
		return rides.NoService
	}
	roundTripMS := *sample.Probe.RTTMS
	if isReused := sample.Probe.ReusedConnection; isReused == nil || !*isReused {
		roundTripMS /= roundTripsPerNewConnection
	}
	return int(roundTripMS / 2)
}
