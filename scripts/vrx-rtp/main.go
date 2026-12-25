// Experimental VRX-side HEVC probe and USB sender, also built for host replay.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const magic = "FPVRAW1\n"
const chunkSize = 65536
const recordLimit = 32 << 20

// Length-prefixed datagrams for offline decoding without a UDP socket.
type packetPipe struct{ io.Writer }

func (p packetPipe) Write(data []byte) (int, error) {
	if err := binary.Write(p.Writer, binary.BigEndian, uint16(len(data))); err != nil {
		return 0, err
	}
	return p.Writer.Write(data)
}

func recordChunk(w io.Writer, at int64, data []byte) error {
	var h [12]byte
	binary.BigEndian.PutUint64(h[:], uint64(at))
	binary.BigEndian.PutUint32(h[8:], uint32(len(data)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func replay(r io.Reader, s *stream, output *replayOutput) error {
	buf := make([]byte, chunkSize)
	if _, err := io.ReadFull(r, buf[:len(magic)]); err != nil || string(buf[:len(magic)]) != magic {
		return fmt.Errorf("expected FPVRAW1 recording")
	}
	var last int64
	var start time.Time
	if output != nil {
		start = output.now()
	}
	for {
		var h [12]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return fmt.Errorf("incomplete sample: %w", err)
		}
		at := int64(binary.BigEndian.Uint64(h[:]))
		n := binary.BigEndian.Uint32(h[8:])
		if n > chunkSize || at < last || at > 300000000 {
			return fmt.Errorf("invalid capture record")
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return fmt.Errorf("short capture chunk: %w", err)
		}
		if output != nil {
			ready := start.Add(time.Duration(at) * time.Microsecond)
			if output.buffer != nil {
				// Each picture completed by this read has the same earliest
				// send time, even when several arrive in a single chunk.
				output.buffer.ready = ready
			} else if output.fps == 0 {
				output.sleep(ready.Sub(output.now()))
			}
		}
		if err := s.feed(buf[:n], at, n == 0); err != nil {
			return err
		}
		s.stats.report(at, n == 0)
		if n == 0 {
			return nil
		}
		last = at
	}
}

// A connected UDP socket may report a closed local port on the *next*
// write. Retrying just that datagram would lose part of the first IDR.
// Only restart while no complete picture has been sent.
func replayQGC(f io.ReadSeeker, s *stream, output *replayOutput) error {
	const delay = 500 * time.Millisecond
	deadline := output.now().Add(10 * time.Second)
	waiting := false
	for {
		err := replay(f, s, output)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return err
		}
		if s.sent != 0 || output.now().Add(delay).After(deadline) {
			return fmt.Errorf("check QGroundControl's UDP H.265 listener on 0.0.0.0:5600: %w", err)
		}
		if !waiting {
			fmt.Fprintln(os.Stderr, "Waiting for QGroundControl to listen on UDP 5600. Retrying from the first keyframe...")
			waiting = true
		}
		output.sleep(delay)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		// Start a new RTP session and exclude failed attempts from the
		// playback clock and the in-flight buffer measurements.
		rtp, err := newSender(output, int(s.rtp.fps))
		if err != nil {
			return err
		}
		*s = stream{early: s.early, rtp: rtp, onRate: s.onRate, fps: s.fps}
		*output = replayOutput{out: output.out, fps: output.fps, now: output.now, sleep: output.sleep, buffer: output.buffer}
		if b := output.buffer; b != nil {
			*b = pictureBuffer{limit: b.limit}
		}
	}
}

// The Mac keeps stdin open until playback stops. Use a separate process group
// so a stop also interrupts cat/usleep and runs the capture script's EXIT trap.
func capture(script string, s *stream, seconds int, record bool, paced *replayOutput, spread *spreadSender, finePoll bool) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	if finePoll {
		// The script reads its dump file through this binary (follow.go).
		self, err := os.Executable()
		if err != nil {
			return err
		}
		cmd.Env = append(os.Environ(), "VRX_FOLLOW="+self)
		fmt.Fprintln(os.Stderr, "Capture: reading the dump file every 1 ms")
	}
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	r, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() { cancel(); cmd.Wait() }()
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	if spread != nil {
		return captureSpread(ctx, r, s, spread)
	}
	if paced != nil {
		return capturePaced(ctx, r, s, paced)
	}

	// Keep the default short probe isolated from SSH traffic. For longer
	// recordings, timestamp each read here and drain batches independently.
	var sample bytes.Buffer
	var upload *sampleUpload
	if record {
		sample.WriteString(magic)
		if seconds > 10 {
			upload = startUpload(os.Stdout)
			defer upload.stop()
			fmt.Fprintf(os.Stderr, "Recording %ds over USB/SSH to the Mac\n", seconds)
		}
	}
	buf := make([]byte, chunkSize)
	var start time.Time
	var at int64
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			now := time.Now()
			if start.IsZero() {
				start = now
				s.started = start
				if s.rtp == nil {
					defer time.AfterFunc(time.Duration(seconds)*time.Second, cancel).Stop()
				}
			}
			at = now.Sub(start).Microseconds()
			if record {
				if upload == nil && sample.Len()+n+24 > recordLimit {
					fmt.Fprintln(os.Stderr, "Recording stopped early at 32 MiB. Use --seconds 11 or longer to stream to the Mac.")
					break
				}
				if err := recordChunk(&sample, at, buf[:n]); err != nil {
					return err
				}
				if upload != nil && sample.Len() >= uploadBlockSize {
					if err := upload.enqueue(&sample); err != nil {
						return err
					}
				}
			}
			if err := s.feed(buf[:n], at, false); err != nil {
				return err
			}
			s.stats.report(at, false)
		}
		if readErr != nil {
			if ctx.Err() == nil {
				return fmt.Errorf("VRX capture ended: %w", readErr)
			}
			break
		}
	}
	cancel()
	if s.rtp != nil {
		return nil
	}
	if err := s.feed(nil, at, true); err != nil {
		return err
	}
	s.stats.report(at, true)
	if record {
		if err := recordChunk(&sample, at, nil); err != nil {
			return err
		}
		if upload != nil {
			// Only write the tail once all preceding blocks are on stdout.
			upload.stop()
			if err := <-upload.result; err != nil {
				return err
			}
		}
		_, err = sample.WriteTo(os.Stdout)
	}
	return err
}

