package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

type packets [][]byte

func (p *packets) Write(b []byte) (int, error) {
	*p = append(*p, bytes.Clone(b))
	return len(b), nil
}

func radioPacket(id uint16, flags byte, nal []byte) []byte {
	// Include false start codes in both the fixed and variable portions.
	h := make([]byte, 48)
	h[0], h[9], h[31], h[32] = 128, 60, 6, flags
	copy(h[24:], startCode)
	copy(h[42:], startCode)
	binary.LittleEndian.PutUint32(h[4:], uint32(len(nal)+4))
	binary.LittleEndian.PutUint16(h[12:], id)
	binary.LittleEndian.PutUint32(h[18:], uint32(id)*16667)
	for _, v := range h[2:42] {
		h[1] += v
	}
	data := append([]byte{0, 0, 1}, h...)
	data = append(data, 0, 0, 0, 1)
	data = append(data, nal...)
	return append(data, trailer...)
}

func sender(early bool, p *packets) *stream {
	return &stream{early: early, rtp: &rtpSender{out: p, ssrc: 55, seq: 65535, base: 0xfffffff0, fps: 60}}
}

func push(t *testing.T, s *stream, data []byte, at int64) {
	t.Helper()
	if err := s.feed(data, at, false); err != nil {
		t.Fatal(err)
	}
}

var irap = []byte{38, 1, 128, 42}
var bottom = []byte{38, 1, 32, 31}
var delta = []byte{2, 1, 128, 33}

func TestSliceVersusFrame(t *testing.T) {
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		push(t, s, radioPacket(65534, 0x40, delta), 0)
		if len(p) != 0 {
			t.Fatal("joined before keyframe")
		}
		first := radioPacket(65535, 0x20, irap)
		for _, b := range first {
			push(t, s, []byte{b}, 100)
		}
		if (len(p) == 1) != early {
			t.Fatalf("early=%v, have %d packets before last slice", early, len(p))
		}
		push(t, s, radioPacket(65535, 0x41, bottom), 8400)
		if len(p) != 2 || p[0][1] != 96 || p[1][1] != 224 {
			t.Fatal("bad marker or packet count")
		}
		if !bytes.Equal(p[0][12:], irap) || !bytes.Equal(p[1][12:], bottom) {
			t.Fatal("metadata or trailer leaked")
		}
		push(t, s, radioPacket(0, 0x40, delta), 19000)
		if len(p) != 3 || s.stats.multi != 1 || s.stats.spans[1] != 8300 || s.stats.gaps != 0 {
			t.Fatalf("%+v", s.stats)
		}
		for i, b := range p {
			be := binary.BigEndian
			want := uint32(0xfffffff0)
			if i == 2 {
				want += 1500
			}
			if b[0] != 128 || be.Uint16(b[2:]) != uint16(65535+i) || be.Uint32(b[4:]) != want || be.Uint32(b[8:]) != 55 {
				t.Fatalf("bad RTP header: %x", b)
			}
		}
	}
}

func TestFragmentedSlice(t *testing.T) {
	for _, size := range []int{1188, 1189, 2372, 8000} {
		var p packets
		s := sender(true, &p)
		nal := append(bytes.Clone(irap), bytes.Repeat([]byte{77}, size-len(irap))...)
		push(t, s, radioPacket(1, 0x40, nal), 0)
		if len(p) == 0 {
			t.Fatal("no RTP")
		}
		if size == 1188 {
			if len(p) != 1 || !bytes.Equal(p[0][12:], nal) || p[0][1] != 224 {
				t.Fatal("single NAL")
			}
			continue
		}
		var data []byte
		for i, b := range p {
			end := i == len(p)-1
			if len(b) > 1200 || len(b) <= 15 || b[12] != 98 || b[13] != 1 || b[14]&63 != 19 ||
				(b[14]&128 != 0) != (i == 0) || (b[14]&64 != 0) != end || (b[1]&128 != 0) != end {
				t.Fatalf("bad FU %x", b[:15])
			}
			data = append(data, b[15:]...)
		}
		if !bytes.Equal(data, nal[2:]) {
			t.Fatal("bad FU reassembly")
		}
	}
}

