package main

import "testing"

// A link too weak for keyframes to arrive whole, or a stream without any:
// pictures come and nothing can be sent. That is said once, after five
// seconds, and again when it ends.
func TestNoKeyframeIsSaid(t *testing.T) {
	var p packets
	s := sender(false, &p)
	id := uint16(1)
	at := int64(0)
	run := func(pictures int, nal []byte) {
		for i := 0; i < pictures; i++ {
			push(t, s, radioPacket(id, 0x40, nal), at)
			id++
			at += 16667
		}
	}
	// Before the first keyframe of a session: 4.9 s is not yet worth a word.
	run(294, delta)
	if s.unkeyedSaid || len(p) != 0 {
		t.Fatalf("after 4.9 s: said %v, %d packets", s.unkeyedSaid, len(p))
	}
	run(12, delta)
	if !s.unkeyedSaid || len(p) != 0 {
		t.Fatalf("after 5.1 s: said %v, %d packets", s.unkeyedSaid, len(p))
	}
	run(1, irap)
	run(3, delta)
	if s.unkeyed || s.unkeyedSaid || len(p) != 4 {
		t.Fatalf("after the keyframe: waiting %v, said %v, %d packets", s.unkeyed, s.unkeyedSaid, len(p))
	}
	// A picture the radio lost: the wait for the next keyframe, under half a
	// second with a stock Air Unit, is the ordinary case and says nothing.
	id++
	run(24, delta)
	if !s.unkeyed || s.unkeyedSaid || len(p) != 4 {
		t.Fatalf("0.4 s after a lost picture: waiting %v, said %v, %d packets", s.unkeyed, s.unkeyedSaid, len(p))
	}
	run(1, irap)
	if s.unkeyed || len(p) != 5 {
		t.Fatalf("the next keyframe did not resume: waiting %v, %d packets", s.unkeyed, len(p))
	}
	// Measuring only (no RTP writer): nothing is being waited for.
	probe := &stream{}
	for i := int64(0); i < 400; i++ {
		push(t, probe, radioPacket(uint16(i+1), 0x40, delta), i*16667)
	}
	if probe.unkeyed || probe.unkeyedSaid {
		t.Fatal("a probe waited for a keyframe")
	}
}
