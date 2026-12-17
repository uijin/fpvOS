package main

import (
	"bytes"
	"testing"
)

func TestUploadPreservesRecords(t *testing.T) {
	var sample, expected, out bytes.Buffer
	sample.WriteString(magic)
	expected.WriteString(magic)
	u := startUpload(&out)
	defer u.stop()
	for i := 0; i < 19; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, chunkSize-3)
		for _, dst := range []*bytes.Buffer{&sample, &expected} {
			if err := recordChunk(dst, int64(i*8300), payload); err != nil {
				t.Fatal(err)
			}
		}
		if sample.Len() >= uploadBlockSize {
			if err := u.enqueue(&sample); err != nil {
				t.Fatal(err)
			}
			if sample.Len() != 0 {
				t.Fatal("batch retained after upload")
			}
		}
	}
	u.stop()
	if err := <-u.result; err != nil {
		t.Fatal(err)
	}
	out.Write(sample.Bytes())
	if !bytes.Equal(out.Bytes(), expected.Bytes()) {
		t.Fatal("recording changed when the capture buffer was reused")
	}
}

func TestUploadError(t *testing.T) {
	u := startUpload(brokenSocket{})
	if err := u.enqueue(bytes.NewBufferString(magic)); err != nil {
		t.Fatal(err)
	}
	u.stop()
	if err := <-u.result; err == nil {
		t.Fatal("missing write error")
	}
}

func TestUploadBackpressure(t *testing.T) {
	// A full queue must fail immediately, even if the writer is stalled.
	u := sampleUpload{blocks: make(chan []byte, 1)}
	defer u.stop()
	u.blocks <- []byte(magic)
	if err := u.enqueue(bytes.NewBufferString("next")); err == nil {
		t.Fatal("slow connection silently lost a recording block")
	}
}