func TestUnnumberedAndSameRead(t *testing.T) {
	var p packets
	s := sender(true, &p)
	large := append(bytes.Clone(irap), bytes.Repeat([]byte{9}, 1700)...)
	push(t, s, radioPacket(1, 0, large), 0)
	if len(p) != 1 || p[0][1] != 96 {
		t.Fatal("should retain only the tail FU")
	}
	push(t, s, radioPacket(1, 0, bottom), 8000)
	if len(p) != 2 || p[1][1] != 96 {
		t.Fatal("second slice has not been confirmed as last")
	}
	push(t, s, radioPacket(2, 0x40, delta), 16000)
	if len(p) != 4 || p[2][1] != 224 || p[3][1] != 224 {
		t.Fatal("missing frame boundaries")
	}
	push(t, s, append(radioPacket(3, 0x20, irap), radioPacket(3, 0x41, bottom)...), 32000)
	if s.stats.multi != 2 || s.stats.same != 1 {
		t.Fatalf("%+v", s.stats)
	}
}

func TestIncompleteAndMalformed(t *testing.T) {
	var p packets
	s := sender(false, &p)
	push(t, s, radioPacket(1, 0x20, irap), 0)
	push(t, s, radioPacket(3, 0x41, bottom), 1000)
	push(t, s, radioPacket(4, 0x20, irap), 2000)
	push(t, s, radioPacket(4, 0x42, bottom), 3000)
	if len(p) != 0 || s.stats.dropped != 2 {
		t.Fatalf("incomplete picture leaked: %+v", s.stats)
	}
	push(t, s, radioPacket(5, 0x40, irap), 4000)
	if len(p) != 1 {
		t.Fatal("failed to recover")
	}
	part := radioPacket(6, 0x40, delta)
	if err := s.feed(part[:len(part)-5], 5000, true); err != nil || len(p) != 1 {
		t.Fatal("truncated tail")
	}
	bad := radioPacket(7, 0x40, irap)
	bad[4]++
	push(t, s, bad, 6000)
	if s.stats.bad == 0 {
		t.Fatal("bad header")
	}
}

func TestReplay(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(magic)
	for i, b := range [][]byte{radioPacket(1, 0x20, irap), radioPacket(1, 0x41, bottom), nil} {
		if err := recordChunk(&buf, int64(i*8100), b); err != nil {
			t.Fatal(err)
		}
	}
	data := buf.Bytes()
	for _, n := range []int{0, 12, len(data) - 1} {
		if replay(bytes.NewReader(data[:n]), &stream{}, nil) == nil {
			t.Fatal("truncated sample accepted")
		}
	}
	var p packets
	s := sender(true, &p)
	if err := replay(&buf, s, nil); err != nil || len(p) != 2 {
		t.Fatal(err)
	}
}

type brokenSocket struct{}

func (brokenSocket) Write([]byte) (int, error) { return 0, errors.New("link down") }

func TestSendFailure(t *testing.T) {
	s := &stream{early: true, rtp: &rtpSender{out: brokenSocket{}, fps: 100}}
	if s.feed(radioPacket(0, 0x40, irap), 0, false) == nil {
		t.Fatal("lost socket error")
	}
}

func TestRejectBrokenAndDuplicatePackets(t *testing.T) {
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		dup := radioPacket(1, 0x20, irap)
		push(t, s, dup, 0)
		push(t, s, dup, 500)
		push(t, s, radioPacket(1, 0x41, bottom), 8000)
		push(t, s, radioPacket(1, 0x41, bottom), 8400)
		if len(p) != 2 || s.total != 1 || (s.stats.early == 1) != early {
			t.Fatalf("duplicate slice or early count: %+v", s.stats)
		}
		bad := radioPacket(2, 0x40, delta)
		bad[4]++
		push(t, s, bad, 9000)
		cut := radioPacket(3, 0x40, delta)
		push(t, s, append(cut[:len(cut)-5], radioPacket(4, 0x40, delta)...), 12000)
		if len(p) != 2 || s.total != 2 || s.stats.gaps != 1 {
			t.Fatalf("bad packet leaked: %+v", s.stats)
		}
		if s.keyed {
			t.Fatal("continued decoding dependent pictures after a gap")
		}
		push(t, s, radioPacket(5, 0x20, irap), 13000)
		if err := s.feed(nil, 14000, true); err != nil {
			t.Fatal(err)
		}
		if p[len(p)-1][1]&128 != 0 && early || s.total != 2 || s.rtp.pending != 0 {
			t.Fatal("unfinished picture marked complete")
		}
	}
}

