package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
	"testing/iotest"
	"time"
)

type markerClock struct {
	start, now time.Time
	markers    []time.Duration
}

func (c *markerClock) Write(b []byte) (int, error) {
	if b[1]&0x80 != 0 {
		c.markers = append(c.markers, c.now.Sub(c.start))
	}
	return len(b), nil
}

func TestLivePacesCompletePictures(t *testing.T) {
	start := time.Unix(100, 0)
	clock := &markerClock{start: start, now: start}
	out := &replayOutput{out: clock, fps: 60, buffer: &pictureBuffer{limit: 30 * time.Millisecond},
		now: func() time.Time { return clock.now }, sleep: func(d time.Duration) { clock.now = clock.now.Add(d) }}
	s := sender(false, nil)
	s.rtp.out = out
	reads := make(chan liveRead, 3)
	reads <- liveRead{0, start, radioPacket(1, 0x40, irap)}
	reads <- liveRead{1, start.Add(10 * time.Millisecond), radioPacket(2, 0x20, irap)}
	// The late keyframe completes in the same read as two P pictures.
	burst := append(radioPacket(2, 0x41, bottom), radioPacket(3, 0x40, delta)...)
	burst = append(burst, radioPacket(4, 0x40, delta)...)
	reads <- liveRead{2, start.Add(65 * time.Millisecond), burst}
	close(reads)
	if err := sendLive(context.Background(), reads, s, out); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{0, 65 * time.Millisecond, 65*time.Millisecond + time.Second/60, 95 * time.Millisecond}
	if !reflect.DeepEqual(clock.markers, want) || s.sent != 4 || s.stats.spans[1] != 55000 {
		t.Fatalf("markers=%v, sent=%d, input spans=%v", clock.markers, s.sent, s.stats.spans)
	}
}

func TestReadLiveDropsBacklogWithoutBlocking(t *testing.T) {
	reads := make(chan liveRead, 2)
	src := iotest.OneByteReader(bytes.NewBufferString("abcdef"))
	if err := readLive(context.Background(), src, reads); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if len(reads) != 2 {
		t.Fatalf("queue length=%d", len(reads))
	}
	for i, b := range []byte("ef") {
		r := <-reads
		if r.seq != uint64(4+i) || r.ready.IsZero() || !bytes.Equal(r.data, []byte{b}) {
			t.Fatalf("bad queued read %+v", r)
		}
	}
}

func TestLiveResyncAfterGap(t *testing.T) {
	var got packets
	now := time.Unix(100, 0)
	out := &replayOutput{out: &got, fps: 60, buffer: &pictureBuffer{limit: 30 * time.Millisecond},
		now: func() time.Time { return now }, sleep: func(d time.Duration) { now = now.Add(d) }}
	s := sender(false, &got)
	s.rtp.out = out
	var rates []int
	s.onRate = func(fps int) { rates = append(rates, fps) }
	reads := make(chan liveRead, 6)
	reads <- liveRead{0, now.Add(-200 * time.Millisecond), radioPacket(0, 0x40, irap)}
	reads <- liveRead{1, now, radioPacket(1, 0x40, irap)}
	reads <- liveRead{2, now, radioPacket(2, 0x20, irap)}
	// Lost the rest of picture 2 and a header. Ignore both an orphan
	// keyframe NAL and the subsequent P picture until a complete IRAP.
	orphan := append([]byte{0, 0, 1}, irap...)
	reads <- liveRead{4, now, append(orphan, radioPacket(3, 0x40, delta)...)}
	reads <- liveRead{5, now, radioPacket(4, 0x40, irap)}
	reads <- liveRead{6, now, radioPacket(5, 0x40, delta)}
	close(reads)
	if err := sendLive(context.Background(), reads, s, out); err != nil {
		t.Fatal(err)
	}
	if s.sent != 3 || len(got) != 3 || s.stats.dropped != 1 || out.inPicture {
		t.Fatalf("sent=%d packets=%d dropped=%d", s.sent, len(got), s.stats.dropped)
	}
	// The camera's rate, said once before the gap, is still known and still
	// followed after it.
	if len(rates) != 1 || rates[0] != 60 || s.fps != 60 || s.onRate == nil {
		t.Fatalf("rates announced %v, in use %d, followed %v", rates, s.fps, s.onRate != nil)
	}
	for i, nal := range [][]byte{irap, irap, delta} {
		if !bytes.Equal(got[i][12:], nal) || got[i][1] != 224 || got[i][3] != byte(255+i) {
			t.Fatalf("unexpected packet %x", got[i])
		}
	}
}

func TestLiveStopsWithIdleReader(t *testing.T) {
	for _, stop := range []string{"disconnect", "write failure"} {
		t.Run(stop, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, w := io.Pipe()
			defer w.Close()
			out := &replayOutput{out: brokenSocket{}, fps: 60, buffer: &pictureBuffer{}, now: time.Now, sleep: time.Sleep}
			s := sender(false, nil)
			s.rtp.out = out
			done := make(chan error, 1)
			go func() { done <- capturePaced(ctx, r, s, out) }()
			if stop == "disconnect" {
				cancel()
			} else if _, err := w.Write(radioPacket(1, 0x40, irap)); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if stop == "disconnect" && err != nil || stop == "write failure" && (err == nil || err.Error() != "link down") {
					t.Fatalf("unexpected result %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("capture stuck waiting for camera data")
			}
		})
	}
}
