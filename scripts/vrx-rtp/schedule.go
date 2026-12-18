package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Offline comparison of whole-picture send schedules on a recording.
//
// Every plan is causal: the send time of a picture depends only on pictures
// that had arrived by then, so the same rule could run on the VRX. planFixed
// is the exception and exists only as the replay reference.
//
// Times are offsets from the start of the recording. A plan assumes an ideal
// clock: no scheduler delay, no time spent writing packets.

type arrival struct {
	at      time.Duration // the read that completed the picture returned
	capture time.Duration // camera clock, unwrapped, from the first picture
	key     bool
}

// The radio header carries the capture time as 32-bit microseconds, which
// wrap every 71.6 minutes.
type cameraClock struct {
	started     bool
	first, last uint32
	turns       int64
}

func (c *cameraClock) since(capture uint32) time.Duration {
	if !c.started {
		c.started, c.first = true, capture
	} else if capture < c.last {
		c.turns++
	}
	c.last = capture
	return time.Duration(c.turns<<32+int64(capture)-int64(c.first)) * time.Microsecond
}

type recording struct {
	pictures []arrival
	reads    []time.Duration // every non-empty read, for the polling interval
	sent     []time.Duration // from a timing log: when the sender had written each picture
}

// loadArrivals parses a recording as frame mode would forward it and keeps
// the timing of each picture sent. No packet leaves the process.
func loadArrivals(r io.Reader) (recording, error) {
	var rec recording
	rtp, err := newSender(io.Discard, 60)
	if err != nil {
		return rec, err
	}
	var now time.Duration
	var clock cameraClock
	s := &stream{rtp: rtp}
	s.onSent = func(p *picture) {
		rec.pictures = append(rec.pictures, arrival{now, clock.since(p.header.capture), p.kind >= 16 && p.kind <= 21})
	}
	buf := make([]byte, chunkSize)
	// A timing log's first line is longer than a recording's: read that
	// much, and hand back what was past a recording's.
	n, _ := io.ReadFull(r, buf[:len(timingMagic)])
	if string(buf[:n]) == timingMagic {
		return readTimingLog(r)
	}
	if n < len(magic) || string(buf[:len(magic)]) != magic {
		return rec, fmt.Errorf("expected an FPVRAW1 recording or an FPVTIMING1 log")
	}
	r = io.MultiReader(strings.NewReader(string(buf[len(magic):n])), r)
	for {
		var h [12]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return rec, fmt.Errorf("incomplete sample: %w", err)
		}
		at := int64(binary.BigEndian.Uint64(h[:]))
		n := binary.BigEndian.Uint32(h[8:])
		if n > chunkSize || at < now.Microseconds() || at > 300000000 {
			return rec, fmt.Errorf("invalid capture record")
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return rec, fmt.Errorf("short capture chunk: %w", err)
		}
		now = time.Duration(at) * time.Microsecond
		if n > 0 {
			rec.reads = append(rec.reads, now)
		}
		if err := s.feed(buf[:n], at, n == 0); err != nil {
			return rec, err
		}
		if n == 0 {
			return rec, nil
		}
	}
}

// planFixed sends one picture per period from the first arrival. It reads
// ahead: a picture can be scheduled before it arrived. Replay only.
func planFixed(a []arrival, fps int) []time.Duration {
	due := make([]time.Duration, len(a))
	for i := range a {
		due[i] = a[0].at + time.Duration(i)*time.Second/time.Duration(fps)
	}
	return due
}

// planPaced is the rule in replayOutput.waitForPicture with a pictureBuffer:
// one period after the previous deadline, kept within [arrival, arrival+limit].
// A deadline moved by either bound restarts the period count there.
func planPaced(a []arrival, fps int, limit time.Duration) []time.Duration {
	due := make([]time.Duration, len(a))
	var origin time.Duration
	var frame int64
	for i, p := range a {
		if i == 0 {
			origin = p.at
		}
		d := origin + time.Duration(frame)*time.Second/time.Duration(fps)
		if bounded := clamp(d, p.at, p.at+limit); bounded != d {
			d, origin, frame = bounded, bounded, 0
		}
		due[i] = d
		frame++
	}
	return due
}

