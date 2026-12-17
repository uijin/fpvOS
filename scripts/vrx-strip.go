// Remove AR8030 metadata before FFmpeg scans for Annex-B start codes.
// The stock camera headers are not escaped and can contain 00 00 01.
package main

import (
	"bufio"
	"bytes"
	"io"
	"os"
)

func stripHeaders(input io.Reader, output io.Writer) error {
	r := bufio.NewReaderSize(input, 65536)
	prefix := []byte{0, 0, 1}
	keyed := false
	emit := false
	for {
		// Keep enough lookahead for a split start code and the largest
		// metadata header (42 bytes plus up to 64 bytes of extensions).
		_, err := r.Peek(110)
		if err != nil && err != io.EOF {
			return err
		}
		data, _ := r.Peek(r.Buffered())
		if len(data) == 0 {
			return nil
		}
		n := bytes.Index(data, prefix)
		if n < 0 {
			n = len(data)
			if err != io.EOF {
				n -= 2
			}
		}
		if n != 0 {
			if emit {
				if _, e := output.Write(data[:n]); e != nil {
					return e
				}
			}
			r.Discard(n)
			continue
		}
		if len(data) < 6 {
			return nil
		}
		nal := data[3:]
		emit = false
		if nal[0] == 0x80 {
			if len(nal) < 42 {
				return nil
			}
			var sum byte
			for _, b := range nal[2:42] {
				sum += b
			}
			if sum == nal[1] && nal[31] <= 64 {
				r.Discard(3 + 42 + int(nal[31]))
				continue
			}
		}
		typ := nal[0] >> 1
		if typ <= 40 && nal[1]&7 != 0 {
			if typ >= 16 && typ <= 21 && nal[2]&128 != 0 {
				keyed = true
			}
			emit = keyed || (typ >= 32 && typ <= 34)
		}
		if emit {
			if _, e := output.Write(prefix); e != nil {
				return e
			}
		}
		r.Discard(3)
	}
}

// For the UDP shell only, signal that the filter has actual Annex B output.
// The shell consumes this line before handing the same pipe to FFmpeg.
type readyWriter struct {
	dst   io.Writer
	ready bool
}

func (w *readyWriter) Write(p []byte) (int, error) {
	if !w.ready {
		if _, err := io.WriteString(w.dst, "HEVC\n"); err != nil {
			return 0, err
		}
		w.ready = true
	}
	return w.dst.Write(p)
}

func main() {
	var output io.Writer = os.Stdout
	if len(os.Args) == 2 && os.Args[1] == "--ready" {
		output = &readyWriter{dst: os.Stdout}
	}
	if err := stripHeaders(os.Stdin, output); err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
}
