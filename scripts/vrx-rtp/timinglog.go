package main

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A live session can keep the timing of every picture it forwards, without
// the video: when the picture was complete, its camera stamp, and when its
// last packet had been written. Timing mode reads this in place of a
// recording, so a flight watched in QGroundControl can be studied afterwards.
//
//	FPVTIMING1
//	<arrival us> <camera stamp us, 32 bit> <1 for a keyframe> <bytes> <sent us>
//
// Both times count from the first read of the capture.

const timingMagic = "FPVTIMING1\n"

// At 60 fps this is half an hour that could not be written out.
const timingBacklog = 100000

type timingLog struct {
	mu      sync.Mutex
	out     io.Writer
	started bool
	rows    []byte
	held    int
	lost    int
}

// record never waits for out: the sender calls it between pictures.
func (l *timingLog) record(p *picture, sent time.Duration) {
	key := 0
	if p.kind >= 16 && p.kind <= 21 {
		key = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held >= timingBacklog {
		l.lost++
		return
	}
	l.rows = strconv.AppendInt(l.rows, p.last, 10)
	l.rows = append(l.rows, '\t')
	l.rows = strconv.AppendUint(l.rows, uint64(p.header.capture), 10)
	l.rows = append(l.rows, '\t', byte('0'+key), '\t')
	l.rows = strconv.AppendInt(l.rows, int64(p.size), 10)
	l.rows = append(l.rows, '\t')
	l.rows = strconv.AppendInt(l.rows, sent.Microseconds(), 10)
	l.rows = append(l.rows, '\n')
	l.held++
}

// flush writes what has been recorded. A stopped session loses at most the
// rows since the last call.
func (l *timingLog) flush() error {
	l.mu.Lock()
	rows := l.rows
	l.rows, l.held = nil, 0
	header := !l.started
	l.started = true
	l.mu.Unlock()
	if header {
		rows = append([]byte(timingMagic), rows...)
	}
	if len(rows) == 0 {
		return nil
	}
	_, err := l.out.Write(rows)
	return err
}

// every flushes on a timer until stop is closed, then once more.
func (l *timingLog) every(interval time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if l.flush() != nil {
				return
			}
		case <-stop:
			l.flush()
			return
		}
	}
}

// readTimingLog returns the pictures of a timing log, after its first line.
// A last line cut short by the end of the session is left out.
func readTimingLog(r io.Reader) (recording, error) {
	var rec recording
	var clock cameraClock
	lines := bufio.NewReader(r)
	for n := 2; ; n++ {
		line, err := lines.ReadString('\n')
		if err == io.EOF {
			if len(rec.pictures) < 2 {
				return rec, fmt.Errorf("timing log has %d pictures", len(rec.pictures))
			}
			return rec, nil
		}
		if err != nil {
			return rec, err
		}
		var v [5]int64
		fields := strings.Fields(line)
		if len(fields) != len(v) {
			return rec, fmt.Errorf("timing log line %d: %d fields", n, len(fields))
		}
		for i, field := range fields {
			if v[i], err = strconv.ParseInt(field, 10, 64); err != nil || v[i] < 0 {
				return rec, fmt.Errorf("timing log line %d: %q", n, field)
			}
		}
		at, sent := time.Duration(v[0])*time.Microsecond, time.Duration(v[4])*time.Microsecond
		if k := len(rec.pictures); v[1] > 0xffffffff || sent < at || (k > 0 && at < rec.pictures[k-1].at) {
			return rec, fmt.Errorf("timing log line %d: times out of order", n)
		}
		rec.pictures = append(rec.pictures, arrival{at, clock.since(uint32(v[1])), v[2] == 1})
		rec.sent = append(rec.sent, sent)
	}
}
