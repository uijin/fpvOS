package main

import "bytes"

// The receiver's buttons, from the viewer's keyboard.
//
// kestrel-gnd takes its menu's keys from any keyboard among the Linux input
// devices, and looks for new ones every two seconds. The osd command makes
// one (keys_linux.go) and presses on it what the viewer asks for: the HUD it
// sends is where the menu is drawn, so whoever sees the menu can work it.
//
// The viewer asks on the HUD's own connection, in the other direction, one
// byte a press:
//
//	u d l r   the menu's directions
//	e         OK: apply; on the live picture, open the menu
//	b         back: on the live picture, the gallery; in the menu, back out
//	c         REC: start or stop a recording
//
// Any other byte is passed over. BIND is not among them, on purpose: it opens
// the radio's pairing window. Nor is the Q kestrel-gnd quits on.
//
// REC is not a key to kestrel-gnd's keyboards: its own button calls the
// recorder. SIGUSR1 does the same, and is how kestrel-gnd is told over ssh.
const (
	keyEsc   = 1 // linux/input-event-codes.h
	keyEnter = 28
	keyUp    = 103
	keyLeft  = 105
	keyRight = 106
	keyDown  = 108
)

// virtualKeys are the keys the keyboard has. kestrel-gnd takes a device for a
// keyboard when it has Enter and Up.
var virtualKeys = []uint16{keyEsc, keyEnter, keyUp, keyLeft, keyRight, keyDown}

// programOf is the program a process runs, from its /proc/N/cmdline: the name
// its first argument ends in. The process's own name (/proc/N/comm) will not
// do: kestrel-gnd's is the name of a thread, AR8030_RX on the VRX Pro.
func programOf(cmdline []byte) string {
	first, _, _ := bytes.Cut(cmdline, []byte{0})
	if i := bytes.LastIndexByte(first, '/'); i >= 0 {
		first = first[i+1:]
	}
	return string(first)
}

// osdKeyAction is what a byte from the viewer asks for: a key to press, a
// recording to start or stop, or (ok false) nothing.
func osdKeyAction(b byte) (code uint16, record, ok bool) {
	switch b {
	case 'u':
		return keyUp, false, true
	case 'd':
		return keyDown, false, true
	case 'l':
		return keyLeft, false, true
	case 'r':
		return keyRight, false, true
	case 'e':
		return keyEnter, false, true
	case 'b':
		return keyEsc, false, true
	case 'c':
		return 0, true, true
	}
	return 0, false, false
}
