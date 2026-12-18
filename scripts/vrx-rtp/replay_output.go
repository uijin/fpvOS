package main

import (
	"fmt"
	"io"
	"os"
	"time"
)

// Shared by replay and live paced output. The parser sees the original
// read times, including startup backlog and gaps. A positive fps paces
// complete pictures after the same synchronization and assembly as frame mode.
type replayOutput struct {
	out    io.Writer
	now    func() time.Time
	sleep  func(time.Duration)
	fps    int
	buffer *pictureBuffer

	origin, lastMarker time.Time
	frame              int64
	inPicture          bool
	intervals          []int64
	resets             int
}

// For a file replay the recorded read times stand in for a live queue.
// A deadline may depend on the previous send deadline and the current
// picture's arrival, never on a later picture or on wall-clock lookahead.
type pictureBuffer struct {
	limit           time.Duration
	ready           time.Time
	planned, actual []int64
}

func (b *pictureBuffer) deadline(target time.Time) time.Time {
	if target.Before(b.ready) {
		return b.ready
	}
	if target.Sub(b.ready) > b.limit {
		return b.ready.Add(b.limit)
	}
	return target
}

func (p *replayOutput) waitForPicture() {
	if p.frame == 0 {
		p.origin = p.now()
		if p.buffer != nil {
			p.origin = p.buffer.ready
		}
	}
	// Use an absolute deadline to avoid accumulating rounding and write time.
	due := p.origin.Add(time.Duration(p.frame) * time.Second / time.Duration(p.fps))
	if b := p.buffer; b != nil {
		if bounded := b.deadline(due); !bounded.Equal(due) {
			// Start the next period at the adjusted deadline. A late IDR
			// can then be followed at normal cadence instead of a burst.
			due, p.origin, p.frame = bounded, bounded, 0
		}
		b.planned = append(b.planned, due.Sub(b.ready).Microseconds())
	}
	for {
		now := p.now()
		left := due.Sub(now)
		if left <= 0 {
			if b := p.buffer; b != nil {
				b.actual = append(b.actual, now.Sub(b.ready).Microseconds())
			}
			// Don't send a burst to catch up after a scheduler or I/O stall.
			if -left >= time.Second/(2*time.Duration(p.fps)) {
				p.origin = now
				p.frame = 0
				p.resets++
			}
			break
		}
		// Avoid a single long, coalesced macOS timer near the deadline.
		if left > 2*time.Millisecond {
			left /= 2
		}
		p.sleep(left)
	}
	p.frame++
}

func (p *replayOutput) Write(packet []byte) (int, error) {
	if p.fps > 0 && !p.inPicture {
		p.waitForPicture()
	}
	n, err := p.out.Write(packet)
	if err != nil || n != len(packet) {
		return n, err
	}
	p.inPicture = packet[1]&0x80 == 0
	if !p.inPicture {
		now := p.now()
		if !p.lastMarker.IsZero() {
			p.intervals = append(p.intervals, now.Sub(p.lastMarker).Microseconds())
		}
		p.lastMarker = now
	}
	return n, nil
}

// Measure when the last packet of each picture was written, separately
// from the recorded VRX pipe timestamps and the receiver's display clock.
func (p *replayOutput) report(label string) {
	if b := p.buffer; b != nil && len(b.actual) > 0 {
		var planned, actual int64
		for i, us := range b.actual {
			planned += b.planned[i]
			actual += us
		}
		divisor := float64(len(b.actual)) * 1000
		fmt.Fprintf(os.Stderr, "%s buffer: n=%d limit_ms=%d planned_mean_ms=%.3f planned_max_ms=%.3f "+
			"actual_wait_ms mean=%.3f %s\n", label, len(b.actual), b.limit.Milliseconds(),
			float64(planned)/divisor, float64(maxWait(b.planned))/1000, float64(actual)/divisor, spanSummary(b.actual))
		b.planned, b.actual = b.planned[:0], b.actual[:0]
	}
	if len(p.intervals) == 0 {
		return
	}
	// Two pictures sent close together are as visible as a long gap: a
	// viewer that shows pictures as they come drops the first of them.
	var total int64
	over, under, shortest := 0, 0, p.intervals[0]
	for _, us := range p.intervals {
		total += us
		if us > 30000 {
			over++
		}
		if us < 10000 {
			under++
		}
		if us < shortest {
			shortest = us
		}
	}
	fmt.Fprintf(os.Stderr, "%s output: marker_interval_ms n=%d mean=%.3f %s over_30ms=%d under_10ms=%d min=%.2f clock_resets=%d\n",
		label, len(p.intervals), float64(total)/float64(len(p.intervals))/1000, spanSummary(p.intervals), over, under,
		float64(shortest)/1000, p.resets)
	p.intervals, p.resets = p.intervals[:0], 0
}

func maxWait(waits []int64) int64 {
	var peak int64
	for _, us := range waits {
		if us > peak {
			peak = us
		}
	}
	return peak
}
