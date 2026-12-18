package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

// Spread mode: the paced rule, except that pictures which arrive while one
// is waiting share the time left. The paced rule holds each picture to its
// own limit, so two that arrive together behind a late keyframe can leave
// a few milliseconds apart, and a viewer that shows pictures as they come
// drops the first of them.
//
// The paced sender waits inside the packet writer, where it cannot see what
// arrives meanwhile. Here whole pictures are queued as packets, and one loop
// both takes in reads and sends what is due.

// spreadDue is when to send the first of the pictures that arrived at these
// times, after the previous one went at prev. Arrivals later than the
// answer do not change it: they are not known yet. planSpread and the live
// sender both use it.
func spreadDue(prev time.Duration, first bool, arrived []time.Duration, period, limit time.Duration) time.Duration {
	return spreadDueEased(prev, first, arrived, period, limit, 0, 0)
}

// spreadDueEased is spreadDue behind a picture that went out late: the first
// of those waiting may be held extra longer than limit, and each one after
// it step less, which is what it will be allowed when its own turn comes.
func spreadDueEased(prev time.Duration, first bool, arrived []time.Duration, period, limit, extra, step time.Duration) time.Duration {
	if first {
		return arrived[0]
	}
	held := func(j int) time.Duration { return limit + maxDuration(0, extra-time.Duration(j)*step) }
	now := maxDuration(prev, arrived[0])
	due := maxDuration(now, minDuration(prev+period, arrived[0]+held(0)))
	for j := 1; j < len(arrived) && arrived[j] <= due; j++ {
		now = maxDuration(now, arrived[j])
		slot := (arrived[j] + held(j) - prev) / time.Duration(j+1)
		due = maxDuration(now, minDuration(due, prev+slot))
	}
	return due
}

// How much of a late picture's delay each one behind it makes up.
func spreadEase(period time.Duration) time.Duration { return period / 6 }

// A picture older than this when its turn comes is a stall, not jitter.
const spreadStale = 100 * time.Millisecond

// QGroundControl closes and reopens its UDP port when it restarts its video
// receiver, as it does on the first packets after a while without video. The
// VRX then gets "connection refused" on its next write. That is not the end
// of a session unless it goes on for this long.
const spreadRefused = 10 * time.Second

// The refusal comes back about a millisecond after a datagram went out, so a
// whole keyframe can be written to a closed port before the next write
// fails. One picture sent says nothing: the port is open again once nothing
// has been refused for this long.
const spreadAccepted = 2 * time.Second

type spreadPicture struct {
	packets [][]byte
	ready   time.Duration // complete, from the first read
	meta    picture       // for the timing log, without its NALs
	noted   bool
}

// spreadSender is the RTP writer in spread mode. Write queues, send writes.
type spreadSender struct {
	out           *replayOutput // writes and measures. It never waits: fps is 0
	period, limit time.Duration
	log           *timingLog

	base        time.Time     // the first read
	ready       time.Duration // of the read being parsed
	current     [][]byte
	queue       []spreadPicture
	prev        time.Duration
	extra       time.Duration // beyond limit, for the pictures behind one that went out late
	started     bool
	scratch     []time.Duration
	refused     time.Time // since when the viewer's port has been closed
	lastRefused time.Time
}

// closed reports whether a failed write is the viewer's port being closed
// for a moment. The picture it interrupted is lost.
func (q *spreadSender) closed(err error, now time.Time) bool {
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return false
	}
	if q.refused.IsZero() {
		q.refused = now
		fmt.Fprintln(os.Stderr, "Viewer's UDP port is closed. Trying again at each keyframe...")
	}
	q.lastRefused = now
	return now.Sub(q.refused) < spreadRefused
}

func (q *spreadSender) Write(packet []byte) (int, error) {
	q.current = append(q.current, bytes.Clone(packet))
	if packet[1]&0x80 != 0 {
		q.queue = append(q.queue, spreadPicture{packets: q.current, ready: q.ready})
		q.current = nil
	}
	return len(packet), nil
}

// note is the stream's observer: it runs as a picture's last packet is queued.
func (q *spreadSender) note(p *picture) {
	if n := len(q.queue); n > 0 && !q.queue[n-1].noted {
		q.queue[n-1].meta, q.queue[n-1].noted = *p, true
		q.queue[n-1].meta.nals = nil
	}
}

func (q *spreadSender) due() time.Duration {
	q.scratch = q.scratch[:0]
	for _, p := range q.queue {
		q.scratch = append(q.scratch, p.ready)
	}
	return spreadDueEased(q.prev, !q.started, q.scratch, q.period, q.limit, q.extra, spreadEase(q.period))
}