// planSpread is the candidate from the 2026-12-16 handoff. While a picture
// waits, each later picture that arrives shrinks the wait so that all of them
// fit, evenly spaced, before the newest one reaches its limit.
func planSpread(a []arrival, fps int, limit time.Duration) []time.Duration {
	period := time.Second / time.Duration(fps)
	due := make([]time.Duration, len(a))
	var prev time.Duration
	for i, p := range a {
		if i == 0 {
			due[0], prev = p.at, p.at
			continue
		}
		now := maxDuration(prev, p.at)
		d := maxDuration(now, minDuration(prev+period, p.at+limit))
		for j := i + 1; j < len(a) && a[j].at <= d; j++ {
			now = maxDuration(now, a[j].at)
			slot := (a[j].at + limit - prev) / time.Duration(j-i+1)
			d = maxDuration(now, minDuration(d, prev+slot))
		}
		due[i], prev = d, d
	}
	return due
}

// cameraWindow is how long a fast arrival keeps defining the clock offset.
const cameraWindow = 5 * time.Second

// planCamera plays pictures on the camera's own clock, a fixed delay after
// the fastest arrival seen in the last one to two windows:
//
//	on time  sent at offset + capture + delay
//	late     arrived after that time: sent at once
//	backlog  pictures behind a late one keep at least gap between them, and
//	         return to the camera clock once it is ahead again
//	resync   the offset follows the fastest recent arrival, so a slow drift
//	         between the two clocks or a lasting change in latency moves the
//	         schedule within two windows
func planCamera(a []arrival, delay, gap time.Duration) []time.Duration {
	due := make([]time.Duration, len(a))
	var older, newer, started, prev time.Duration
	haveOlder := false
	for i, p := range a {
		offset := p.at - p.capture
		if i == 0 || p.at-started >= cameraWindow {
			if i > 0 {
				older, haveOlder = newer, true
			}
			newer, started = offset, p.at
		} else if offset < newer {
			newer = offset
		}
		fastest := newer
		if haveOlder && older < fastest {
			fastest = older
		}
		d := maxDuration(p.at, fastest+p.capture+delay)
		if i > 0 {
			d = maxDuration(d, prev+gap)
		}
		due[i], prev = d, d
	}
	return due
}

func clamp(d, low, high time.Duration) time.Duration {
	return minDuration(maxDuration(d, low), high)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// timing describes one plan. Intervals are between consecutive send times.
type timing struct {
	pictures            int
	hold, holdMax       time.Duration // send time after arrival
	delay, delayMax     time.Duration // send time after the fastest path, on the camera clock
	shortest, longest   time.Duration
	under10, over30     int
	off1, off4, off8    int     // intervals this many ms away from the camera period
	repeats60, drops120 float64 // display refreshes without a new picture; pictures sharing a refresh
	early               int     // sent before arrival: not possible live
}

// The median step between camera stamps. A session that skipped pictures
// (a radio gap, a restart on the next keyframe) has longer steps there, and
// the mean would read as a slower camera.
func cameraPeriod(a []arrival) time.Duration {
	if len(a) < 2 {
		return 0
	}
	steps := make([]time.Duration, 0, len(a)-1)
	for i := 1; i < len(a); i++ {
		steps = append(steps, a[i].capture-a[i-1].capture)
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i] < steps[j] })
	return steps[len(steps)/2]
}

func fastestOffset(a []arrival) time.Duration {
	fastest := a[0].at - a[0].capture
	for _, p := range a {
		if d := p.at - p.capture; d < fastest {
			fastest = d
		}
	}
	return fastest
}

