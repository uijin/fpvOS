package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

// Bound the raw queue to 64 reads (at most 4 MiB). The capture goroutine
// keeps timestamping reads while the sender is waiting for a frame deadline.
const liveQueueSize = 64

type liveRead struct {
	seq   uint64
	ready time.Time
	data  []byte
}

func readLive(ctx context.Context, src io.Reader, reads chan liveRead) error {
	buf := make([]byte, chunkSize)
	for seq := uint64(0); ctx.Err() == nil; {
		n, err := src.Read(buf)
		if n > 0 {
			read := liveRead{seq, time.Now(), bytes.Clone(buf[:n])}
			seq++
			select {
			case reads <- read:
			default:
				// The receiver must not wait on UDP. Discard the queued
				// backlog and let the consumer detect the sequence break.
				for len(reads) > 0 {
					select {
					case <-reads:
					default:
					}
				}
				reads <- read // sole producer, now at least one free slot
			}
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func capturePaced(ctx context.Context, src io.ReadCloser, s *stream, output *replayOutput) error {
	reads := make(chan liveRead, liveQueueSize)
	done := make(chan error, 1)
	go func() {
		done <- readLive(ctx, src, reads)
		close(reads)
	}()
	err := sendLive(ctx, reads, s, output)
	// A failed write or a stopped SSH session can leave the reader
	// blocked waiting for a camera that is no longer producing data.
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

func sendLive(ctx context.Context, reads <-chan liveRead, s *stream, output *replayOutput) error {
	var start, lastReport time.Time
	var next uint64
	defer output.report("VRX")
	for {
		select {
		case <-ctx.Done():
			return nil
		case read, ok := <-reads:
			if !ok || ctx.Err() != nil {
				return nil
			}
			if start.IsZero() {
				start, lastReport = read.ready, read.ready
				s.started = start
			}
			// A stalled writer can leave stale data even in a short queue.
			// Skip it and resynchronize once a fresh read is available.
			if output.now().Sub(read.ready) > output.buffer.limit+100*time.Millisecond {
				continue
			}
			if read.seq != next {
				fmt.Fprintf(os.Stderr, "VRX queue: skipped_reads=%d, waiting for random access picture\n", read.seq-next)
				// A read can resume between the radio header and its NAL.
				// Require a fresh header before accepting video again.
				s.discard()
				*s = stream{resync: true, rtp: s.rtp, ps: s.ps, stats: s.stats, total: s.total, sent: s.sent,
					startup: startupClock{done: true}, onSent: s.onSent, started: s.started,
					onRate: s.onRate, fps: s.fps}
				output.frame = 0
			}
			next = read.seq + 1
			output.buffer.ready = read.ready
			at := read.ready.Sub(start).Microseconds()
			if err := s.feed(read.data, at, false); err != nil {
				return err
			}
			s.stats.report(at, false)
			if read.ready.Sub(lastReport) >= 5*time.Second || len(output.intervals) >= 2048 {
				output.report("VRX")
				lastReport = read.ready
			}
		}
	}
}
