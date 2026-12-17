package main

import (
	"bytes"
	"testing"
	"time"
)

func TestFixedReplayPacesPicturesOnly(t *testing.T) {
	var input bytes.Buffer
	input.WriteString(magic)
	// A slow IDR, two pictures in one read, and a truncated last picture.
	key := append(bytes.Clone(irap), bytes.Repeat([]byte{42}, 4096)...)
	for _, r := range []struct {
		at  int64
		buf []byte
	}{
		{0, radioPacket(1, 0x40, irap)},
		{10000, radioPacket(2, 0x20, key)},
		{65000, append(radioPacket(2, 0x41, bottom), radioPacket(3, 0x40, delta)...)},
		{73000, radioPacket(4, 0x40, delta)},
		{80000, radioPacket(5, 0x20, delta)},
		{80000, nil},
	} {
		if err := recordChunk(&input, r.at, r.buf); err != nil {
			t.Fatal(err)
		}
	}
	for _, fps := range []int{60, 100} {
		var ref, got packets
		native := sender(false, &ref)
		native.rtp.fps = uint64(fps)
		if err := replay(bytes.NewReader(input.Bytes()), native, nil); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(100, 0)
		now := start
		out := &replayOutput{out: &got, fps: fps, now: func() time.Time { return now },
			sleep: func(d time.Duration) { now = now.Add(d) }}
		fixed := sender(false, &got)
		fixed.rtp.out, fixed.rtp.fps = out, uint64(fps)
		if err := replay(bytes.NewReader(input.Bytes()), fixed, out); err != nil {
			t.Fatal(err)
		}
		if fixed.sent != 4 || len(got) != len(ref) || len(got) <= 4 || len(out.intervals) != 3 {
			t.Fatalf("sent=%d packets=%d intervals=%v", fixed.sent, len(got), out.intervals)
		}
		for i, packet := range ref {
			if !bytes.Equal(packet, got[i]) {
				t.Fatalf("packet %d changed", i)
			}
		}
		if now.Sub(start) != 3*time.Second/time.Duration(fps) || out.resets != 0 {
			t.Fatalf("incorrect output clock at %d fps: %v", fps, now.Sub(start))
		}
	}
}

func TestReplayDeadlinesAndStalls(t *testing.T) {
	start := time.Unix(100, 0)
	now := start
	var dst packets
	out := &replayOutput{out: &dst, fps: 60, now: func() time.Time { return now },
		sleep: func(d time.Duration) { now = now.Add(d) }}
	for i := 0; i <= 60; i++ {
		// The first packet must wait for its deadline. The marker must
		// follow immediately, even when packetization takes some time.
		out.Write([]byte{128, 96})
		if now.Sub(start) != time.Duration(i)*time.Second/60 {
			t.Fatal("write time or rounding accumulated")
		}
		now = now.Add(time.Millisecond)
		out.Write([]byte{128, 224})
		if now.Sub(start) != time.Duration(i)*time.Second/60+time.Millisecond {
			t.Fatal("sleep inside a picture")
		}
	}
	now = now.Add(500 * time.Millisecond)
	out.Write([]byte{128, 224})
	afterStall := now
	out.Write([]byte{128, 224})
	if out.resets != 1 || now.Sub(afterStall) != time.Second/60 {
		t.Fatal("burst after stall")
	}
	out.fps = 0 // Observe native and slice marker times without changing them.
	before := now
	out.Write([]byte{128, 224})
	if now != before || out.intervals[len(out.intervals)-1] != 0 {
		t.Fatal("recorded replay was paced twice")
	}
}

func TestPacedReplayHonorsArrivalAndBudget(t *testing.T) {
	var sample bytes.Buffer
	sample.WriteString(magic)
	// The IDR spans two reads. Two subsequent pictures arrive alongside
	// its last slice. The next gap must drain any accumulated wait.
	first := append(bytes.Clone(irap), bytes.Repeat([]byte{12}, 3100)...)
	burst := radioPacket(2, 0x41, bottom)
	burst = append(burst, radioPacket(3, 0x40, delta)...)
	burst = append(burst, radioPacket(4, 0x40, delta)...)
	for _, chunk := range []struct {
		us   int64
		data []byte
	}{
		{10000, radioPacket(1, 0x40, irap)},
		{20000, radioPacket(2, 0x20, first)},
		{75000, burst},
		{80000, radioPacket(5, 0x40, delta)},
		{150000, radioPacket(6, 0x40, delta)},
		{160000, radioPacket(7, 0x40, delta)},
		{161000, nil},
	} {
		if err := recordChunk(&sample, chunk.us, chunk.data); err != nil {
			t.Fatal(err)
		}
	}
	arrivals := []int64{10000, 75000, 75000, 75000, 80000, 150000, 160000}
	for _, tc := range []struct {
		fps, limit int
		holds      []int64
	}{
		{60, 0, []int64{0, 0, 0, 0, 0, 0, 0}},
		{60, 30, []int64{0, 0, 16666, 30000, 30000, 0, 6666}},
		{100, 10, []int64{0, 0, 10000, 10000, 10000, 0, 0}},
		{100, 45, []int64{0, 0, 10000, 20000, 25000, 0, 0}},
	} {
		var got packets
		start := time.Unix(100, 0)
		now := start
		buf := &pictureBuffer{limit: time.Duration(tc.limit) * time.Millisecond}
		output := &replayOutput{out: &got, fps: tc.fps, buffer: buf,
			now: func() time.Time { return now }, sleep: func(d time.Duration) { now = now.Add(d) }}
		s := sender(false, &got)
		s.rtp.out, s.rtp.fps = output, uint64(tc.fps)
		if err := replay(bytes.NewReader(sample.Bytes()), s, output); err != nil {
			t.Fatal(err)
		}
		if s.sent != len(arrivals) || len(buf.actual) != s.sent || len(output.intervals) != s.sent-1 {
			t.Fatalf("unexpected count sent=%d holds=%v intervals=%v", s.sent, buf.actual, output.intervals)
		}
		for i, want := range tc.holds {
			if buf.actual[i] != want || buf.planned[i] != want {
				t.Fatalf("%d fps limit %d: holds %v, expected %v", tc.fps, tc.limit, buf.actual, tc.holds)
			}
		}
		if now.Sub(start).Microseconds() != arrivals[len(arrivals)-1]+tc.holds[len(tc.holds)-1] {
			t.Fatal("replay ignored arrival time or failed to send the buffered tail")
		}
	}
}
