package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// The live session of TestLivePacesCompletePictures, with its timing kept.
func TestTimingLogOfALiveSession(t *testing.T) {
	start := time.Unix(100, 0)
	clock := &markerClock{start: start, now: start}
	out := &replayOutput{out: clock, fps: 60, buffer: &pictureBuffer{limit: 30 * time.Millisecond},
		now: func() time.Time { return clock.now }, sleep: func(d time.Duration) { clock.now = clock.now.Add(d) }}
	s := sender(false, nil)
	s.rtp.out = out
	var written bytes.Buffer
	log := &timingLog{out: &written}
	s.onSent = func(p *picture) { log.record(p, clock.now.Sub(s.started)) }

	reads := make(chan liveRead, 5)
	reads <- liveRead{0, start, radioPacket(1, 0x40, irap)}
	reads <- liveRead{1, start.Add(10 * time.Millisecond), radioPacket(2, 0x20, irap)}
	burst := append(radioPacket(2, 0x41, bottom), radioPacket(3, 0x40, delta)...)
	burst = append(burst, radioPacket(4, 0x40, delta)...)
	reads <- liveRead{2, start.Add(65 * time.Millisecond), burst}
	// A read lost from the queue resets the parser. The log must go on.
	reads <- liveRead{4, start.Add(120 * time.Millisecond), radioPacket(6, 0x40, irap)}
	close(reads)
	if err := log.flush(); err != nil || written.String() != timingMagic {
		t.Fatalf("an empty log starts with its first line: %q", written.String())
	}
	if err := sendLive(context.Background(), reads, s, out); err != nil {
		t.Fatal(err)
	}
	if err := log.flush(); err != nil || log.flush() != nil {
		t.Fatal(err)
	}
	// arrival, camera stamp (radioPacket: id * 16667), keyframe, bytes, sent
	want := timingMagic +
		"0\t16667\t1\t4\t0\n" +
		"65000\t33334\t1\t8\t65000\n" +
		"65000\t50001\t0\t4\t81666\n" +
		"65000\t66668\t0\t4\t95000\n" +
		"120000\t100002\t1\t4\t120000\n"
	if written.String() != want {
		t.Fatalf("log:\n%s\nwant:\n%s", written.String(), want)
	}

	// Timing mode reads it back, with what the sender really did.
	rec, err := loadArrivals(strings.NewReader(written.String() + "130000\t1166"))
	if err != nil || len(rec.pictures) != 5 || len(rec.sent) != 5 || len(rec.reads) != 0 {
		t.Fatalf("%d pictures: %v", len(rec.pictures), err)
	}
	if p := rec.pictures[2]; p.at != 65*msec || p.capture != 33334*time.Microsecond || p.key || !rec.pictures[1].key {
		t.Fatalf("picture 2: %+v", p)
	}
	if rec.sent[2] != 81666*time.Microsecond {
		t.Fatalf("sent: %v", rec.sent)
	}
	var report bytes.Buffer
	if err := reportTiming(&report, rec, 60, 30*msec); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.String(), "as sent") || strings.Contains(report.String(), "Reads:") {
		t.Fatalf("report:\n%s", report.String())
	}
}

func TestTimingLogBoundsAndErrors(t *testing.T) {
	log := &timingLog{out: brokenSocket{}}
	p := &picture{last: 5, size: 9}
	for i := 0; i < timingBacklog+3; i++ {
		log.record(p, 7*time.Microsecond)
	}
	if log.held != timingBacklog || log.lost != 3 {
		t.Fatalf("held %d, lost %d", log.held, log.lost)
	}
	// A writer that fails ends the timer loop at once.
	done := make(chan struct{})
	go func() { log.every(time.Millisecond, make(chan struct{})); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("kept writing to a closed session")
	}

	for name, body := range map[string]string{
		"one picture":       "0\t1\t1\t4\t0\n",
		"missing field":     "0\t1\t1\t4\t0\n5\t2\t0\t4\n",
		"not a number":      "0\t1\t1\t4\t0\n5\tx\t0\t4\t5\n",
		"sent before here":  "0\t1\t1\t4\t0\n9\t2\t0\t4\t5\n",
		"arrival goes back": "9\t1\t1\t4\t9\n5\t2\t0\t4\t9\n",
		"stamp too large":   "0\t1\t1\t4\t0\n5\t4294967296\t0\t4\t5\n",
	} {
		if _, err := loadArrivals(strings.NewReader(timingMagic + body)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if _, err := loadArrivals(strings.NewReader("FPV")); err == nil {
		t.Fatal("short file accepted")
	}
}