// send writes the first queued picture. now is when the caller woke for it.
func (q *spreadSender) send(now time.Time, due time.Duration) error {
	head := q.queue[0]
	q.queue = q.queue[1:]
	for _, packet := range head.packets {
		if _, err := q.out.Write(packet); err != nil {
			return err
		}
	}
	at := now.Sub(q.base)
	q.out.buffer.planned = append(q.out.buffer.planned, (due - head.ready).Microseconds())
	q.out.buffer.actual = append(q.out.buffer.actual, (at - head.ready).Microseconds())
	if q.log != nil && head.noted {
		q.log.record(&head.meta, q.out.now().Sub(q.base))
	}
	if !q.refused.IsZero() && now.Sub(q.lastRefused) >= spreadAccepted {
		fmt.Fprintf(os.Stderr, "Viewer's UDP port is open again, after %.1f s\n", q.lastRefused.Sub(q.refused).Seconds())
		q.refused = time.Time{}
	}
	// A stall: woken late, or held up between the packets (15 ms once in the
	// flight of 2026-12-18, the wake on time). Carry on from when the picture
	// really went. The pictures behind it have used up their own limits by
	// then and would follow at once, so they may wait that much longer, by
	// at most a period, and the lateness is made up a sixth of a period a
	// picture: no burst to catch up.
	if late := q.out.now().Sub(q.base) - due; late >= q.period/2 {
		q.prev = due + late
		q.extra = minDuration(late, q.period)
		q.out.resets++
	} else {
		q.prev = due
		q.extra = maxDuration(0, q.extra-spreadEase(q.period))
	}
	q.started = true
	return nil
}

// readSource hands over reads in arrival order.
type readSource interface {
	now() time.Time
	// next returns a read that arrived by the deadline, waiting for one
	// until then, or without limit when bounded is false. ok is false at
	// the deadline. closed: there will be no more.
	next(ctx context.Context, deadline time.Time, bounded bool) (read liveRead, ok, closed bool, err error)
	// wait returns at t.
	wait(t time.Time)
}

// The capture goroutine's queue.
type liveSource struct{ reads <-chan liveRead }

func (l liveSource) now() time.Time { return time.Now() }

func (l liveSource) wait(t time.Time) { time.Sleep(time.Until(t)) }

func (l liveSource) next(ctx context.Context, deadline time.Time, bounded bool) (liveRead, bool, bool, error) {
	var timeout <-chan time.Time
	if bounded {
		left := time.Until(deadline)
		if left <= 0 {
			select {
			case read, open := <-l.reads:
				return read, open, !open, nil
			default:
				return liveRead{}, false, ctx.Err() != nil, nil
			}
		}
		timer := time.NewTimer(left)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-ctx.Done():
		return liveRead{}, false, true, nil
	case read, open := <-l.reads:
		return read, open, !open, nil
	case <-timeout:
		return liveRead{}, false, false, nil
	}
}

// A recording, each read handed over at its recorded time.
type replaySource struct {
	r         io.Reader
	clock     func() time.Time
	sleep     func(time.Duration)
	start     time.Time
	seq       uint64
	at        int64
	data      []byte
	have, end bool
}

func newReplaySource(r io.Reader, clock func() time.Time, sleep func(time.Duration)) (*replaySource, error) {
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || string(head) != magic {
		return nil, fmt.Errorf("expected FPVRAW1 recording")
	}
	return &replaySource{r: r, clock: clock, sleep: sleep, start: clock()}, nil
}

func (p *replaySource) now() time.Time { return p.clock() }

func (p *replaySource) wait(t time.Time) {
	for {
		left := t.Sub(p.clock())
		if left <= 0 {
			return
		}
		// Avoid a single long, coalesced macOS timer near the deadline.
		if left > 2*time.Millisecond {
			left /= 2
		}
		p.sleep(left)
	}
}

