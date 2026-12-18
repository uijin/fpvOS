//go:build !linux

package main

import (
	"fmt"
	"os"
)

// The HUD's plane is the receiver's: there is nothing to read anywhere else.
func osdCommand(args []string) int {
	fmt.Fprintln(os.Stderr, "osd: runs on the receiver only")
	return 2
}

func startOSD(dest string, fps int) (stop func(), err error) {
	return nil, fmt.Errorf("the HUD is the receiver's: -osd-port works there only")
}