func TestUnframedAnnexB(t *testing.T) {
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		// Mix 3 and 4 byte prefixes and split every start code.
		for _, n := range [][]byte{{64, 1, 99}, {66, 1, 33}, {68, 1, 77}, irap, bottom, delta} {
			prefix := startCode
			if n[0] == 38 {
				prefix = []byte{0, 0, 0, 1}
			}
			for _, b := range append(bytes.Clone(prefix), n...) {
				push(t, s, []byte{b}, 100)
			}
		}
		if err := s.feed(nil, 200, true); err != nil {
			t.Fatal(err)
		}
		if len(p) != 6 || s.total != 2 || p[3][1] != 96 || p[4][1] != 224 || p[5][1] != 224 {
			t.Fatalf("unframed stream: %+v", p)
		}
	}
}

func TestStripStreamsRejected(t *testing.T) {
	p := radioPacket(1, 0xc0, irap)
	p[3+33] = 'K'
	p[4] += 'K'
	if (&stream{}).feed(p, 0, true) == nil {
		t.Fatal("accepted independent strip")
	}
}

func TestBufferedStartupAndFourSliceRecovery(t *testing.T) {
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		var burst []byte
		for id := uint16(1); id <= 12; id++ {
			// Include stale IRAPs: waiting for any keyframe alone will not help.
			burst = append(burst, radioPacket(id, 0x40, irap)...)
		}
		push(t, s, burst, 0)
		push(t, s, radioPacket(13, 0x40, irap), 500)
		if len(p) != 0 || s.stats.backlog != 13 || s.total != 13 {
			t.Fatalf("forwarded queued pictures or lost probe data: %+v", s.stats)
		}
		push(t, s, radioPacket(15, 0x40, delta), 11000)
		push(t, s, radioPacket(16, 0x40, delta), 29000)
		push(t, s, radioPacket(17, 0x40, delta), 45000)
		if len(p) != 0 || s.startup.draining {
			t.Fatal("expected live cadence but still waiting for IRAP")
		}
		for i, flag := range []byte{0x20, 0x21, 0x22, 0x43} {
			nal := bottom
			if i == 0 {
				nal = irap
			}
			push(t, s, radioPacket(18, flag, nal), 61000+int64(i)*4000)
			if i < 3 && (len(p) > 0) != early {
				t.Fatal("wrong first packet time")
			}
		}
		if len(p) != 4 || p[3][1] != 224 || s.sent != 1 || s.stats.sendSpans[0] != 12000 {
			t.Fatal("failed to resume with a complete four-slice IRAP")
		}
		for _, packet := range p[:3] {
			if packet[1] != 96 || !bytes.Equal(packet[4:8], p[3][4:8]) {
				t.Fatal("wrong RTP picture boundary")
			}
		}
	}
}

func TestWaitForIRAPAfterGap(t *testing.T) {
	for _, early := range []bool{false, true} {
		var p packets
		s := sender(early, &p)
		push(t, s, radioPacket(10, 0x40, irap), 0)
		push(t, s, radioPacket(11, 0x40, delta), 16667)
		push(t, s, radioPacket(13, 0x40, delta), 50001)
		push(t, s, radioPacket(14, 0x40, delta), 66668)
		if len(p) != 2 || s.keyed {
			t.Fatal("emitted dependent frames after loss")
		}
		push(t, s, radioPacket(15, 0x40, irap), 83335)
		push(t, s, radioPacket(16, 0x40, delta), 100002)
		if len(p) != 4 || !s.keyed {
			t.Fatal("failed to rejoin after missing reference")
		}
		// Truncating the sample during the next picture cannot invalidate prior output.
		push(t, s, radioPacket(17, 0x20, delta), 116669)
		if err := s.feed(nil, 116700, true); err != nil || s.sent != 4 || s.keyed {
			t.Fatal("truncated tail")
		}
	}
}

func TestLastSliceIntervalAcrossReports(t *testing.T) {
	var s stats
	s.sentPicture(&picture{header: header{valid: true, id: 65535}, kind: 1, last: 1000})
	s.report(5000, true)
	s.sentPicture(&picture{header: header{valid: true, id: 0}, kind: 19, last: 55000})
	s.sentPicture(&picture{header: header{valid: true, id: 1}, kind: 1, last: 55000})
	s.sentPicture(&picture{header: header{valid: true, id: 4}, kind: 20, last: 151000})
	if len(s.idrIntervals) != 1 || s.idrIntervals[0] != 54000 || len(s.otherIntervals) != 1 || s.otherIntervals[0] != 0 {
		t.Fatalf("unexpected IDR/other intervals %v %v", s.idrIntervals, s.otherIntervals)
	}
}
