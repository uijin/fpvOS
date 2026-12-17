package main

import (
	"bytes"
	"fmt"
	"io"
)

// Each block can exceed the threshold by at most one 64 KiB read and
// its header. Sixteen queued blocks hold at most about 5 MiB on the VRX.
const uploadBlockSize = 256 << 10

type sampleUpload struct {
	blocks chan []byte
	result chan error
}

func startUpload(dst io.Writer) *sampleUpload {
	blocks := make(chan []byte, 16)
	result := make(chan error, 1)
	go func() {
		for b := range blocks {
			if _, err := io.Copy(dst, bytes.NewReader(b)); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	return &sampleUpload{blocks, result}
}

// Never let a slow SSH connection pace the next VRX read. A failed
// measurement must not be published as a successful, shorter recording.
func (u *sampleUpload) enqueue(buf *bytes.Buffer) error {
	select {
	case err := <-u.result:
		return err
	case u.blocks <- bytes.Clone(buf.Bytes()):
		buf.Reset()
		return nil
	default:
		return fmt.Errorf("recording queue full: USB/SSH could not keep up")
	}
}

func (u *sampleUpload) stop() {
	if u.blocks != nil {
		close(u.blocks)
		u.blocks = nil
	}
}
