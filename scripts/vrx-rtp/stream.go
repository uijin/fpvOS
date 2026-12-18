package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"time"
)

const maxPicture = 4 << 20

var startCode = []byte{0, 0, 1}
var trailer = []byte{0xee, 0x29, 0x55, 0x9f}

// AR8030 layout from kestrel-gnd 73df162 radio/ar8030_link_video.cpp.
// The 42-byte header and its extensions are unescaped, unlike HEVC RBSP.
type header struct {
	valid   bool
	id      uint16
	capture uint32 // the air unit's clock when the picture was taken, microseconds
	flags   byte   // low five bits index, 0x20 more, 0x40 last, neither unspecified
	fps     byte   // the rate the camera says it runs at
}

func validHeader(n []byte) bool {
	if len(n) < 42 || n[0] != 0x80 || n[31] > 64 {
		return false
	}
	var sum byte
	for _, b := range n[2:42] {
		sum += b
	}
	return sum == n[1]
}

// At connection time a single diagnostic read can contain seconds of old
// video. Look ahead *only in bytes already received* before forwarding the
// first IRAP. Never delay the first packet of a normally paced stream.
type startupClock struct {
	first, last, prev header
	firstAt, prevAt   int64
	draining, done    bool
	steady            int
}

func (c *startupClock) inspect(data []byte, at int64) {
	if c.done || c.draining {
		return
	}
	const window = 50000 // microseconds
	for {
		i := bytes.Index(data, []byte{0, 0, 1, 0x80})
		if i < 0 {
			return
		}
		n := data[i+3:]
		if !validHeader(n) {
			data = n[1:]
			continue
		}
		h := parseHeader(n)
		if !c.first.valid || h.id-c.last.id > 1 {
			c.first, c.firstAt = h, at
		}
		c.last = h
		elapsed := at - c.firstAt
		if elapsed >= window {
			c.done = true
			return
		}
		// Require multiple pictures and a large divergence between the two
		// clock deltas. Both metadata counters can wrap.
		dt, ids := h.capture-c.first.capture, h.id-c.first.id
		if ids >= 3 && ids < 32768 && dt < 1<<31 && int64(dt) > elapsed+window {
			c.draining = true
			return
		}
		if len(n) < 42+int(n[31]) {
			return
		}
		data = n[42+int(n[31]):]
	}
}

func parseHeader(n []byte) header {
	le := binary.LittleEndian
	return header{valid: true, id: le.Uint16(n[12:]), capture: le.Uint32(n[18:]), flags: n[32], fps: n[9]}
}

// A burst ends when two consecutive picture intervals take at least half
// their camera time to arrive. The normal keyframe gate still applies.
func (c *startupClock) catchingUp(h header, at int64) bool {
	if !c.draining {
		return false
	}
	delta := h.capture - c.prev.capture
	if h.valid && c.prev.valid && h.id-c.prev.id == 1 && delta > 0 && delta < 1000000 && (at-c.prevAt)*2 >= int64(delta) {
		c.steady++
	} else {
		c.steady = 0
	}
	c.prev, c.prevAt = h, at
	if c.steady >= 2 || !h.valid {
		c.done, c.draining = true, false
	}
	return c.draining
}

type picture struct {
	header      header
	kind        byte
	first, last int64
	count, size int
	numbered    int
	more        bool
	send        bool
	earlyData   bool
	nals        [][]byte
}

type stream struct {
	rtp          *rtpSender     // nil when only collecting statistics
	onSent       func(*picture) // optional observer of each forwarded picture
	onRate       func(fps int)  // optional: the camera's rate, when first known and when it changes
	fps          int            // that rate, 0 until two pictures have said it
	rateSaid     byte           // what the previous picture's header said
	started      time.Time      // live: the first read, which 'at' counts from
	early, keyed bool
	stats        stats
	startup      startupClock
	ps           [3][]byte
	pic          picture
	buf          []byte
	next         header
	resync       bool // discard payload after a corrupt radio header
	remaining    int  // bytes through the trailer, relative to buf[0]
	total, sent  int
	fed          bool  // there has been a read
	lastAt       int64 // ...at this time
	unkeyed      bool  // pictures are coming that no stream can start from
	unkeyedAt    int64 // ...since this time
	unkeyedSaid  bool  // ...and it has been said
}

// A stock Air Unit sends a keyframe every 25 pictures. This long without a
// whole one, in microseconds, and the viewer's frozen picture needs a word:
// the keyframes are the largest pictures and the first a weak link damages,
// and a stream with intra refresh has none unless one is asked for.
const keyframeWait = 5 * 1000000

