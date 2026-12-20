package main

import (
	"encoding/binary"
	"fmt"
	"time"
)

// The receiver's HUD for a viewer that shows the camera's own stream.
//
// kestrel-gnd draws its HUD on a display plane of its own, with an alpha
// channel, and the display lays it over the decoded picture. The stream this
// program forwards is the camera's, so it has no HUD. The osd command reads
// that plane (osd_linux.go) and sends what is drawn on it, for the viewer to
// lay over the video itself.
//
// Reading the plane is the cost: 53 ms of one core for all of a 1920x1080
// plane on the VRX Pro with FFmpeg, 84 ms from here, and any compressor comes
// on top of that (a PNG of one such picture: 1.26 s). A HUD is mostly
// nothing, though. So only where it has something is read (osdScanner), and
// only the runs that have something in them are sent, as they are. USB 2.0
// carries that; it would not carry whole pictures. Taking every other pixel
// instead, which was tried first, costs the small text its strokes.
//
// One picture on the wire, little-endian, over TCP:
//
//	"FOSD", version (3), flags, 0, 0, width u16, height u16, number u32, payload bytes u32
//	then runs until the payload ends: row u16, column u16, pixels u16, and
//	the pixels, four bytes each as the plane has them: blue, green, red,
//	alpha, colour already multiplied by alpha.
//
// A run whose count has osdFill set is that many pixels (the count without
// the bit) all alike, and one pixel follows it instead of all of them. The
// menu lays one faint colour over the whole screen: 9 MB a picture as pixels,
// which USB took more than a second to carry each time the menu opened,
// closed or faded, and some 0.65 MB as these.
//
// A row is cut into cells of osdCell pixels, and no run crosses from one into
// the next. Without a flag the picture is whole: what no run covers is
// transparent. With osdDelta it is the picture before, changed: a run of no
// pixels empties the cell that starts at its column, and the runs after it
// fill that cell again. In flight most pictures differ from the one before
// by a few digits, which is a few cells of some sixty thousand. With osdSame
// there is no payload: nothing changed.
const (
	osdMagic   = "FOSD"
	osdVersion = 3
	osdFill    = 0x8000
	// As many pixels alike are worth a run of their own: it costs ten
	// bytes, and six more for the run that then has to start after it.
	osdFillFrom = 8
	osdSame     = 1
	osdDelta    = 2
	osdHeader   = 20
	// Two runs with this many transparent pixels between them are sent as
	// one: a run's six bytes of header cost more than the four of a pixel.
	osdBridge = 1
)

// osdCell is how wide, in the pixels taken, the cells are that osdScanner
// remembers the plane by. Sixty-four of them span a row.
const osdCell = 32

// appendRuns adds to dst the runs of row that are not transparent. row holds
// source pixels from the column that is taken as column x0; every step-th is
// taken, and counted as it is taken. The cells the runs lie in are set in
// cells.
func appendRuns(dst []byte, y, x0 int, row []byte, step int, cells *uint64) []byte {
	stride := step * 4
	n := len(row) / stride
	for x := 0; x < n; {
		if row[x*stride+3] == 0 {
			x++
			continue
		}
		end, gap := x+1, 0
		for i := x + 1; i < n && gap <= osdBridge; i++ {
			if row[i*stride+3] != 0 {
				end, gap = i+1, 0
			} else {
				gap++
			}
		}
		from := x0 + x
		// The run, cut where enough pixels in a row are alike.
		head := func(a, b, fill int) {
			dst = append(dst, byte(y), byte(y>>8), byte(x0+a), byte((x0+a)>>8), byte(b-a), byte((b-a)>>8|fill>>8))
		}
		pixel := func(i int) uint32 {
			return uint32(row[i*stride]) | uint32(row[i*stride+1])<<8 | uint32(row[i*stride+2])<<16 | uint32(row[i*stride+3])<<24
		}
		plain := func(a, b int) {
			if a == b {
				return
			}
			head(a, b, 0)
			for i := a; i < b; i++ {
				dst = append(dst, row[i*stride:i*stride+4]...)
			}
		}
		pending := x
		for i := x; i < end; {
			alike := i + 1
			for alike < end && pixel(alike) == pixel(i) {
				alike++
			}
			if alike-i >= osdFillFrom {
				plain(pending, i)
				head(i, alike, osdFill)
				dst = append(dst, row[i*stride:i*stride+4]...)
				pending = alike
			}
			i = alike
		}
		plain(pending, end)
		for cell := from / osdCell; cell <= (x0+end-1)/osdCell; cell++ {
			*cells |= 1 << uint(cell)
		}
		x = end
	}
	return dst
}