func measure(a []arrival, due []time.Duration) timing {
	t := timing{pictures: len(a)}
	if len(a) < 2 {
		return t
	}
	period, fastest := cameraPeriod(a), fastestOffset(a)
	t.shortest = due[1] - due[0]
	var hold, delay time.Duration
	for i, p := range a {
		h, d := due[i]-p.at, due[i]-p.capture-fastest
		hold, delay = hold+h, delay+d
		t.holdMax, t.delayMax = maxDuration(t.holdMax, h), maxDuration(t.delayMax, d)
		if h < 0 {
			t.early++
		}
		if i == 0 {
			continue
		}
		gap := due[i] - due[i-1]
		t.shortest, t.longest = minDuration(t.shortest, gap), maxDuration(t.longest, gap)
		if gap < 10*time.Millisecond {
			t.under10++
		}
		if gap > 30*time.Millisecond {
			t.over30++
		}
		off := gap - period
		if off < 0 {
			off = -off
		}
		if off > time.Millisecond {
			t.off1++
		}
		if off > 4*time.Millisecond {
			t.off4++
		}
		if off > 8*time.Millisecond {
			t.off8++
		}
	}
	t.hold, t.delay = hold/time.Duration(len(a)), delay/time.Duration(len(a))
	t.repeats60, _ = refreshSlips(due, 60)
	_, t.drops120 = refreshSlips(due, 120)
	return t
}