// awaitKeyframe follows whether a new picture can be sent, and says so once
// when none has been for keyframeWait, and again when one can. A backlog
// being passed over is not waiting.
func (s *stream) awaitKeyframe(sending, stale bool, at int64) {
	if s.rtp == nil || stale {
		return
	}
	if sending {
		if s.unkeyedSaid {
			fmt.Fprintf(os.Stderr, "A keyframe after %.1f s: sending again\n", float64(at-s.unkeyedAt)/1000000)
		}
		s.unkeyed, s.unkeyedSaid = false, false
		return
	}
	if !s.unkeyed {
		s.unkeyed, s.unkeyedAt = true, at
	} else if !s.unkeyedSaid && at-s.unkeyedAt >= keyframeWait {
		s.unkeyedSaid = true
		fmt.Fprintf(os.Stderr, "No whole keyframe in %d s: pictures arrive, but none that a viewer can start from. "+
			"Its picture stays frozen until one does.\n", keyframeWait/1000000)
	}
}

// Video that stops for this long, in microseconds, has stopped: the Air Unit
// is off for a battery change, or out of range. Shorter than that is the
// link's own business.
const silence = 1000000

// resume makes ready for video after a silence. Nothing from before it can
// be continued: the picture being built goes, and its tail, which turns up
// when the receiver closes its dump, is not a new picture. What comes first
// may be what the link queued while it came up - 75 pictures in one read
// after a battery change on 2026-12-18 - so it is looked at as the start of
// a session is, and sending starts again at a keyframe.
func (s *stream) resume() {
	s.discard()
	s.keyed, s.resync = false, true
	s.unkeyed, s.unkeyedSaid = false, false
	s.startup = startupClock{}
	s.buf, s.next, s.remaining = s.buf[:0], header{}, 0
}

// The rate the camera says it runs at, once two pictures in a row agree. A
// header's checksum is one byte: a damaged one that passes it by chance must
// not retime the stream.
func (s *stream) noteRate(h header) {
	if !h.valid || h.fps == 0 || h.fps > 240 {
		return
	}
	agreed := h.fps == s.rateSaid
	s.rateSaid = h.fps
	if agreed && int(h.fps) != s.fps {
		s.fps = int(h.fps)
		if s.onRate != nil {
			s.onRate(s.fps)
		}
	}
}

func (s *stream) discard() {
	if s.pic.count > 0 {
		s.keyed = false
		s.stats.dropped++
		s.pic = picture{}
		if s.rtp != nil {
			s.rtp.pending = 0
		}
	}
}

func (s *stream) finish() error {
	p := &s.pic
	if p.count == 0 {
		return nil
	}
	if p.more {
		// A gap after an explicit "more" is never a complete picture.
		s.discard()
		return nil
	}
	s.stats.observe(p.header, p.count, p.first, p.last)
	s.stats.flagged += p.numbered
	s.total++
	if p.send {
		for _, nal := range p.nals {
			if err := s.rtp.nal(nal); err != nil {
				return err
			}
		}
		if err := s.rtp.flush(true); err != nil {
			return err
		}
		s.stats.sentPicture(p)
		if s.onSent != nil {
			s.onSent(p)
		}
		s.sent++
		s.keyed = true
	}
	s.pic = picture{}
	return nil
}

func (s *stream) beginNAL(nal []byte, at int64) error {
	if s.resync || len(nal) < 3 || nal[0]&0x81 != 0 || nal[1] < 1 || nal[1] > 7 {
		return nil
	}
	kind := nal[0] >> 1
	if kind >= 32 && kind <= 34 {
		if err := s.finish(); err != nil {
			return err
		}
		if len(nal) <= 65536 {
			s.ps[kind-32] = append(s.ps[kind-32][:0], nal...)
		}
		return nil
	}
	// Only forward VCL and parameter sets.
	if kind > 31 {
		return nil
	}
	h := s.next
	s.next = header{}
	first := nal[2]&0x80 != 0
	p := &s.pic
	numbered := h.flags&0x60 != 0
	if first {
		// A retransmission must not open a second AU with a new timestamp.
		prev := s.stats.previous
		if p.count != 0 {
			prev = p.header
		}
		if h.valid && prev.valid && prev.id == h.id && prev.capture == h.capture {
			s.stats.bad++
			return nil
		}
		if err := s.finish(); err != nil {
			return err
		}
		s.noteRate(h)
		// A discontinuity can lose a reference even if the next P picture
		// has every slice. Resume only on a new random access picture.
		if h.valid && prev.valid && h.id-prev.id != 1 {
			s.keyed = false
		}
		key := kind >= 16 && kind <= 21
		stale := s.startup.catchingUp(h, at)
		if stale {
			s.keyed = false
			s.stats.backlog++
		}
		*p = picture{kind: kind, header: h, first: at, send: s.rtp != nil && !stale && (s.keyed || key)}
		s.awaitKeyframe(p.send, stale, at)
	} else if p.count == 0 || kind != p.kind || (p.header.valid && h.valid && h.id != p.header.id) {
		s.stats.bad++
		return nil
	}
	badIndex := numbered && (int(h.flags&31) != p.count || h.flags&0x60 == 0x60)
	if badIndex || p.size+len(nal) > maxPicture || p.count >= 256 {
		s.stats.bad++
		s.discard()
		return nil
	}
	if numbered {
		p.numbered++
	}
	if p.count == 0 && p.send {
		s.rtp.begin(h)
		if kind >= 16 && kind <= 21 {
			for _, ps := range s.ps {
				if len(ps) == 0 {
					continue
				}
				if !s.early {
					// Parameter sets cannot change before finish().
					p.nals = append(p.nals, ps)
				} else if err := s.rtp.nal(ps); err != nil {
					return err
				}
			}
		}
	}
	p.count++
	p.last = at
	p.size += len(nal)
	p.more = h.flags&0x20 != 0
	if p.send {
		if s.early {
			if err := s.rtp.nal(nal); err != nil {
				return err
			}
			if p.more {
				if err := s.rtp.flush(false); err != nil {
					return err
				}
			}
			// Count first-slice video bytes only. Cached parameter sets alone
			// do not show that video was forwarded ahead of the last read.
			if p.count == 1 && (p.more || len(nal) > packetSize-12) {
				p.earlyData = true
			}
		} else {
			p.nals = append(p.nals, bytes.Clone(nal))
		}
	}
	if h.flags&0x40 != 0 {
		return s.finish()
	}
	return nil
}

