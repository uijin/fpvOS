package main

import (
	"fmt"
	"os"
	"sort"
)

// 'at' is the reader's monotonic time, not the air unit's capture clock.
// Report intervals within each clock domain, never subtract across them.
type stats struct {
	spans, periods                                         []int64
	slices, multi, same, flagged, gaps, bad, dropped, sent int
	early, backlog                                         int
	sendSpans                                              []int64
	previousSent                                           header
	previousLast                                           int64
	idrIntervals, otherIntervals                           []int64
	previous                                               header
	lastReport                                             int64
}

// Compare consecutive camera IDs only. Resume gaps and the first picture
// after a seek cannot be attributed to the size of the current picture.
func (s *stats) sentPicture(p *picture) {
	s.sent++
	s.sendSpans = append(s.sendSpans, p.last-p.first)
	if p.earlyData && p.last > p.first {
		s.early++
	}
	if p.header.valid && s.previousSent.valid && p.header.id-s.previousSent.id == 1 {
		interval := p.last - s.previousLast
		if p.kind == 19 || p.kind == 20 {
			s.idrIntervals = append(s.idrIntervals, interval)
		} else {
			s.otherIntervals = append(s.otherIntervals, interval)
		}
	}
	s.previousSent, s.previousLast = p.header, p.last
}

func reportIntervals(kind string, intervals []int64) {
	if len(intervals) == 0 {
		return
	}
	over := 0
	for _, us := range intervals {
		if us > 30000 {
			over++
		}
	}
	fmt.Fprintf(os.Stderr, "VRX pipe: %s last_slice_interval_ms n=%d over_30ms=%d %s\n",
		kind, len(intervals), over, spanSummary(intervals))
}

func (s *stats) observe(h header, count int, first, last int64) {
	s.spans = append(s.spans, last-first)
	s.slices += count
	if count > 1 {
		s.multi++
		if first == last {
			s.same++
		}
	}
	if h.valid && s.previous.valid {
		if h.id-s.previous.id != 1 {
			s.gaps++
		} else if delta := h.capture - s.previous.capture; delta > 0 && delta < 1000000 {
			s.periods = append(s.periods, int64(delta))
		}
	}
	s.previous = h
}

func (s *stats) report(at int64, force bool) {
	if !force && at-s.lastReport < 5000000 && len(s.spans) < 2048 {
		return
	}
	n := len(s.spans)
	if n == 0 && !force && s.bad+s.dropped == 0 {
		return
	}
	if n != 0 || s.bad+s.dropped != 0 {
		fmt.Fprintf(os.Stderr, "VRX pipe: frames=%d slices=%d numbered=%d multi=%d same-read=%d/%d "+
			"span_ms %s gaps=%d bad=%d dropped=%d sent=%d early=%d backlog_starts=%d",
			n, s.slices, s.flagged, s.multi, s.same, s.multi, spanSummary(s.spans), s.gaps, s.bad, s.dropped, s.sent, s.early, s.backlog)
		if len(s.sendSpans) > 0 {
			fmt.Fprintf(os.Stderr, " sent_span_ms %s", spanSummary(s.sendSpans))
		}
		if len(s.periods) > 0 {
			sort.Slice(s.periods, func(i, j int) bool { return s.periods[i] < s.periods[j] })
			fmt.Fprintf(os.Stderr, " camera_ms_p50=%.2f", float64(s.periods[len(s.periods)/2])/1000)
		}
		fmt.Fprintln(os.Stderr)
		reportIntervals("IDR", s.idrIntervals)
		reportIntervals("other", s.otherIntervals)
	}
	*s = stats{lastReport: at, previous: s.previous, previousSent: s.previousSent, previousLast: s.previousLast}
}

func spanSummary(spans []int64) string {
	if len(spans) == 0 {
		return "n/a"
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i] < spans[j] })
	ms := func(i int) float64 { return float64(spans[(len(spans)-1)*i/100]) / 1000 }
	return fmt.Sprintf("p50=%.2f p90=%.2f p95=%.2f max=%.2f", ms(50), ms(90), ms(95), ms(100))
}