// osdScanner reads pictures off the plane without reading the plane, and
// sends of them what changed.
//
// The display's memory is slow to read: 84 ms for 1920x1080, whatever is on
// it. A HUD covers a tenth of that, in a few places, and moves little from
// one picture to the next. So the scanner remembers which cells of each row
// had something, and reads those again with the cells beside them and the
// rows above and below: what moved a little is still caught. Every look-th
// picture it also reads every fourth row whole, which finds what is new
// anywhere on the plane; the picture after that has all of it.
//
// It also remembers what each cell held when it was last sent, as a hash, and
// a cell that still holds that is left out of the next picture.
type osdScanner struct {
	step  int // every step-th pixel of every step-th row
	look  int // pictures between two looks at the whole plane
	cells []uint64
	next  []uint64
	sent  []uint64 // by row and cell: what the viewer has there, 0 for nothing
	dirty []uint64 // by row: the cells a sampled row found changed, and their neighbours
	edge  []uint64 // by row: the cells that hold something where the row above does not, or the other way
	row   []byte
	since int
	phase int  // which rows in osdSample are this picture's
	whole bool // the next picture is for a viewer that has none: all of it
	read  int  // bytes read from the plane for the last picture
}

// Reading the display's memory is what a picture costs, and it costs by the
// amount read: 65 ms for all of a 1920x1080 plane on the VRX Pro, thirty times
// what ordinary memory takes. So of the rows that may hold something only
// every osdSample-th is read, a different one each picture, and the others
// only where one of those shows a change: around it, osdNear rows up and down
// and a cell to either side. A HUD's digits and bars are taller than that,
// so a change is all there in the picture that finds it. What changes on
// fewer rows than osdSample, between the rows read, waits until its rows
// are: three pictures at most.
//
// osdNear is more than osdSample because a shape that moves by a row or two
// changes rows next to it that were nothing before: up to osdSample-1 rows
// from the nearest row read inside the shape, and as many again beyond it.
//
// A plain shape that slides up or down by less than osdSample rows changes
// nothing but the rows at its upper and lower edge, which may all lie
// between the rows read: a strip of it would stay behind, or be missing, for
// a picture or three. So the rows at such an edge, osdSample-1 to either
// side of it, are read every time. Under a menu, which dims the whole
// screen, there are no edges and a quarter of the plane is read; a HUD of
// small text is mostly edges and saves less.
const (
	osdSample = 4
	osdNear   = 6
)

// lookNow makes the next picture a look at the whole plane: something new
// is expected anywhere on it, as when a key was pressed for the menu.
func (s *osdScanner) lookNow() { s.since = s.look }

// How many rows above and below a cell that had something are read too.
const osdReach = 32

// osdCellHash is a cell's content: 0 for nothing to see, and otherwise a
// number that two different contents share once in 2^64 times. What is
// transparent counts as nothing whatever colour it has.
func osdCellHash(cell []byte, step int) uint64 {
	const prime = 1099511628211
	stride := step * 4
	hash, seen := uint64(14695981039346656037), false
	for at := 0; at+4 <= len(cell); at += stride {
		var pixel uint64
		if cell[at+3] != 0 {
			pixel = uint64(cell[at]) | uint64(cell[at+1])<<8 | uint64(cell[at+2])<<16 | uint64(cell[at+3])<<24
			seen = true
		}
		hash = (hash ^ pixel) * prime
	}
	if !seen {
		return 0
	}
	if hash == 0 {
		hash = 1
	}
	return hash
}

// osdCellFull: no pixel of the cell is transparent, so its runs cover it.
func osdCellFull(cell []byte, step int) bool {
	for at := 3; at < len(cell); at += step * 4 {
		if cell[at] == 0 {
			return false
		}
	}
	return true
}

