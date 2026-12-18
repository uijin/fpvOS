package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A packet writer on a clock the test controls.
type stamped struct {
	clock   func() time.Time
	start   time.Time
	markers []time.Duration
	stall   func(n int) // optional, called before the nth packet is taken
	refuse  func(n int) bool
	packets int
}

func (w *stamped) Write(b []byte) (int, error) {
	if w.stall != nil {
		w.stall(w.packets)
	}
	w.packets++
	if w.refuse != nil && w.refuse(w.packets-1) {
		return 0, &os.SyscallError{Syscall: "write", Err: syscall.ECONNREFUSED}
	}
	if b[1]&0x80 != 0 {
		w.markers = append(w.markers, w.clock().Sub(w.start))
	}
	return len(b), nil
}

// The flight case as a recording: one single-slice picture per arrival,
// pictures that arrived together in one read.
func flightSample(t *testing.T) []byte {
	t.Helper()
	var sample bytes.Buffer
	sample.WriteString(magic)
	a := flightCase(t)
	for i := 0; i < len(a); {
		var read []byte
		at := a[i].at
		for ; i < len(a) && a[i].at == at; i++ {
			nal := delta
			if a[i].key {
				nal = irap
			}
			read = append(read, radioPacket(uint16(i+1), 0x40, nal)...)
		}
		if err := recordChunk(&sample, at.Microseconds(), read); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordChunk(&sample, a[len(a)-1].at.Microseconds(), nil); err != nil {
		t.Fatal(err)
	}
	return sample.Bytes()
}

func spreadReplay(t *testing.T, sample []byte, fps int, limit time.Duration, log *timingLog, stall func(int)) (*stamped, *stream, *spreadSender) {
	t.Helper()
	start := time.Unix(100, 0)
	now := start
	clock := func() time.Time { return now }
	sleep := func(d time.Duration) { now = now.Add(d) }
	out := &stamped{clock: clock, start: start}
	if stall != nil {
		out.stall = func(n int) { stall(n); now = now.Add(stallFor(n)) }
	}
	q := &spreadSender{period: time.Second / time.Duration(fps), limit: limit, log: log,
		out: &replayOutput{out: out, now: clock, sleep: sleep, buffer: &pictureBuffer{limit: limit}}}
	s := sender(false, nil)
	s.rtp.out, s.rtp.fps = q, uint64(fps)
	s.onRate = func(int) {}
	if log != nil {
		s.onSent = q.note
	}
	src, err := newReplaySource(bytes.NewReader(sample), clock, sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := sendSpread(context.Background(), src, s, q, true, "Replay"); err != nil {
		t.Fatal(err)
	}
	return out, s, q
}

var stallAt = -1
var stallLength = 200 * time.Millisecond

func stallFor(n int) time.Duration {
	if n == stallAt {
		return stallLength
	}
	return 0
}

// The sender must follow the schedule the comparison was made with.
func TestSpreadReplayMatchesPlan(t *testing.T) {
	sample := flightSample(t)
	rec, err := loadArrivals(bytes.NewReader(sample))
	if err != nil || len(rec.pictures) != 44 {
		t.Fatalf("%d pictures: %v", len(rec.pictures), err)
	}
	for _, fps := range []int{60, 100} {
		for _, limit := range []time.Duration{0, 20 * msec, 30 * msec, 35 * msec, 45 * msec} {
			out, s, q := spreadReplay(t, sample, fps, limit, nil, nil)
			due := planSpread(rec.pictures, fps, limit)
			if s.sent != len(due) || len(out.markers) != len(due) || q.out.resets != 0 || len(q.queue) != 0 {
				t.Fatalf("%d fps, %v: sent %d of %d, %d resets", fps, limit, len(out.markers), len(due), q.out.resets)
			}
			for i := range due {
				if out.markers[i] != due[i] {
					t.Fatalf("%d fps, %v, picture %d: sent at %v, plan %v", fps, limit, i, out.markers[i], due[i])
				}
				if hold := (due[i] - rec.pictures[i].at).Microseconds(); q.out.buffer != nil && hold < 0 {
					t.Fatalf("picture %d sent before it arrived", i)
				}
			}
		}
	}
	// What the mode is for: at 30 ms the paced rule sends pictures 3 and 4
	// of this case 2.041 ms apart.
	out, _, _ := spreadReplay(t, sample, 60, 30*msec, nil, nil)
	for i := 1; i < len(out.markers); i++ {
		if gap := out.markers[i] - out.markers[i-1]; gap < 10*msec {
			t.Fatalf("pictures %d and %d sent %v apart", i-1, i, gap)
		}
	}
}

func TestSpreadTimingLog(t *testing.T) {
	var written bytes.Buffer
	log := &timingLog{out: &written}
	out, _, _ := spreadReplay(t, flightSample(t), 60, 30*msec, log, nil)
	if err := log.flush(); err != nil {
		t.Fatal(err)
	}
	rec, err := loadArrivals(strings.NewReader(written.String()))
	if err != nil || len(rec.sent) != len(out.markers) {
		t.Fatalf("%d rows for %d pictures: %v", len(rec.sent), len(out.markers), err)
	}
	a := flightCase(t)
	for i, sent := range rec.sent {
		// Logged when sent, not when queued, against its own arrival.
		if sent != out.markers[i].Truncate(time.Microsecond) || rec.pictures[i].at != a[i].at || rec.pictures[i].key != a[i].key {
			t.Fatalf("row %d: arrival %v sent %v, want %v and %v", i, rec.pictures[i].at, sent, a[i].at, out.markers[i])
		}
	}
}

// A writer that blocks for 200 ms on picture 6 leaves what arrived meanwhile
// too old to show. It is dropped, and sending resumes at the next keyframe,
// picture 25, not with a burst.
func TestSpreadDropsStalePictures(t *testing.T) {
	stallAt = 6
	defer func() { stallAt = -1 }()
	out, s, q := spreadReplay(t, flightSample(t), 60, 30*msec, nil, func(int) {})
	a := flightCase(t)
	const nextKey = 25
	if !a[nextKey].key || a[nextKey].at < a[6].at+230*msec {
		t.Fatal("the fixture's second keyframe is not after the stall")
	}
	want := 7 + len(a) - nextKey
	if len(out.markers) != want || s.sent >= len(a) || len(q.queue) != 0 {
		t.Fatalf("sent %d pictures, want %d (7 before the stall, then from picture %d)", len(out.markers), want, nextKey)
	}
	// Dropping them rebuilt the stream's state: the camera's rate is kept.
	if s.fps != 60 || s.onRate == nil {
		t.Fatalf("after the stall: %d fps, followed %v", s.fps, s.onRate != nil)
	}
	for i := 8; i < len(out.markers); i++ {
		if gap := out.markers[i] - out.markers[i-1]; gap < 10*msec {
			t.Fatalf("burst after the stall: %v", gap)
		}
	}
}

// QGroundControl reopens its port as video starts: the write after the first
// picture is refused. The session goes on from the next keyframe. A port
// that stays closed ends it.
func TestSpreadSurvivesAClosedPort(t *testing.T) {
	sample := flightSample(t)
	run := func(refuse func(int) bool) (*stamped, *stream, error) {
		start := time.Unix(100, 0)
		now := start
		clock := func() time.Time { return now }
		sleep := func(d time.Duration) { now = now.Add(d) }
		out := &stamped{clock: clock, start: start, refuse: refuse}
		q := &spreadSender{period: time.Second / 60, limit: 30 * msec,
			out: &replayOutput{out: out, now: clock, sleep: sleep, buffer: &pictureBuffer{limit: 30 * msec}}}
		s := sender(false, nil)
		s.rtp.out = q
		src, err := newReplaySource(bytes.NewReader(sample), clock, sleep)
		if err != nil {
			t.Fatal(err)
		}
		return out, s, sendSpread(context.Background(), src, s, q, true, "Replay")
	}
	// Picture 0 goes out, picture 1 is refused, 2 to 24 cannot be shown.
	out, _, err := run(func(n int) bool { return n == 1 })
	if err != nil || len(out.markers) != 1+44-25 {
		t.Fatalf("sent %d pictures: %v", len(out.markers), err)
	}
	if a := flightCase(t); out.markers[1] < a[25].at {
		t.Fatalf("resumed at %v, before the keyframe arrived at %v", out.markers[1], a[25].at)
	}
	// Still closed at the next keyframe and after: the fixture is under a
	// second long, so the session ends with nothing more sent, not an error.
	out, _, err = run(func(n int) bool { return n >= 1 })
	if err != nil || len(out.markers) != 1 {
		t.Fatalf("sent %d pictures to a closed port: %v", len(out.markers), err)
	}
	// Ten seconds of it is the viewer gone.
	q := &spreadSender{}
	refused := &os.SyscallError{Syscall: "write", Err: syscall.ECONNREFUSED}
	at := time.Unix(100, 0)
	if !q.closed(refused, at) || !q.closed(refused, at.Add(9*time.Second)) || q.closed(refused, at.Add(10*time.Second)) {
		t.Fatal("wrong patience with a closed port")
	}
	if q.closed(errors.New("link down"), at) {
		t.Fatal("another error taken for a closed port")
	}
}

// As seen on the VRX: a whole keyframe is written to the closed port before
// the refusal comes back, so every keyframe "succeeds" and the picture after
// it fails. That is one closed port, not ten, and it must still time out.
func TestSpreadClosedPortIsOneEpisode(t *testing.T) {
	clock := time.Unix(100, 0)
	q := &spreadSender{period: time.Second / 60, limit: 30 * msec, base: clock,
		out: &replayOutput{out: &packets{}, now: func() time.Time { return clock }, buffer: &pictureBuffer{}}}
	refused := &os.SyscallError{Syscall: "write", Err: syscall.ECONNREFUSED}
	picture := func() {
		q.queue = append(q.queue, spreadPicture{packets: [][]byte{{128, 224}}, ready: clock.Sub(q.base)})
		if err := q.send(clock, clock.Sub(q.base)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; ; i++ {
		picture() // the keyframe, into the closed port
		clock = clock.Add(17 * msec)
		if !q.closed(refused, clock) {
			if at := clock.Sub(q.refused); at < spreadRefused || i < 20 {
				t.Fatalf("gave up after %v and %d keyframes", at, i)
			}
			break
		}
		if q.refused != time.Unix(100, 0).Add(17*msec) {
			t.Fatalf("keyframe %d started a new episode", i)
		}
		clock = clock.Add(400 * msec)
		if i > 100 {
			t.Fatal("a port that never opens never ends the session")
		}
	}
	// Two seconds without a refusal, and it is over.
	q.refused, q.lastRefused = clock, clock
	clock = clock.Add(spreadAccepted - msec)
	picture()
	if q.refused.IsZero() {
		t.Fatal("open again too soon")
	}
	clock = clock.Add(msec)
	picture()
	if !q.refused.IsZero() {
		t.Fatal("still counted as closed")
	}
}

// The live queue, on the real clock: every picture, in order, none early.
func TestSpreadLive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := make(chan liveRead, liveQueueSize)
	var got packets
	const limit = 20 * time.Millisecond
	var written bytes.Buffer
	log := &timingLog{out: &written}
	q := &spreadSender{period: time.Second / 200, limit: limit, log: log,
		out: &replayOutput{out: &got, now: time.Now, sleep: time.Sleep, buffer: &pictureBuffer{limit: limit}}}
	s := sender(false, nil)
	s.rtp.out, s.rtp.fps = q, 200
	s.onSent = q.note
	// radioPacket stamps pictures 16.7 ms apart. Arriving faster than that,
	// they would be taken for the backlog a capture starts with.
	s.startup.done = true
	done := make(chan error, 1)
	go func() { done <- sendSpread(ctx, liveSource{reads}, s, q, false, "VRX") }()
	const pictures = 40
	for i := 0; i < pictures; i++ {
		nal := delta
		if i == 0 {
			nal = irap
		}
		reads <- liveRead{uint64(i), time.Now(), radioPacket(uint16(i+1), 0x40, nal)}
		if i%4 != 3 { // three in four arrive together
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(3 * limit)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sender did not stop")
	}
	log.flush()
	rec, err := loadArrivals(strings.NewReader(written.String()))
	if err != nil || len(got) != pictures || len(rec.sent) != pictures {
		t.Fatalf("sent %d and logged %d of %d pictures: %v", len(got), len(rec.sent), pictures, err)
	}
	for i, packet := range got {
		if packet[3] != byte(255+i) { // sender() starts at sequence 65535
			t.Fatalf("picture %d out of order", i)
		}
		// The machine running the test may be slow, never early.
		if hold := rec.sent[i] - rec.pictures[i].at; hold > limit+50*time.Millisecond {
			t.Fatalf("picture %d held %v", i, hold)
		}
	}
}

// A picture whose packets take 15 ms to write, as one did in the flight of
// 2026-12-18: the sender woke on time, so only the end of the write shows it.
// The pictures behind it have little of their limit left. They must not
// follow at once: the lateness is made up over the next few. That holds for
// a stall of up to a period, at any picture of the flight case.
func TestSpreadAfterASlowWrite(t *testing.T) {
	const limit = 35 * msec
	period := time.Second / 60
	a := flightCase(t)
	sample := flightSample(t)
	defer func() { stallAt, stallLength = -1, 200*msec }()
	// What the schedule does undisturbed, to compare each run with.
	stallAt = -1
	calm, _, _ := spreadReplay(t, sample, 60, limit, nil, func(int) {})
	for _, stallLength = range slowWrites {
		shortest := period
		for at := 2; at < len(a)-1; at++ {
			stallAt = at
			out, _, q := spreadReplay(t, sample, 60, limit, nil, func(int) {})
			if len(out.markers) != len(a) {
				t.Fatalf("%v at picture %d: %d of %d pictures sent", stallLength, at, len(out.markers), len(a))
			}
			if late := out.markers[at] - calm.markers[at]; late != stallLength {
				t.Fatalf("picture %d left %v late, the fixture means %v", at, late, stallLength)
			}
			for i := at + 1; i < len(a); i++ {
				// None so close behind another that a viewer would drop one.
				gap := out.markers[i] - out.markers[i-1]
				if gap < 10*msec {
					t.Errorf("%v at picture %d: picture %d followed after %v", stallLength, at, i, gap)
				}
				shortest = minDuration(shortest, gap)
				// Held past the limit by no more than the write took, and by
				// less each picture: within the limit again seven pictures on.
				over := out.markers[i] - a[i].at - limit
				if over > stallLength || (i >= at+7 && over > time.Microsecond) {
					t.Errorf("%v at picture %d: picture %d held %v past the limit", stallLength, at, i, over)
				}
			}
			if at < len(a)-8 && q.extra != 0 {
				t.Errorf("%v at picture %d: %v of extra limit left at the end", stallLength, at, q.extra)
			}
		}
		t.Logf("a write of %v, at each of %d pictures: the closest two behind it %v apart", stallLength, len(a)-3, shortest)
	}
}

var slowWrites = []time.Duration{9 * msec, 12 * msec, 15 * msec, 16 * msec}
