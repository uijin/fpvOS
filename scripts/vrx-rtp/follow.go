package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"time"
)

// The capture script reads kestrel's growing dump file with cat and usleep.
// On the VRX one such round takes about 10 ms, so every arrival time was
// rounded up to the next round. "follow" reads the same open file from this
// process, once a millisecond, and leaves the rotation to the script.

const followPoll = time.Millisecond

// errFollowTimeout: the condition never came true. The script reports why.
var errFollowTimeout = fmt.Errorf("timed out")

// follow copies in to out as the file grows, until done reports true or the
// limit passes, then copies what is left. in must not buffer: the script
// keeps reading the same open file after this returns.
func follow(in io.Reader, out io.Writer, limit time.Duration, done func() bool) error {
	buf := make([]byte, chunkSize)
	drain := func() error {
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if _, werr := out.Write(buf[:n]); werr != nil {
					return werr
				}
			}
			if err == io.EOF || (err == nil && n == 0) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	for end := time.Now().Add(limit); ; time.Sleep(followPoll) {
		if err := drain(); err != nil {
			return err
		}
		if done != nil && done() {
			// The writer closed this file before its successor got data.
			return drain()
		}
		if !time.Now().Before(end) {
			if done != nil {
				return errFollowTimeout
			}
			return nil
		}
	}
}

// The next dump is ready: the request is gone and the new file has data.
func rotated() bool {
	if _, err := os.Lstat("vdump.req"); !os.IsNotExist(err) {
		return false
	}
	st, err := os.Stat("vdump.bin")
	return err == nil && st.Size() > 0
}

// follow <ms>            copy stdin to stdout for that long
// follow rotated <ms>    copy until the next dump is ready; status 3 if it never is
func followCommand(args []string) int {
	var done func() bool
	if len(args) == 2 && args[0] == "rotated" {
		done, args = rotated, args[1:]
	}
	var limit int
	var err error
	if len(args) == 1 {
		limit, err = strconv.Atoi(args[0])
	}
	if len(args) != 1 || err != nil || limit < 1 || limit > 60000 {
		fmt.Fprintln(os.Stderr, "usage: follow [rotated] <1-60000 ms>")
		return 2
	}
	switch err := follow(os.Stdin, os.Stdout, time.Duration(limit)*time.Millisecond, done); err {
	case nil:
		return 0
	case errFollowTimeout:
		return 3
	default:
		fmt.Fprintln(os.Stderr, "follow:", err)
		return 1
	}
}