// scan reads one picture. flags says how it is to be taken: 0 whole, osdDelta
// as changes to the one before, osdSame (with no payload) unchanged.
func (s *osdScanner) scan(dst, pixels []byte, w, h, pitch int) (payload []byte, flags byte, width, height int) {
	width, height = w/s.step, h/s.step
	columns := (width + osdCell - 1) / osdCell
	unknown := len(s.cells) != height || len(s.sent) != height*columns
	if unknown {
		// Nothing is known of this plane yet: all of it is read, once.
		s.cells, s.next = make([]uint64, height), make([]uint64, height)
		s.sent = make([]uint64, height*columns)
		s.dirty, s.edge = make([]uint64, height), make([]uint64, height)
		s.since = 0
		s.whole = true
	}
	if len(s.row) < w*4 {
		s.row = make([]byte, w*4)
	}
	looking := s.since >= s.look
	if looking {
		s.since = 0
	}
	s.since++
	s.read = 0
	whole := s.whole
	s.whole = false
	if whole {
		// The viewer has nothing: every cell known to hold something is
		// read and sent, as if none had been.
		for i := range s.sent {
			s.sent[i] = 0
		}
	}
	everything := ^uint64(0) >> uint(64-columns)
	// The cells of row y that may hold something: those that did, a cell to
	// either side, and osdReach rows up and down.
	near := func(y int) uint64 {
		var wanted uint64
		low, high := y-osdReach, y+osdReach
		if low < 0 {
			low = 0
		}
		if high >= height {
			high = height - 1
		}
		for k := low; k <= high; k++ {
			wanted |= s.cells[k]
		}
		return (wanted | wanted<<1 | wanted>>1) & everything
	}
	// readRow reads the wanted cells of row y and adds to dst those that
	// are not what the viewer has. found: the cells that hold something.
	readRow := func(y int, wanted uint64) (found, changed uint64) {
		for cell := 0; cell < columns; {
			if wanted&(1<<uint(cell)) == 0 {
				cell++
				continue
			}
			end := cell + 1
			for end < columns && wanted&(1<<uint(end)) != 0 {
				end++
			}
			from, to := cell*osdCell, end*osdCell
			if to > width {
				to = width
			}
			// One copy out of the display's memory, then the pixels are
			// picked from the copy.
			at := y*s.step*pitch + from*s.step*4
			part := s.row[:(to-from)*s.step*4]
			copy(part, pixels[at:at+len(part)])
			s.read += len(part)
			for c := cell; c < end; c++ {
				begin, stop := (c-cell)*osdCell*s.step*4, (c+1-cell)*osdCell*s.step*4
				if stop > len(part) {
					stop = len(part)
				}
				now := osdCellHash(part[begin:stop], s.step)
				if now != 0 {
					found |= 1 << uint(c)
				}
				if now == s.sent[y*columns+c] {
					continue
				}
				changed |= 1 << uint(c)
				s.sent[y*columns+c] = now
				x := c * osdCell
				// What the viewer has in the cell goes first, unless the
				// runs that follow leave none of it.
				if !whole && (now == 0 || !osdCellFull(part[begin:stop], s.step)) {
					dst = append(dst, byte(y), byte(y>>8), byte(x), byte(x>>8), 0, 0)
				}
				if now != 0 {
					var ignored uint64
					dst = appendRuns(dst, y, x, part[begin:stop], s.step, &ignored)
				}
			}
			cell = end
		}
		return found, changed
	}
	if unknown || whole {
		// All of what may hold something: the picture has to be whole.
		for y := 0; y < height; y++ {
			wanted := near(y)
			if unknown || looking && y%osdSample == 0 {
				wanted = everything
			}
			s.next[y], _ = readRow(y, wanted)
		}
	} else {
		phase := s.phase
		s.phase = (s.phase + 1) % osdSample
		for y := 0; y < height; y++ {
			above := uint64(0)
			if y > 0 {
				above = s.cells[y-1]
			}
			differs := s.cells[y] ^ above
			s.edge[y] = (differs | differs<<1 | differs>>1) & everything
		}
		for y := 0; y < height; y++ {
			s.dirty[y] = 0
			if (y+phase)%osdSample != 0 {
				continue
			}
			wanted := near(y)
			if looking {
				wanted = everything
			}
			var changed uint64
			s.next[y], changed = readRow(y, wanted)
			s.dirty[y] = (changed | changed<<1 | changed>>1) & everything
		}
		for y := 0; y < height; y++ {
			if (y+phase)%osdSample == 0 {
				continue
			}
			var wanted uint64
			low, high := y-osdNear, y+osdNear
			if low < 0 {
				low = 0
			}
			if high >= height {
				high = height - 1
			}
			for k := low; k <= high; k++ {
				wanted |= s.dirty[k]
			}
			// An edge between rows k-1 and k: the rows it may have moved
			// across are k-(osdSample-1) to k+(osdSample-2).
			for k := y - (osdSample - 2); k <= y+osdSample-1; k++ {
				if k >= 0 && k < height {
					wanted |= s.edge[k]
				}
			}
			s.next[y] = s.cells[y]
			if wanted != 0 {
				found, _ := readRow(y, wanted)
				s.next[y] = s.cells[y]&^wanted | found
			}
		}
	}
	s.cells, s.next = s.next, s.cells
	switch {
	case whole:
		return dst, 0, width, height
	case len(dst) == 0:
		return dst, osdSame, width, height
	}
	return dst, osdDelta, width, height
}