func (s *stream) skip(n int) {
	s.buf = s.buf[n:]
	s.remaining -= n
	if s.remaining < 0 {
		s.remaining = 0
	}
}

// Process as soon as both the declared length and trailer match. Otherwise
// fall back to Annex B framing, which can wait for the next start code.
func (s *stream) feed(data []byte, at int64, eof bool) error {
	if s.fed && at-s.lastAt >= silence {
		s.resume()
	}
	s.fed, s.lastAt = true, at
	s.buf = append(s.buf, data...)
	s.startup.inspect(s.buf, at)
	for {
		i := bytes.Index(s.buf, startCode)
		if i < 0 {
			if len(s.buf) > 2 {
				s.skip(len(s.buf) - 2)
			}
			break
		}
		s.skip(i)
		if len(s.buf) < 4 {
			break
		}
		n := s.buf[3:]
		if n[0] == 0x80 {
			if len(n) < 42 {
				break
			}
			ext := int(n[31])
			if !validHeader(n) {
				s.stats.bad++
				s.discard()
				s.keyed = false
				s.next = header{}
				s.remaining = 0
				s.resync = true
				s.skip(3 + 42)
				continue
			}
			if len(n) < 42+ext {
				break
			}
			if n[32]&0x80 != 0 && n[32]&0x60 != 0 && n[33] == 'K' {
				return fmt.Errorf("independent strip streams unsupported, use whole-picture mode")
			}
			s.resync = false
			h := parseHeader(n)
			if s.pic.count > 0 && s.pic.header.valid && s.pic.header.id != h.id {
				if err := s.finish(); err != nil {
					return err
				}
			}
			s.next = h
			size := binary.LittleEndian.Uint32(n[4:])
			s.skip(3 + 42 + ext)
			s.remaining = 0
			if size > 0 && size <= maxPicture {
				s.remaining = int(size) + 4
			}
			continue
		}
		// The final NAL in a complete radio packet can end in this read.
		cut := bytes.Index(n, startCode)
		end := s.remaining
		if end >= 10 && end <= len(s.buf) && (cut < 0 || cut+3 >= end) && bytes.Equal(s.buf[end-4:end], trailer) {
			if err := s.beginNAL(s.buf[3:end-4], at); err != nil {
				return err
			}
			s.skip(end)
			continue
		}
		if cut < 0 {
			if len(n) > maxPicture {
				return fmt.Errorf("no HEVC boundary in 4 MiB")
			}
			if !eof {
				break
			}
			// A timed sample can stop in the middle of a radio packet.
			if s.remaining > len(s.buf) {
				s.discard()
				break
			}
			cut = len(n)
		}
		payload := bytes.TrimRight(n[:cut], "\x00")
		if cut+3 == len(n) && end > cut+4 && !eof {
			break // need the byte after this start code to classify a short packet
		}
		// A second radio header before the advertised payload has arrived
		// indicates a truncated packet, not a short but complete slice.
		if cut+3 < len(n) && n[cut+3] == 0x80 && end > cut+4 && !bytes.HasSuffix(payload, trailer) {
			s.stats.bad++
			s.discard()
			s.skip(cut + 3)
			continue
		}
		if s.remaining != 0 || s.next.valid {
			payload = bytes.TrimSuffix(payload, trailer)
		}
		if err := s.beginNAL(payload, at); err != nil {
			return err
		}
		s.skip(cut + 3)
	}
	if eof {
		return s.finish()
	}
	return nil
}
