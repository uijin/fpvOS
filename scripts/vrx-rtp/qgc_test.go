package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

type qgcTestWriter struct {
	packets
	writes int
	reject func(int) error
}

func (w *qgcTestWriter) Write(b []byte) (int, error) {
	w.writes++
	if err := w.reject(w.writes); err != nil {
		return 0, &net.OpError{Op: "write", Net: "udp4", Err: err}
	}
	return w.packets.Write(b)
}

func qgcSample(t *testing.T) *bytes.Reader {
	t.Helper()
	var input bytes.Buffer
	input.WriteString(magic)
	for i, data := range [][]byte{
		radioPacket(1, 0x20, irap), radioPacket(1, 0x41, bottom),
		radioPacket(2, 0x40, delta), nil,
	} {
		if err := recordChunk(&input, int64(i*8000), data); err != nil {
			t.Fatal(err)
		}
	}
	return bytes.NewReader(input.Bytes())
}

func TestQGCFirstPictureRetry(t *testing.T) {
	for _, mode := range []string{"frame", "slice", "fixed", "paced"} {
		t.Run(mode, func(t *testing.T) {
			dst := &qgcTestWriter{reject: func(n int) error {
				if n == 2 || n == 4 {
					return syscall.ECONNREFUSED
				}
				return nil
			}}
			now := time.Unix(10, 0)
			output := &replayOutput{out: dst, now: func() time.Time { return now },
				sleep: func(d time.Duration) { now = now.Add(d) }}
			if mode == "fixed" || mode == "paced" {
				output.fps = 60
			}
			if mode == "paced" {
				output.buffer = &pictureBuffer{limit: 30 * time.Millisecond}
			}
			s := &stream{early: mode == "slice", rtp: &rtpSender{out: output, fps: 60}}
			if err := replayQGC(qgcSample(t), s, output); err != nil {
				t.Fatal(err)
			}
			if dst.writes != 7 || s.sent != 2 || s.total != 2 || len(output.intervals) != 1 || s.early != (mode == "slice") {
				t.Fatalf("unexpected retry state: writes=%d sent=%d total=%d intervals=%v", dst.writes, s.sent, s.total, output.intervals)
			}
			if mode == "paced" && (len(output.buffer.actual) != 2 || output.buffer.limit != 30*time.Millisecond) {
				t.Fatal("failed attempts leaked into buffer statistics")
			}
			p := dst.packets[2:]
			if !bytes.Equal(p[0][12:], irap) || !bytes.Equal(p[1][12:], bottom) || !bytes.Equal(p[2][12:], delta) ||
				p[0][1] != 96 || p[1][1] != 224 || p[2][1] != 224 ||
				binary.BigEndian.Uint32(p[2][4:])-binary.BigEndian.Uint32(p[0][4:]) != 1500 {
				t.Fatal("failed to restart with a complete keyframe and original frame rate")
			}
		})
	}
}

func TestQGCRetryLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		firstFailure int
		err          error
	}{
		{"persistent refusal", 1, syscall.ECONNREFUSED},
		{"permission error", 1, syscall.EPERM},
		{"midstream refusal", 3, syscall.ECONNREFUSED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(10, 0)
			now := start
			dst := &qgcTestWriter{reject: func(n int) error {
				if n >= tc.firstFailure {
					return tc.err
				}
				return nil
			}}
			output := &replayOutput{out: dst, fps: 60, now: func() time.Time { return now },
				sleep: func(d time.Duration) { now = now.Add(d) }}
			s := &stream{rtp: &rtpSender{out: output, fps: 60}}
			err := replayQGC(qgcSample(t), s, output)
			if !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			if tc.firstFailure == 1 && tc.err == syscall.ECONNREFUSED {
				if now.Sub(start) != 10*time.Second || dst.writes != 21 {
					t.Fatalf("unexpected timeout: %v, writes=%d", now.Sub(start), dst.writes)
				}
			} else if dst.writes != tc.firstFailure {
				t.Fatal("unexpected retry")
			}
		})
	}
}