func osdFrameHeader(dst []byte, flags byte, width, height int, number uint32, payload int) []byte {
	dst = append(dst, osdMagic...)
	dst = append(dst, osdVersion, flags, 0, 0)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(width))
	dst = binary.LittleEndian.AppendUint16(dst, uint16(height))
	dst = binary.LittleEndian.AppendUint32(dst, number)
	return binary.LittleEndian.AppendUint32(dst, uint32(payload))
}

// osdPicture is a picture as a viewer puts it together: width*height pixels
// of four bytes, from the frame and the picture before it (nil: none).
func osdPicture(frame, previous []byte) (pixels []byte, width, height int, err error) {
	if len(frame) < osdHeader || string(frame[:4]) != osdMagic || frame[4] != osdVersion {
		return nil, 0, 0, fmt.Errorf("not an OSD picture")
	}
	le := binary.LittleEndian
	width, height = int(le.Uint16(frame[8:])), int(le.Uint16(frame[10:]))
	payload := frame[osdHeader:]
	if int(le.Uint32(frame[16:])) != len(payload) {
		return nil, 0, 0, fmt.Errorf("OSD picture: %d bytes of runs, %d said", len(payload), le.Uint32(frame[16:]))
	}
	changes := frame[5]&(osdSame|osdDelta) != 0
	if changes && len(previous) != width*height*4 {
		return nil, 0, 0, fmt.Errorf("OSD picture: changes to none before")
	}
	pixels = make([]byte, width*height*4)
	if changes {
		copy(pixels, previous)
	}
	for len(payload) > 0 {
		if len(payload) < 6 {
			return nil, 0, 0, fmt.Errorf("OSD picture: a run cut short")
		}
		y, x, n := int(le.Uint16(payload)), int(le.Uint16(payload[2:])), int(le.Uint16(payload[4:]))
		payload = payload[6:]
		if n&osdFill != 0 {
			// So many pixels like the one that follows.
			n &^= osdFill
			if n == 0 || y >= height || x+n > width || len(payload) < 4 {
				return nil, 0, 0, fmt.Errorf("OSD picture: a run of like pixels outside it")
			}
			for i := 0; i < n; i++ {
				copy(pixels[(y*width+x+i)*4:], payload[:4])
			}
			payload = payload[4:]
			continue
		}
		if y >= height || x+n > width || len(payload) < n*4 {
			return nil, 0, 0, fmt.Errorf("OSD picture: a run outside it")
		}
		if n == 0 {
			// The cell that starts here is emptied.
			end := x + osdCell
			if end > width {
				end = width
			}
			for i := (y*width + x) * 4; i < (y*width+end)*4; i++ {
				pixels[i] = 0
			}
			continue
		}
		copy(pixels[(y*width+x)*4:], payload[:n*4])
		payload = payload[n*4:]
	}
	return pixels, width, height, nil
}

// osdWait is how long after a picture of so many bytes the next one may go:
// no more than fps a second, and no more than budget bytes a second. A HUD in
// flight is small and gets its rate. A screen that fills the plane - the idle
// screen with its background - is slowed down instead of filling the link the
// video is on.
func osdWait(bytes, fps, budget int) time.Duration {
	wait := time.Second / time.Duration(fps)
	if byBudget := time.Duration(bytes) * time.Second / time.Duration(budget); byBudget > wait {
		wait = byBudget
	}
	return wait
}
