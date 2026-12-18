// RFC 7798 single NAL and FU packets, non-interleaved, no DONL.
package main

import (
	"crypto/rand"
	"encoding/binary"
	"io"
)

const packetSize = 1200

// A picture's timestamp moves on by more than this only if the camera's clock
// is wrong: one nominal picture is counted instead.
const maxCaptureStep = 10 * 1000000 // microseconds

type rtpSender struct {
	out               io.Writer // one synchronous Write per datagram
	ssrc, base, stamp uint32
	seq               uint16
	fps               uint64 // nominal: a picture's length where the camera's clock cannot say
	media             uint64 // video before the current picture, in hundredths of a 90 kHz tick
	capture           uint32 // the previous picture's capture stamp
	stamped, begun    bool   // it had one; there was a previous picture
	packet            [packetSize]byte
	pending           int
}

func newSender(out io.Writer, fps int) (*rtpSender, error) {
	var seed [10]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, err
	}
	be := binary.BigEndian
	return &rtpSender{out: out, fps: uint64(fps), ssrc: be.Uint32(seed[:]),
		base: be.Uint32(seed[4:]), seq: be.Uint16(seed[8:])}, nil
}

// A new picture. Its timestamp follows the camera's own clock: a picture the
// radio lost leaves its gap, and a camera that runs a little off its nominal
// rate (60.03 for 60) does not drift from its pictures. The stamp is 32 bits
// of microseconds and wraps every 71.6 minutes, which the subtraction spans.
// Without a usable stamp - none, a step back (the air unit started again) or
// an implausible one - the picture counts as one nominal period.
func (s *rtpSender) begin(h header) {
	if s.begun {
		// A microsecond is nine hundredths of a tick, so the common rates'
		// nominal periods are whole numbers here.
		step := 9000000 / s.fps
		if d := h.capture - s.capture; h.valid && s.stamped && d > 0 && d <= maxCaptureStep {
			step = uint64(d) * 9
		}
		s.media += step
	}
	s.begun, s.capture, s.stamped = true, h.capture, h.valid
	s.stamp = s.base + uint32(s.media/100)
}

func (s *rtpSender) flush(marker bool) error {
	if s.pending == 0 {
		return nil
	}
	p := s.packet[:s.pending]
	s.pending = 0
	p[0], p[1] = 0x80, 96
	if marker {
		p[1] |= 0x80
	}
	binary.BigEndian.PutUint16(p[2:], s.seq)
	binary.BigEndian.PutUint32(p[4:], s.stamp)
	binary.BigEndian.PutUint32(p[8:], s.ssrc)
	s.seq++
	n, err := s.out.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

// With no last-slice flag, retain only the last datagram until we know M.
// A new NAL in this AU proves the previous datagram was not the last.
func (s *rtpSender) nal(nal []byte) error {
	if err := s.flush(false); err != nil {
		return err
	}
	if len(nal) <= packetSize-12 {
		s.pending = 12 + copy(s.packet[12:], nal)
		return nil
	}
	p := s.packet[:]
	p[12], p[13] = 49<<1|nal[0]&0x81, nal[1]
	p[14] = 0x80 | (nal[0]>>1)&63
	for data := nal[2:]; ; {
		n := copy(p[15:], data)
		s.pending = 15 + n
		data = data[n:]
		if len(data) == 0 {
			p[14] |= 0x40
			return nil
		}
		if err := s.flush(false); err != nil {
			return err
		}
		p[14] &^= 0x80
	}
}
