package main

import (
	"bytes"
	"testing"
	"time"
)

// A row of pixels from their alpha values: colour says which pixel it was.
func osdRow(alphas ...byte) []byte {
	var row []byte
	for i, a := range alphas {
		row = append(row, byte(i), byte(i+100), byte(i+200), a)
	}
	return row
}

func TestRunsLeaveOutWhatIsTransparent(t *testing.T) {
	// Two visible pixels, one transparent between runs (sent with them: a
	// run's header costs more), two transparent (a new run), then nothing.
	row := osdRow(0, 0, 255, 128, 0, 9, 0, 0, 7, 0, 0, 0)
	var cells uint64
	got := appendRuns(nil, 3, 0, row, 1, &cells)
	want := []byte{3, 0, 2, 0, 4, 0}
	want = append(want, row[2*4:6*4]...)
	want = append(want, 3, 0, 8, 0, 1, 0)
	want = append(want, row[8*4:9*4]...)
	if !bytes.Equal(got, want) {
		t.Fatalf("runs % x\nwant % x", got, want)
	}
	if runs := appendRuns(nil, 0, 0, osdRow(0, 0, 0, 0), 1, &cells); len(runs) != 0 || cells != 1 {
		t.Fatalf("a transparent row sent % x", runs)
	}
	// Every other pixel: the columns are counted as taken. Source pixels
	// 0, 2, 4, 6 of which 2 and 6 show, with one between them.
	half := appendRuns(nil, 258, 0, osdRow(0, 255, 1, 255, 0, 255, 2, 255), 2, &cells)
	if !bytes.Equal(half[:6], []byte{2, 1, 1, 0, 3, 0}) || !bytes.Equal(half[6:10], []byte{2, 102, 202, 1}) ||
		!bytes.Equal(half[14:18], []byte{6, 106, 206, 2}) || len(half) != 6+3*4 {
		t.Fatalf("every other pixel: % x", half)
	}
}

func TestPictureRoundTrip(t *testing.T) {
	const width, height = 12, 5
	source := make([][]byte, height)
	source[0] = osdRow(make([]byte, width)...)
	source[1] = osdRow(0, 1, 2, 3, 0, 0, 0, 4, 5, 0, 0, 0)
	source[2] = osdRow(255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255)
	source[3] = osdRow(make([]byte, width)...)
	source[4] = osdRow(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 9)
	var payload []byte
	for y, row := range source {
		var cells uint64
		payload = appendRuns(payload, y, 0, row, 1, &cells)
	}
	frame := append(osdFrameHeader(nil, 0, width, height, 41, len(payload)), payload...)
	pixels, w, h, err := osdPicture(frame, nil)
	if err != nil || w != width || h != height {
		t.Fatalf("%dx%d: %v", w, h, err)
	}
	for y, row := range source {
		for x := 0; x < width; x++ {
			got, want := pixels[(y*width+x)*4:(y*width+x+1)*4], row[x*4:x*4+4]
			// What was transparent comes out as nothing at all, whatever colour it had.
			if want[3] == 0 && (x == 0 || x == width-1 || row[(x-1)*4+3] == 0 || row[(x+1)*4+3] == 0) {
				want = []byte{0, 0, 0, 0}
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("pixel %d,%d: % x, want % x", x, y, got, want)
			}
		}
	}
	// The picture after it, unchanged: twenty bytes, and the one before stays.
	same := osdFrameHeader(nil, osdSame, width, height, 42, 0)
	again, _, _, err := osdPicture(same, pixels)
	if len(same) != osdHeader || err != nil || !bytes.Equal(again, pixels) {
		t.Fatalf("an unchanged picture: %d bytes, %v", len(same), err)
	}
	// One that changes row 2: its cell is emptied, then two pixels put back.
	// Everything else stays as it was.
	change := []byte{2, 0, 0, 0, 0, 0, 2, 0, 3, 0, 2, 0, 9, 9, 9, 9, 8, 8, 8, 8}
	changed, _, _, err := osdPicture(append(osdFrameHeader(nil, osdDelta, width, height, 43, len(change)), change...), pixels)
	want := append([]byte(nil), pixels...)
	for i := 2 * width * 4; i < 3*width*4; i++ {
		want[i] = 0
	}
	copy(want[(2*width+3)*4:], change[12:])
	if err != nil || !bytes.Equal(changed, want) {
		t.Fatalf("a changed picture: %v", err)
	}
	for name, bad := range map[string][]byte{
		"unchanged, with none before":  same,
		"of changes, with none before": append(osdFrameHeader(nil, osdDelta, width, height, 0, len(change)), change...),
		"cut short":                    frame[:len(frame)-3],
		"not one":                      append([]byte("FOSE"), frame[4:]...),
		"a run past the right edge":    append(osdFrameHeader(nil, 0, 4, 4, 0, 10), 0, 0, 3, 0, 2, 0, 1, 2, 3, 4),
		"a run below the last row":     append(osdFrameHeader(nil, 0, 4, 4, 0, 10), 4, 0, 0, 0, 1, 0, 1, 2, 3, 4),
		"a run without its pixels":     append(osdFrameHeader(nil, 0, 4, 4, 0, 8), 0, 0, 0, 0, 2, 0, 1, 2),
	} {
		if _, _, _, err := osdPicture(bad, nil); err == nil {
			t.Errorf("accepted a picture %s", name)
		}
	}
}

