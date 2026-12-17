// RFC 7798 single NAL and FU packets, non-interleaved, no DONL.
package main

import (
	"crypto/rand"
	"encoding/binary"
	"io"
)

const packetSize = 1200

type rtpSender struct {
	out               io.Writer // one synchronous Write per datagram
	ssrc, base, stamp uint32
	seq               uint16
	frame             uint64
	fps               uint64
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

func (s *rtpSender) begin() {
	s.stamp = s.base + uint32(s.frame*90000/s.fps)
	s.frame++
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
