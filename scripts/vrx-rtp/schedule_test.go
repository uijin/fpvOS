package main

import (
	"bufio"
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const msec = time.Millisecond

// Timing from a flight recording, kept without its video: 44 pictures from a
// keyframe that was sent on arrival, so a schedule can start there.
func flightCase(t *testing.T) []arrival {
	t.Helper()
	f, err := os.Open("testdata/flight-720p60-100s.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var a []arrival
	for lines := bufio.NewScanner(f); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "#") {
			continue
		}
		var v [3]int64
		for i, field := range strings.Fields(lines.Text()) {
			if v[i], err = strconv.ParseInt(field, 10, 64); err != nil {
				t.Fatal(err)
			}
		}
		a = append(a, arrival{time.Duration(v[0]) * time.Microsecond, time.Duration(v[1]) * time.Microsecond, v[2] == 1})
	}
	if len(a) != 44 || !a[0].key {
		t.Fatalf("fixture has %d pictures", len(a))
	}
	return a
}

// A sample of single-slice pictures at the given arrival gaps.
func timedSample(t *testing.T, gaps []int64) []byte {
	t.Helper()
	var sample bytes.Buffer
	sample.WriteString(magic)
	var at int64
	for i, gap := range gaps {
		at += gap
		nal := delta
		if i == 0 {
			nal = irap
		}
		if err := recordChunk(&sample, at, radioPacket(uint16(i+1), 0x40, nal)); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordChunk(&sample, at, nil); err != nil {
		t.Fatal(err)
	}
	return sample.Bytes()
}

// The plan must be the schedule the sender really follows, or the comparison
// says nothing about it.
func TestPlanPacedMatchesReplay(t *testing.T) {
	gaps := []int64{5000}
	seed := uint32(7)
	for i := 0; i < 400; i++ {
		seed = seed*1664525 + 1013904223
		gaps = append(gaps, []int64{0, 0, 3000, 9000, 16000, 16667, 17000, 21000, 33000, 70000}[seed>>16%10])
	}
	sample := timedSample(t, gaps)
	rec, err := loadArrivals(bytes.NewReader(sample))
	if err != nil || len(rec.pictures) != len(gaps) || len(rec.reads) != len(gaps) {
		t.Fatalf("pictures=%d reads=%d: %v", len(rec.pictures), len(rec.reads), err)
	}
	for _, fps := range []int{60, 100} {
		for _, limit := range []time.Duration{0, 20 * msec, 30 * msec, 45 * msec} {
			var got packets
			start := time.Unix(100, 0)
			now := start
			buf := &pictureBuffer{limit: limit}
			output := &replayOutput{out: &got, fps: fps, buffer: buf,
				now: func() time.Time { return now }, sleep: func(d time.Duration) { now = now.Add(d) }}
			s := sender(false, &got)
			s.rtp.out, s.rtp.fps = output, uint64(fps)
			if err := replay(bytes.NewReader(sample), s, output); err != nil {
				t.Fatal(err)
			}
			due := planPaced(rec.pictures, fps, limit)
			if len(buf.actual) != len(due) || output.resets != 0 {
				t.Fatalf("replay sent %d of %d pictures, %d resets", len(buf.actual), len(due), output.resets)
			}
			for i, p := range rec.pictures {
				if hold := (due[i] - p.at).Microseconds(); hold != buf.actual[i] || hold != buf.planned[i] {
					t.Fatalf("%d fps, limit %v, picture %d: plan holds %d us, replay %d", fps, limit, i, hold, buf.actual[i])
				}
			}
		}
	}
}

func TestFlightCaseShortInterval(t *testing.T) {
	a := flightCase(t)
	const limit = 30 * msec
	paced, spread := planPaced(a, 60, limit), planSpread(a, 60, limit)

	// Pictures 3 and 4 were completed by one read, 22.041 ms after the
	// keyframe. Picture 3 had waited 27.959 ms, so picture 4 reached its
	// limit 2.041 ms later.
	if a[3].at != a[4].at || paced[3]-a[3].at != 27959*time.Microsecond || paced[4]-paced[3] != 2041*time.Microsecond {
		t.Fatalf("paced: hold %v then interval %v", paced[3]-a[3].at, paced[4]-paced[3])
	}
	p, s := measure(a, paced), measure(a, spread)
	if p.under10 != 2 || p.shortest != 2041*time.Microsecond {
		t.Fatalf("paced: %d intervals under 10 ms, shortest %v", p.under10, p.shortest)
	}
	// The candidate gives the two pictures the time left before the limit.
	if s.under10 != 0 || s.shortest < 10*msec || s.over30 != p.over30 || s.longest-p.longest > time.Microsecond {
		t.Fatalf("spread: %+v, paced: %+v", s, p)
	}
	for i := range a {
		for name, due := range map[string][]time.Duration{"paced": paced, "spread": spread} {
			if hold := due[i] - a[i].at; hold < 0 || hold > limit || (i > 0 && due[i] < due[i-1]) {
				t.Fatalf("%s picture %d: hold %v", name, i, hold)
			}
		}
	}
}

// A live sender cannot know about a picture that has yet to arrive.
func TestPlansAreCausal(t *testing.T) {
	a := flightCase(t)
	for name, plan := range map[string]func([]arrival) []time.Duration{
		"paced":  func(a []arrival) []time.Duration { return planPaced(a, 60, 30*msec) },
		"spread": func(a []arrival) []time.Duration { return planSpread(a, 60, 30*msec) },
		"camera": func(a []arrival) []time.Duration { return planCamera(a, 30*msec, 14*msec) },
	} {
		due := plan(a)
		for i := range a {
			known := i + 1
			for known < len(a) && a[known].at <= due[i] {
				known++
			}
			if got := plan(a[:known])[i]; got != due[i] {
				t.Fatalf("%s: picture %d moves from %v to %v with pictures that arrive later", name, i, got, due[i])
			}
		}
	}
	// The reference is not: it would send the second of two pictures spaced
	// 40 ms apart before it arrived.
	b := []arrival{{at: 0}, {at: 40 * msec, capture: 16658 * time.Microsecond}}
	if m := measure(b, planFixed(b, 60)); m.early != 1 {
		t.Fatalf("fixed: %+v", m)
	}
}

func TestPlanCamera(t *testing.T) {
	const period = 16658 * time.Microsecond
	const delay, gap = 30 * msec, 14 * msec
	var a []arrival
	late := map[int]time.Duration{0: 9 * msec, 40: 50 * msec, 41: 36 * msec, 42: 20 * msec}
	for i := 0; i < 1300; i++ {
		capture := time.Duration(i) * period
		jitter := time.Duration(i%7) * msec // 0 to 6 ms, the fastest every seventh picture
		if d, ok := late[i]; ok {
			jitter = d
		}
		if i >= 700 {
			jitter += 12 * msec // the link became slower for good
		}
		a = append(a, arrival{200*msec + capture + jitter, capture, i%25 == 0})
	}
	for i := 1; i < len(a); i++ {
		a[i].at = maxDuration(a[i].at, a[i-1].at)
	}
	due := planCamera(a, delay, gap)
	for i := range a {
		if due[i] < a[i].at || (i > 0 && due[i]-due[i-1] < gap) {
			t.Fatalf("picture %d sent before it arrived or inside the gap", i)
		}
	}
	// On time: the camera's cadence, a fixed delay after the fastest arrival.
	for i := 8; i < 40; i++ {
		if due[i]-due[i-1] != period || due[i] != 200*msec+a[i].capture+delay {
			t.Fatalf("picture %d: interval %v", i, due[i]-due[i-1])
		}
	}
	// Late: at once. Backlog: gap apart, then the camera clock again.
	if due[40] != a[40].at || due[41]-due[40] != gap || due[42]-due[41] != gap {
		t.Fatalf("late pictures: %v %v %v", due[40]-a[40].at, due[41]-due[40], due[42]-due[41])
	}
	if i := 60; due[i] != 200*msec+a[i].capture+delay {
		t.Fatal("did not return to the camera clock")
	}
	// Resync: 12 ms more latency eats into the delay at first, and is
	// absorbed once the faster arrivals are two windows old.
	if i := 720; due[i] != 200*msec+a[i].capture+delay {
		t.Fatal("followed a slower link at once")
	}
	if i := len(a) - 1; due[i] != 212*msec+a[i].capture+delay {
		t.Fatalf("offset did not follow the slower link: %v", due[i]-a[i].capture-delay)
	}
}

func TestCameraPeriodIgnoresSkippedPictures(t *testing.T) {
	const period = 16658 * time.Microsecond
	var a []arrival
	for i := 0; i < 200; i++ {
		capture := time.Duration(i) * period
		if i >= 100 {
			capture += 13 * period // a radio gap, then on from the next keyframe
		}
		a = append(a, arrival{at: capture, capture: capture})
	}
	if got := cameraPeriod(a); got != period {
		t.Fatalf("period %v", got)
	}
	var out bytes.Buffer
	if err := reportTiming(&out, recording{pictures: a}, 60, 30*msec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "camera period 16.658 ms") || !strings.Contains(out.String(), "about 13 pictures") {
		t.Fatalf("report:\n%s", out.String())
	}
}

func TestCameraClockWraps(t *testing.T) {
	var c cameraClock
	if c.since(0xfffffff0) != 0 || c.since(0xfffffff0+10) != 10*time.Microsecond {
		t.Fatal("bad start")
	}
	if got := c.since(5); got != 21*time.Microsecond {
		t.Fatalf("across the wrap: %v", got)
	}
	if got := c.since(16663); got != 16679*time.Microsecond {
		t.Fatalf("after the wrap: %v", got)
	}
}

func TestRefreshSlips(t *testing.T) {
	period := time.Second / 60
	var due []time.Duration
	for i := 0; i < 600; i++ {
		due = append(due, time.Duration(i)*period)
	}
	if r, d := refreshSlips(due, 60); r != 0 || d != 0 {
		t.Fatalf("steady 60 fps on 60 Hz: %v repeats, %v drops", r, d)
	}
	// One picture a period late: a refresh repeats the old one, then two
	// pictures compete for the next, on any display.
	due[300] += period
	if r, d := refreshSlips(due, 60); r != 1 || d != 1 {
		t.Fatalf("one late picture: %v repeats, %v drops", r, d)
	}
	if _, d := refreshSlips(due, 120); d != 1 {
		t.Fatalf("two pictures sent together on 120 Hz: %v drops", d)
	}
}

func TestTimingReport(t *testing.T) {
	gaps := []int64{1000}
	for i := 0; i < 99; i++ {
		gaps = append(gaps, int64(16667+(i%3-1)*6000))
	}
	rec, err := loadArrivals(bytes.NewReader(timedSample(t, gaps)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := reportTiming(&out, rec, 60, 30*msec); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Recording: 100 pictures", "camera period 16.667 ms", "Reads: 100,",
		"keyframes           n=1 ", "1 after a keyframe  n=1 ", "the rest            n=97 ",
		"as recorded", "fixed", "paced 30 ms", "spread 30 ms", "camera 30 ms", "paced 45 ms"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "paced 30 ms") != 1 {
		t.Fatal("the chosen limit is listed twice")
	}
	if err := reportTiming(&out, recording{}, 60, 0); err == nil {
		t.Fatal("empty recording accepted")
	}
	if _, err := loadArrivals(strings.NewReader("not a recording")); err == nil {
		t.Fatal("bad recording accepted")
	}
}