func TestBudgetSlowsAFullScreen(t *testing.T) {
	// A HUD in flight, some 300 kB a picture: its ten a second.
	if wait := osdWait(300000, 10, 4000000); wait != 100*time.Millisecond {
		t.Fatalf("a small picture waits %v", wait)
	}
	// The idle screen fills the plane: 2 MB at 960x540, two a second on 4 MB/s.
	if wait := osdWait(2076840, 10, 4000000); wait < 519*time.Millisecond || wait > 520*time.Millisecond {
		t.Fatalf("a full screen waits %v", wait)
	}
	// One that did not change costs nothing and keeps the rate.
	if wait := osdWait(osdHeader, 15, 4000000); wait != time.Second/15 {
		t.Fatalf("an unchanged picture waits %v", wait)
	}
}

// A plane as the display has it: rows of pitch bytes, wider than the picture.
type osdPlane struct {
	pixels               []byte
	width, height, pitch int
}

func newPlane(width, height int) *osdPlane {
	pitch := width*4 + 64
	return &osdPlane{make([]byte, pitch*height), width, height, pitch}
}

func (p *osdPlane) fill(x, y, w, h int, alpha byte) {
	for row := y; row < y+h; row++ {
		for col := x; col < x+w; col++ {
			at := row*p.pitch + col*4
			p.pixels[at], p.pixels[at+1], p.pixels[at+2], p.pixels[at+3] = byte(col), byte(row), byte(col+row), alpha
			if alpha == 0 {
				p.pixels[at], p.pixels[at+1], p.pixels[at+2] = 0, 0, 0
			}
		}
	}
}

// What a viewer should have: every step-th pixel of every step-th row.
func (p *osdPlane) seen(step int) []byte {
	width, height := p.width/step, p.height/step
	out := make([]byte, width*height*4)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			at := y*step*p.pitch + x*step*4
			if p.pixels[at+3] != 0 {
				copy(out[(y*width+x)*4:], p.pixels[at:at+4])
			}
		}
	}
	return out
}

// osdViewer is the other end: it keeps the picture the scanner's output adds up to.
type osdViewer struct {
	t       *testing.T
	picture []byte
	number  uint32
	bytes   int
}

