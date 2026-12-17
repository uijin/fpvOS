package main

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

func TestUDPReadiness(t *testing.T) {
	const key = "\x00\x00\x01\x26\x01\x80\x55"
	const pred = "\x00\x00\x01\x02\x01\x80\x33"
	for input, want := range map[string]string{
		"":                "",
		pred:              "",
		pred + key + pred: "HEVC\n" + key + pred,
	} {
		var output bytes.Buffer
		if err := stripHeaders(bytes.NewBufferString(input), &readyWriter{dst: &output}); err != nil {
			t.Fatal(err)
		}
		if output.String() != want {
			t.Fatalf("got %q, want %q", output.String(), want)
		}
	}
}

func TestStripHeaders(t *testing.T) {
	const sc = "\x00\x00\x01"
	const params = sc + "\x40\x01\x81"
	const key = sc + "\x26\x01\x80\x55"
	const pred = sc + "\x02\x01\x80\x33"
	header := make([]byte, 48)
	header[0], header[31] = 128, 6
	copy(header[12:], pred)
	copy(header[42:], key)
	for _, b := range header[2:42] {
		header[1] += b
	}
	for _, n := range []int{0, 65531, 65533, 130997} {
		extra := string(bytes.Repeat([]byte{7}, n))
		input := params + pred + key + extra + sc + string(header) + pred
		var output bytes.Buffer
		if err := stripHeaders(iotest.OneByteReader(bytes.NewBufferString(input)), &output); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		if output.String() != params+key+extra+pred {
			t.Fatalf("bad stream with %d padding bytes", n)
		}
	}
}
