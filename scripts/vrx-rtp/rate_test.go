package main

import (
	"testing"
	"time"
)

func TestTimestampsFollowTheCamera(t *testing.T) {
	const base = 0xfffffc00 // the RTP timestamp wraps too
	s := &rtpSender{base: base, fps: 60}
	start := uint32(4294960000) // the capture stamp wraps on the third picture
	for i, tc := range []struct {
		name    string
		capture uint32
		valid   bool
		want    uint32 // 90 kHz ticks since the first picture
	}{
		{"the first picture", start, true, 0},
		{"60.03 fps, 16658 us a picture", start + 16658, true, 1499},
		{"across the stamp's wrap", start + 2*16658, true, 2998},
		{"a picture the radio lost leaves its gap", start + 4*16658, true, 5996},
		{"the air unit started again: one nominal picture", 5000, true, 7496},
		{"and on from its new clock", 5000 + 16658, true, 8996},
		{"no header: one nominal picture", 0, false, 10496},
		{"nor after one without", 999999, true, 11996},
		{"an implausible step", 999999 + maxCaptureStep + 1, true, 13496},
		{"the same stamp again", 999999 + maxCaptureStep + 1, true, 14996},
		{"the longest step believed", 999999 + 2*maxCaptureStep + 1, true, 914996},
	} {
		s.begin(header{valid: tc.valid, capture: tc.capture})
		if got := s.stamp - base; got != tc.want {
			t.Fatalf("picture %d, %s: %d ticks, want %d", i, tc.name, got, tc.want)
		}
	}
	// The nominal picture follows the rate in use.
	s.fps = 120
	before := s.stamp
	s.begin(header{})
	if got := s.stamp - before; got != 750 {
		t.Fatalf("a nominal picture at 120 fps: %d ticks", got)
	}
}

func TestRateNeedsTwoPicturesToAgree(t *testing.T) {
	var said []int
	s := &stream{onRate: func(fps int) { said = append(said, fps) }}
	// A stray 120, a zero and an impossible rate between pictures at 60.
	for _, fps := range []byte{60, 60, 60, 120, 60, 60, 0, 250, 60, 100, 100, 100} {
		s.noteRate(header{valid: true, fps: fps})
	}
	// Not a header that passed its checksum.
	s.noteRate(header{fps: 30})
	s.noteRate(header{fps: 30})
	if len(said) != 2 || said[0] != 60 || said[1] != 100 || s.fps != 100 {
		t.Fatalf("rates announced: %v, in use %d", said, s.fps)
	}
}

// radioPacket's header says 60 fps: say another, and keep its checksum.
func atRate(packet []byte, fps byte) []byte {
	packet[4] += fps - packet[3+9]
	packet[3+9] = fps
	return packet
}

func TestRateIsReadOncePerPicture(t *testing.T) {
	var p packets
	var said []int
	s := sender(false, &p)
	s.onRate = func(fps int) { said = append(said, fps) }
	// Both slices of one picture say 120: that is one picture's word.
	push(t, s, atRate(radioPacket(7, 0x20, irap), 120), 0)
	push(t, s, atRate(radioPacket(7, 0x41, bottom), 120), 4000)
	if len(said) != 0 {
		t.Fatalf("one picture changed the rate: %v", said)
	}
	push(t, s, atRate(radioPacket(8, 0x40, delta), 120), 8000)
	if len(said) != 1 || said[0] != 120 {
		t.Fatalf("rates announced: %v", said)
	}
	// Reading the rate held nothing back: all three slices went out.
	if len(p) != 3 {
		t.Fatalf("%d packets", len(p))
	}
}

func TestFollowRate(t *testing.T) {
	s := &stream{rtp: &rtpSender{fps: 60}}
	paced := &replayOutput{fps: 60, frame: 7}
	spread := &spreadSender{period: time.Second / 60}
	followRate(s, paced, spread)(120)
	if s.rtp.fps != 120 || paced.fps != 120 || paced.frame != 0 || spread.period != time.Second/120 {
		t.Fatalf("rtp %d, paced %d at frame %d, spread %v", s.rtp.fps, paced.fps, paced.frame, spread.period)
	}
	// The same rate said again leaves the paced schedule where it is.
	paced.frame = 5
	followRate(s, paced, spread)(120)
	if paced.frame != 5 {
		t.Fatal("the paced schedule started again at an unchanged rate")
	}
	// A writer that does not pace (fps 0) stays that way; neither is needed.
	plain := &replayOutput{}
	followRate(s, plain, nil)(100)
	followRate(s, nil, nil)(50)
	if plain.fps != 0 || s.rtp.fps != 50 {
		t.Fatalf("unpaced writer at %d fps, rtp %d", plain.fps, s.rtp.fps)
	}
}