func (v *osdViewer) take(s *osdScanner, plane *osdPlane) byte {
	v.t.Helper()
	payload, flags, w, h := s.scan(nil, plane.pixels, plane.width, plane.height, plane.pitch)
	frame := append(osdFrameHeader(nil, flags, w, h, v.number, len(payload)), payload...)
	v.number++
	v.bytes = len(frame)
	picture, _, _, err := osdPicture(frame, v.picture)
	if err != nil {
		v.t.Fatal(err)
	}
	v.picture = picture
	return flags
}

func TestScannerReadsOnlyWhereTheHUDIsAndSendsOnlyWhatChanged(t *testing.T) {
	for _, step := range []int{1, 2} {
		plane := newPlane(1920, 1080)
		// Two panels along the bottom and a line of text, as the canopy HUD has.
		plane.fill(0, 860, 480, 220, 200)
		plane.fill(1440, 860, 480, 220, 200)
		plane.fill(780, 800, 300, 40, 255)
		s := &osdScanner{step: step, look: 10}
		v := &osdViewer{t: t}
		all := plane.height / step * plane.width * 4
		if flags := v.take(s, plane); flags != 0 || s.read != all || !bytes.Equal(v.picture, plane.seen(step)) {
			t.Fatalf("step %d: the first picture is not the whole plane (flags %d, read %d of %d)", step, flags, s.read, all)
		}
		whole := v.bytes
		// After that only the panels, the text and what is around them are
		// read, and with nothing changed nothing is sent.
		if flags := v.take(s, plane); flags != osdSame || v.bytes != osdHeader || s.read*100/all > 35 {
			t.Fatalf("step %d: an unchanged picture: flags %d, %d bytes, read %d%% of the plane", step, flags, v.bytes, s.read*100/all)
		}
		t.Logf("step %d: a picture is %d kB whole and reads %d%% of the plane", step, whole/1000, s.read*100/all)
		// A digit changes: a few cells, not the picture.
		plane.fill(1500, 1000, 20, 28, 90)
		if flags := v.take(s, plane); flags != osdDelta || v.bytes > whole/50 || !bytes.Equal(v.picture, plane.seen(step)) {
			t.Fatalf("step %d: one digit sent %d bytes of %d (flags %d)", step, v.bytes, whole, flags)
		}
		t.Logf("step %d: one digit changing sends %d bytes", step, v.bytes)
		// It goes out again: the cell is emptied where it stood alone.
		plane.fill(1500, 1000, 20, 28, 200)
		plane.fill(780, 800, 300, 40, 0)
		if flags := v.take(s, plane); flags != osdDelta || !bytes.Equal(v.picture, plane.seen(step)) {
			t.Fatalf("step %d: a line of text taken away is still shown", step)
		}
		// The panels tilt and slide, a little each picture: nothing is cut
		// off, and nothing of where they were is left behind.
		for i := 1; i <= 6; i++ {
			plane.fill(0, 0, 1920, 1080, 0)
			plane.fill(i*20, 860-i*12, 480, 220, 200)
			plane.fill(1440-i*20, 860+i*4, 480, 220-i*4, 200)
			v.take(s, plane)
			if !bytes.Equal(v.picture, plane.seen(step)) {
				t.Fatalf("step %d: move %d lost part of the HUD or left some behind", step, i)
			}
		}
		// Something new far from all of that - a warning at the top - is not
		// seen until the next look at the whole plane, and whole one picture
		// after that.
		plane.fill(100, 100, 200, 60, 255)
		complete := -1
		for i := 0; i < 12 && complete < 0; i++ {
			v.take(s, plane)
			if bytes.Equal(v.picture, plane.seen(step)) {
				complete = i
			}
		}
		if complete < 0 {
			t.Fatalf("step %d: the new part never arrived whole", step)
		}
		// A viewer that connects now has nothing: it is sent all of it, from
		// what the scanner knows, without reading the whole plane again.
		late := &osdViewer{t: t}
		s.whole = true
		if flags := late.take(s, plane); flags != 0 || !bytes.Equal(late.picture, plane.seen(step)) || s.read*100/all > 50 {
			t.Fatalf("step %d: a new viewer got flags %d after reading %d%% of the plane", step, flags, s.read*100/all)
		}
		// And what is gone is no longer read.
		plane.fill(0, 0, 1920, 1080, 0)
		plane.fill(780, 800, 300, 40, 255)
		for i := 0; i < 12; i++ {
			v.take(s, plane)
		}
		s.since = 1 // not a look at the whole plane
		v.take(s, plane)
		if s.read*100/all > 5 || !bytes.Equal(v.picture, plane.seen(step)) {
			t.Fatalf("step %d: one line of text reads %d%% of the plane", step, s.read*100/all)
		}
	}
}