func (p *replaySource) next(ctx context.Context, deadline time.Time, bounded bool) (liveRead, bool, bool, error) {
	if ctx.Err() != nil {
		return liveRead{}, false, true, nil
	}
	if !p.have && !p.end {
		var h [12]byte
		if _, err := io.ReadFull(p.r, h[:]); err != nil {
			return liveRead{}, false, true, fmt.Errorf("incomplete sample: %w", err)
		}
		at, n := int64(binary.BigEndian.Uint64(h[:])), binary.BigEndian.Uint32(h[8:])
		if n > chunkSize || at < p.at || at > 300000000 {
			return liveRead{}, false, true, fmt.Errorf("invalid capture record")
		}
		p.at, p.data = at, make([]byte, n)
		if _, err := io.ReadFull(p.r, p.data); err != nil {
			return liveRead{}, false, true, fmt.Errorf("short capture chunk: %w", err)
		}
		p.have, p.end = n > 0, n == 0
	}
	if !p.have {
		return liveRead{}, false, true, nil
	}
	ready := p.start.Add(time.Duration(p.at) * time.Microsecond)
	if bounded && ready.After(deadline) {
		p.wait(deadline)
		return liveRead{}, false, false, nil
	}
	p.wait(ready)
	p.have = false
	p.seq++
	return liveRead{p.seq - 1, ready, p.data}, true, false, nil
}

// sendSpread parses reads into q's queue and sends each picture when due.
// flush: at the end of a recording, finish the last picture and send what
// is queued. A live session that ends has nobody left to send to.
func sendSpread(ctx context.Context, src readSource, s *stream, q *spreadSender, flush bool, label string) error {
	var next uint64
	var lastReport time.Time
	var at int64
	defer func() { q.out.report(label) }()
	for {
		var deadline time.Time
		var due time.Duration
		waiting := len(q.queue) > 0
		if waiting {
			due = q.due()
			deadline = q.base.Add(due)
		}
		read, ok, closed, err := src.next(ctx, deadline, waiting)
		switch {
		case err != nil:
			return err
		case ok:
			if q.base.IsZero() {
				q.base, lastReport = read.ready, read.ready
				s.started = q.base
			}
			// A stalled writer can leave stale data even in a short queue.
			// Skip it and resynchronize once a fresh read is available.
			if src.now().Sub(read.ready) > q.limit+spreadStale {
				continue
			}
			if read.seq != next {
				fmt.Fprintf(os.Stderr, "VRX queue: skipped_reads=%d, waiting for random access picture\n", read.seq-next)
				s.discard()
				*s = stream{resync: true, rtp: s.rtp, ps: s.ps, stats: s.stats, total: s.total, sent: s.sent,
					startup: startupClock{done: true}, onSent: s.onSent, started: s.started,
					onRate: s.onRate, fps: s.fps}
				q.current = nil
			}
			next = read.seq + 1
			q.ready = read.ready.Sub(q.base)
			at = q.ready.Microseconds()
			if err := s.feed(read.data, at, false); err != nil {
				return err
			}
			s.stats.report(at, false)
			if read.ready.Sub(lastReport) >= 5*time.Second || len(q.out.intervals) >= 2048 {
				q.out.report(label)
				lastReport = read.ready
			}
		case closed:
			if !flush || ctx.Err() != nil {
				return nil
			}
			if err := s.feed(nil, at, true); err != nil {
				return err
			}
			s.stats.report(at, true)
			for len(q.queue) > 0 {
				due = q.due()
				src.wait(q.base.Add(due))
				if err := q.send(src.now(), due); err != nil {
					return err
				}
			}
			return nil
		default:
			// The deadline, and nothing arrived that would change it.
			now := src.now()
			if now.Sub(q.base)-q.queue[0].ready > q.limit+spreadStale {
				// Too old to be worth showing, and what follows it may be
				// as old. Start again from the next keyframe.
				fmt.Fprintf(os.Stderr, "VRX queue: %d stale pictures dropped, waiting for random access picture\n", len(q.queue))
				q.queue, s.keyed = nil, false
				continue
			}
			if err := q.send(now, due); err != nil {
				if !q.closed(err, now) {
					return err
				}
				// Part of a picture went out. Nothing after it can be shown
				// before the next keyframe.
				q.queue, q.current, s.keyed = nil, nil, false
				if s.rtp != nil {
					s.rtp.pending = 0
				}
			}
		}
	}
}

// captureSpread is capturePaced for spread mode.
func captureSpread(ctx context.Context, src io.ReadCloser, s *stream, q *spreadSender) error {
	reads := make(chan liveRead, liveQueueSize)
	done := make(chan error, 1)
	go func() {
		done <- readLive(ctx, src, reads)
		close(reads)
	}()
	err := sendSpread(ctx, liveSource{reads}, s, q, false, "VRX")
	src.Close()
	readErr := <-done
	if err != nil {
		return err
	}
	if ctx.Err() == nil {
		return fmt.Errorf("VRX capture ended: %w", readErr)
	}
	return nil
}