// With -fps 0 the sender follows the rate the camera's headers say: every
// part that times pictures by it. The paced schedule counts from a fixed
// origin, so it starts again there.
func followRate(s *stream, paced *replayOutput, spread *spreadSender) func(int) {
	return func(fps int) {
		s.rtp.fps = uint64(fps)
		if spread != nil {
			spread.period = time.Second / time.Duration(fps)
		}
		if paced != nil && paced.fps > 0 && paced.fps != fps {
			paced.fps, paced.frame = fps, 0
		}
		fmt.Fprintf(os.Stderr, "Camera: %d fps\n", fps)
	}
}

func run() error {
	mode := flag.String("mode", "probe", "probe, frame, slice, paced, spread, fixed or timing (the last two replay only)")
	bufferMS := flag.Int("buffer-ms", 30, "maximum planned hold in paced and spread modes, 0-100 ms; the limit compared in timing mode")
	fps := flag.Int("fps", 0, "camera fps; 0 follows the rate its headers say (not in fixed or timing mode)")
	dest := flag.String("dest", "", "RTP target")
	script := flag.String("capture", "", "VRX capture shell")
	seconds := flag.Int("seconds", 10, "probe duration")
	record := flag.Bool("record", false, "write timestamped raw probe to stdout")
	path := flag.String("replay", "", "FPVRAW1 input")
	finePoll := flag.Bool("fine-poll", false, "read the capture file every 1 ms instead of with cat and usleep")
	logTiming := flag.Bool("timing-log", false, "write each forwarded picture's timing to stdout while sending to -dest")
	osdPort := flag.Int("osd-port", 0, "also send the receiver's HUD to this TCP port of the -dest host (osd.go)")
	osdFPS := flag.Int("osd-fps", 10, "HUD pictures a second at most, 1-30")
	flag.Parse()
	if *fps < 0 || *fps > 240 || *seconds < 1 || *seconds > 120 || (*path == "") == (*script == "") {
		return fmt.Errorf("invalid capture/replay arguments")
	}
	if *fps == 0 && (*mode == "fixed" || *mode == "timing") {
		return fmt.Errorf("%s mode requires -fps", *mode)
	}
	// Until the camera says: what a picture lasts before two headers agree.
	nominal := *fps
	if nominal == 0 {
		nominal = 60
	}
	timed := *mode == "fixed" || *mode == "paced"
	if *mode == "fixed" && *path == "" {
		return fmt.Errorf("%s mode requires -replay", *mode)
	}
	if (*mode == "paced" || *mode == "spread") && (*bufferMS < 0 || *bufferMS > 100) {
		return fmt.Errorf("%s mode requires -buffer-ms between 0 and 100", *mode)
	}
	if *mode == "timing" {
		// Compare send schedules on a recording. Nothing is sent.
		if *path == "" || *bufferMS < 0 || *bufferMS > 100 {
			return fmt.Errorf("timing mode requires -replay and -buffer-ms between 0 and 100")
		}
		f, err := os.Open(*path)
		if err != nil {
			return err
		}
		defer f.Close()
		rec, err := loadArrivals(bufio.NewReaderSize(f, 1<<20))
		if err != nil {
			return err
		}
		return reportTiming(os.Stdout, rec, *fps, time.Duration(*bufferMS)*time.Millisecond)
	}
	if *logTiming && (*script == "" || *dest == "" || *record || *mode == "probe") {
		// stdout is the log: it cannot also carry packets or a recording.
		return fmt.Errorf("-timing-log requires -capture, -dest and a sending mode, without -record")
	}
	var output *replayOutput
	var spread *spreadSender
	s := &stream{early: *mode == "slice"}
	switch *mode {
	case "probe":
	case "frame", "slice", "fixed", "paced", "spread":
		var out io.Writer = packetPipe{os.Stdout}
		if *dest != "" {
			conn, err := net.Dial("udp4", *dest)
			if err != nil {
				return err
			}
			defer conn.Close()
			out = conn
		} else if *path == "" {
			return fmt.Errorf("missing UDP target")
		}
		if timed || (*path != "" && *dest != "") {
			output = &replayOutput{out: out, now: time.Now, sleep: time.Sleep}
			if timed {
				output.fps = nominal
			}
			if *mode == "paced" {
				output.buffer = &pictureBuffer{limit: time.Duration(*bufferMS) * time.Millisecond}
				fmt.Fprintf(os.Stderr, "Paced output: maximum planned wait %d ms after picture arrival\n", *bufferMS)
			}
			out = output
		}
		if *mode == "spread" {
			limit := time.Duration(*bufferMS) * time.Millisecond
			spread = &spreadSender{period: time.Second / time.Duration(nominal), limit: limit,
				out: &replayOutput{out: out, now: time.Now, sleep: time.Sleep, buffer: &pictureBuffer{limit: limit}}}
			fmt.Fprintf(os.Stderr, "Spread output: maximum planned wait %d ms after picture arrival\n", *bufferMS)
			output, out = nil, spread
		}
		rtp, err := newSender(out, nominal)
		if err != nil {
			return err
		}
		s.rtp = rtp
		rate := "the camera's rate"
		if *fps == 0 {
			s.onRate = followRate(s, output, spread)
		} else {
			rate = fmt.Sprintf("%d fps", *fps)
			s.onRate = func(said int) {
				if said != *fps {
					fmt.Fprintf(os.Stderr, "Camera says %d fps: -fps %d is in use\n", said, *fps)
				}
			}
		}
		fmt.Fprintf(os.Stderr, "RTP/H.265 %s mode at %s, waiting for random access picture\n", *mode, rate)
		if *logTiming {
			log := &timingLog{out: os.Stdout}
			s.onSent = func(p *picture) { log.record(p, time.Since(s.started)) }
			if spread != nil {
				// Queued now, sent later: the sender logs it then.
				spread.log, s.onSent = log, spread.note
			}
			stop, done := make(chan struct{}), make(chan struct{})
			go func() { log.every(time.Second, stop); close(done) }()
			defer func() {
				close(stop)
				<-done
				if log.lost > 0 {
					fmt.Fprintf(os.Stderr, "Timing log: %d pictures not written\n", log.lost)
				}
			}()
		}
	default:
		return fmt.Errorf("unknown mode %q", *mode)
	}
	if *osdPort != 0 {
		// The capture script then waits at the start for an air unit that is
		// not on yet, instead of ending: the HUD has the menu to show.
		os.Setenv("VRX_WAIT_START", "1")
		host, _, err := net.SplitHostPort(*dest)
		if err != nil || *script == "" || *osdPort < 1024 || *osdPort > 65535 || *osdFPS < 1 || *osdFPS > 30 {
			return fmt.Errorf("-osd-port (1024-65535) requires -capture and -dest; -osd-fps is 1-30")
		}
		stop, err := startOSD(net.JoinHostPort(host, strconv.Itoa(*osdPort)), *osdFPS)
		if err != nil {
			return err
		}
		defer stop()
	}
	if *path != "" {
		f, err := os.Open(*path)
		if err != nil {
			return err
		}
		defer f.Close()
		if spread != nil {
			var src *replaySource
			if src, err = newReplaySource(bufio.NewReaderSize(f, 1<<20), time.Now, time.Sleep); err == nil {
				err = sendSpread(context.Background(), src, s, spread, true, "Replay")
			}
		} else if *dest == "127.0.0.1:5600" && output != nil {
			err = replayQGC(f, s, output)
		} else {
			err = replay(f, s, output)
		}
		if output != nil && s.sent > 0 {
			output.report("Replay")
		}
		if err != nil {
			return err
		}
	} else if err := capture(*script, s, *seconds, *record, output, spread, *finePoll); err != nil {
		return err
	}
	if s.total == 0 {
		return fmt.Errorf("no complete pictures")
	}
	if s.rtp != nil && s.sent == 0 {
		return fmt.Errorf("no complete random access picture after synchronization")
	}
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "follow" {
		os.Exit(followCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "osd" {
		os.Exit(osdCommand(os.Args[2:]))
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