func TestCellHashSeesContentNotColourUnderNothing(t *testing.T) {
	visible := osdRow(0, 0, 200, 255, 0, 0, 0, 0)
	if osdCellHash(osdRow(0, 0, 0, 0), 1) != 0 || osdCellHash(visible, 1) == 0 {
		t.Fatal("nothing must hash to 0 and something must not")
	}
	// The same pixels one column over are another picture.
	if osdCellHash(visible, 1) == osdCellHash(osdRow(0, 200, 255, 0, 0, 0, 0, 0), 1) {
		t.Fatal("a shifted cell hashes the same")
	}
	// Colour left under a transparent pixel is not content.
	stained := append([]byte(nil), visible...)
	stained[0], stained[1] = 77, 88
	if osdCellHash(stained, 1) != osdCellHash(visible, 1) {
		t.Fatal("colour under a transparent pixel changed the hash")
	}
	// Every other pixel: what is skipped does not count.
	if osdCellHash(osdRow(9, 255, 9, 255), 2) != osdCellHash(osdRow(9, 0, 9, 0), 2) {
		t.Fatal("skipped pixels changed the hash")
	}
}

func TestOSDKeyAction(t *testing.T) {
	keys := map[byte]uint16{'u': keyUp, 'd': keyDown, 'l': keyLeft, 'r': keyRight, 'e': keyEnter, 'b': keyEsc}
	for b := 0; b < 256; b++ {
		code, record, ok := osdKeyAction(byte(b))
		want, isKey := keys[byte(b)]
		switch {
		case isKey && (!ok || record || code != want):
			t.Errorf("%q: code %d, record %v, ok %v; want key %d", b, code, record, ok, want)
		case b == 'c' && (!ok || !record || code != 0):
			t.Errorf("c: code %d, record %v, ok %v; want a recording", code, record, ok)
		case !isKey && b != 'c' && ok:
			t.Errorf("%q asks for something (code %d, record %v)", b, code, record)
		}
		// Every key asked for is one the keyboard has.
		if ok && !record {
			has := false
			for _, k := range virtualKeys {
				has = has || k == code
			}
			if !has {
				t.Errorf("%q presses %d, which the keyboard has not", b, code)
			}
		}
	}
	// kestrel-gnd quits on Q and binds on volume up: never from a viewer.
	for _, k := range virtualKeys {
		if k == 16 || k == 115 {
			t.Errorf("the keyboard has key %d", k)
		}
	}
}

func TestProgramOf(t *testing.T) {
	for cmdline, want := range map[string]string{
		"/usr/bin/kestrel-gnd\x00":             "kestrel-gnd",
		"/usr/bin/kestrel-gnd\x00--no-osd\x00": "kestrel-gnd",
		"kestrel-gnd\x00":                      "kestrel-gnd",
		"sh\x00-c\x00pidof kestrel-gnd\x00":    "sh",
		"/tmp/vrx-rtp.x/rtp\x00osd\x00":        "rtp",
		"":                                     "", // a kernel thread
	} {
		if got := programOf([]byte(cmdline)); got != want {
			t.Errorf("%q: %q, want %q", cmdline, got, want)
		}
	}
}