// refreshSlips shows each picture at the first display refresh after it was
// sent and counts refreshes left without a new picture and pictures that
// share a refresh with a later one. The display's phase is unknown, so this
// is the mean over eight phases. A camera slightly faster or slower than the
// display slips at a steady rate even on a perfect schedule.
func refreshSlips(due []time.Duration, hz int) (repeats, drops float64) {
	const phases = 8
	period := time.Second / time.Duration(hz)
	for phase := 0; phase < phases; phase++ {
		shift := period * time.Duration(phase) / phases
		used, first, last := 0, int64(0), int64(0)
		for i, d := range due {
			slot := int64((d - due[0] + shift) / period)
			if i == 0 {
				first, last, used = slot, slot, 1
			} else if slot != last {
				last = slot
				used++
			}
		}
		repeats += float64(last - first + 1 - int64(used))
		drops += float64(len(due) - used)
	}
	return repeats / phases, drops / phases
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func percentile(sorted []time.Duration, p int) time.Duration {
	return sorted[(len(sorted)-1)*p/100]
}

// reportTiming compares the schedules on one recording at the given limit.
func reportTiming(w io.Writer, rec recording, fps int, limit time.Duration) error {
	a := rec.pictures
	if len(a) < 2 {
		return fmt.Errorf("no complete random access picture after synchronization")
	}
	period := cameraPeriod(a)
	fmt.Fprintf(w, "Recording: %d pictures in %.1f s, camera period %.3f ms (%.2f fps)\n",
		len(a), (a[len(a)-1].at - a[0].at).Seconds(), ms(period), float64(time.Second)/float64(period))
	// Pictures the camera made that are not here: lost on the radio, or
	// passed over while waiting for a keyframe after a loss.
	if missing := int((a[len(a)-1].capture-a[0].capture+period/2)/period) + 1 - len(a); missing > 0 {
		fmt.Fprintf(w, "Not forwarded: about %d pictures, by the camera stamps\n", missing)
	}

	// How often the capture pipe delivered data bounds how precisely any
	// arrival time is known: a picture waits for the next read.
	var gaps []time.Duration
	for i := 1; i < len(rec.reads); i++ {
		gaps = append(gaps, rec.reads[i]-rec.reads[i-1])
	}
	if len(gaps) > 0 {
		sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
		fmt.Fprintf(w, "Reads: %d, interval ms p50=%.2f p95=%.2f max=%.2f\n", len(rec.reads),
			ms(percentile(gaps, 50)), ms(percentile(gaps, 95)), ms(percentile(gaps, 100)))
	}

	// A keyframe is several times the size of the pictures between them and
	// takes longer to cross the link. The pictures queued behind it are late too.
	fastest := fastestOffset(a)
	groups := []struct {
		name string
		late []time.Duration
	}{{"all pictures", nil}, {"keyframes", nil}, {"1 after a keyframe", nil}, {"2 after a keyframe", nil}, {"the rest", nil}}
	sinceKey := 3
	for _, p := range a {
		late := p.at - p.capture - fastest
		if p.key {
			sinceKey = 0
		} else if sinceKey < 3 {
			sinceKey++
		}
		groups[0].late = append(groups[0].late, late)
		groups[1+sinceKey].late = append(groups[1+sinceKey].late, late)
	}
	fmt.Fprintln(w, "Arrival after the fastest path, ms:")
	for _, group := range groups {
		late := group.late
		if len(late) == 0 {
			continue
		}
		sort.Slice(late, func(i, j int) bool { return late[i] < late[j] })
		fmt.Fprintf(w, "  %-19s n=%-5d p50=%.2f p90=%.2f p99=%.2f max=%.2f\n",
			group.name, len(late), ms(percentile(late, 50)), ms(percentile(late, 90)),
			ms(percentile(late, 99)), ms(percentile(late, 100)))
	}

	fmt.Fprintf(w, "\n%-18s %9s %9s %9s %9s %9s %5s %5s %6s %6s %6s %8s %8s\n", "schedule", "hold", "hold max",
		"delay", "shortest", "longest", "<10", ">30", "off>1", "off>4", "off>8", "60Hz rep", "120Hz dr")
	row := func(name string, due []time.Duration) {
		t := measure(a, due)
		note := ""
		if t.early > 0 {
			note = fmt.Sprintf("  %d sent before arrival", t.early)
		}
		fmt.Fprintf(w, "%-18s %9.2f %9.2f %9.2f %9.2f %9.2f %5d %5d %6d %6d %6d %8.1f %8.1f%s\n", name,
			ms(t.hold), ms(t.holdMax), ms(t.delay), ms(t.shortest), ms(t.longest), t.under10, t.over30,
			t.off1, t.off4, t.off8, t.repeats60, t.drops120, note)
	}
	recorded := make([]time.Duration, len(a))
	for i, p := range a {
		recorded[i] = p.at
	}
	row("as recorded", recorded)
	if len(rec.sent) == len(a) {
		// What the sender did in that session, with its real clock and writes.
		row("as sent", rec.sent)
	}
	row("fixed", planFixed(a, fps))
	limits := []time.Duration{limit}
	for _, extra := range []time.Duration{20, 25, 30, 35, 40, 45} {
		if extra*time.Millisecond != limit {
			limits = append(limits, extra*time.Millisecond)
		}
	}
	sort.Slice(limits[1:], func(i, j int) bool { return limits[1+i] < limits[1+j] })
	for i, l := range limits {
		row(fmt.Sprintf("paced %d ms", l.Milliseconds()), planPaced(a, fps, l))
		if i == 0 {
			row(fmt.Sprintf("spread %d ms", l.Milliseconds()), planSpread(a, fps, l))
			row(fmt.Sprintf("camera %d ms", l.Milliseconds()), planCamera(a, l, 0))
			row(fmt.Sprintf("camera %d ms gap", l.Milliseconds()), planCamera(a, l, period*5/6))
			fmt.Fprintln(w)
		}
	}
	fmt.Fprintln(w, "\nTimes in ms. hold: sent after arrival. delay: sent after the fastest path seen, on the camera clock.")
	fmt.Fprintln(w, "off>N: intervals more than N ms from the camera period. 60Hz rep: refreshes with no new picture.")
	fmt.Fprintln(w, "120Hz dr: pictures that share a refresh. Ideal clock: no scheduler, packet or decoder time.")
	return nil
}
