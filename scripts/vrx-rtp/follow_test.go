package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A writer that appends in small steps, as kestrel does to its dump.
func grow(t *testing.T, path string, steps int, every time.Duration) (want []byte, wait func()) {
	t.Helper()
	w, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < steps; i++ {
		want = append(want, bytes.Repeat([]byte{byte(i)}, 700+i)...)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer w.Close()
		pos := 0
		for i := 0; i < steps; i++ {
			w.Write(want[pos : pos+700+i])
			pos += 700 + i
			time.Sleep(every)
		}
	}()
	return want, func() { <-finished }
}

func TestFollowCopiesAGrowingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dump")
	want, wait := grow(t, path, 40, 2*time.Millisecond)
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var got bytes.Buffer
	start := time.Now()
	if err := follow(in, &got, 300*time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took > 2*time.Second {
		t.Fatalf("followed for %v", took)
	}
	wait()
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("copied %d of %d bytes", got.Len(), len(want))
	}
	// The caller's next read continues where this one stopped.
	if n, _ := in.Read(make([]byte, 1)); n != 0 {
		t.Fatal("bytes left behind")
	}
}

func TestFollowUntilRotated(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)

	// As the script leaves it: the old dump open but unlinked, a request pending.
	want, wait := grow(t, "old", 30, 2*time.Millisecond)
	in, err := os.Open("old")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	os.Remove("old")
	os.WriteFile("vdump.req", []byte("6\n"), 0o600)
	go func() {
		// kestrel: the request is taken, the old file closed, the new one
		// created and, only later, given its first block.
		time.Sleep(40 * time.Millisecond)
		os.Remove("vdump.req")
		wait()
		os.WriteFile("vdump.bin", nil, 0o600)
		time.Sleep(30 * time.Millisecond)
		os.WriteFile("vdump.bin", []byte("next"), 0o600)
	}()
	var got bytes.Buffer
	start := time.Now()
	if err := follow(in, &got, 5*time.Second, rotated); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 70*time.Millisecond || took > 2*time.Second {
		t.Fatalf("returned after %v", took)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("copied %d of %d bytes of the old dump", got.Len(), len(want))
	}

	// No successor: say so, having copied what there was.
	os.Remove("vdump.bin")
	if err := follow(in, &got, 30*time.Millisecond, rotated); err != errFollowTimeout {
		t.Fatalf("no new dump: %v", err)
	}
	if followCommand([]string{"rotated"}) != 2 || followCommand([]string{"0"}) != 2 || followCommand(nil) != 2 {
		t.Fatal("bad arguments accepted")
	}
}
