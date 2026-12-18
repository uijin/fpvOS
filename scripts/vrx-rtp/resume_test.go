package main

import "testing"

// A battery change, as on the VRX on 2026-12-18: 24 s without video, then
// the link hands over what it queued while coming up - 75 pictures in one
// read, there. That is the backlog a session starts with, and is passed
// over the same way: nothing from it is sent, and sending starts with the
// first keyframe that arrives at the camera's pace.
func TestBacklogAfterASilence(t *testing.T) {
	const second = 1000000
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		push(t, s, radioPacket(1, 0x40, irap), 0)
		push(t, s, radioPacket(2, 0x40, delta), 16700)
		if len(p) != 2 || s.sent != 2 {
			t.Fatalf("before the silence: %d packets, %d pictures sent", len(p), s.sent)
		}
		// The picture being built when the Air Unit went off is never finished.
		push(t, s, radioPacket(3, 0x20, irap), 33400)
		// Its tail turns up when the receiver closes its dump, seconds later,
		// and is not sent as if it were new.
		push(t, s, radioPacket(3, 0x41, bottom), 12*second)
		if early {
			p = p[:2] // the first slice had gone out as it came, before the silence
		}
		back := int64(24 * second)
		var burst []byte
		for id := uint16(100); id < 112; id++ {
			// Keyframes among them: waiting for any keyframe alone will not do.
			burst = append(burst, radioPacket(id, 0x40, irap)...)
		}
		push(t, s, burst, back)
		push(t, s, radioPacket(112, 0x40, irap), back+500)
		if len(p) != 2 || s.stats.backlog != 13 {
			t.Fatalf("early=%v: %d packets sent from the backlog, %d pictures passed over", early, len(p)-2, s.stats.backlog)
		}
		// The camera's pace again, and then a keyframe.
		push(t, s, radioPacket(113, 0x40, delta), back+17000)
		push(t, s, radioPacket(114, 0x40, delta), back+34000)
		push(t, s, radioPacket(115, 0x40, delta), back+51000)
		if len(p) != 2 || s.startup.draining {
			t.Fatalf("early=%v: %d packets, still passing over pictures: %v", early, len(p), s.startup.draining)
		}
		push(t, s, radioPacket(116, 0x40, irap), back+68000)
		push(t, s, radioPacket(117, 0x40, delta), back+85000)
		if len(p) != 4 || s.sent != 4 {
			t.Fatalf("early=%v: after the return %d packets, %d pictures sent", early, len(p), s.sent)
		}
		// A pause shorter than a second is the link's own business: the
		// stream goes on as it would have.
		push(t, s, radioPacket(118, 0x40, delta), back+85000+900000)
		if len(p) != 5 {
			t.Fatalf("early=%v: a short pause stopped the stream", early)
		}
	}
}
