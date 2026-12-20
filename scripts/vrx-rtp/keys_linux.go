//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

// A keyboard made with the kernel's uinput (include/uapi/linux/uinput.h). It
// is there until this process ends.
type virtualKeyboard struct{ fd int }

const (
	evSyn      = 0
	evKey      = 1
	busVirtual = 0x06
)

type uinputSetup struct {
	bustype, vendor, product, version uint16
	name                              [80]byte
	effects                           uint32
}

func uinputRequest(direction, number, size uintptr) uintptr {
	return direction<<30 | size<<16 | 'U'<<8 | number
}

var (
	uinputCreate    = uinputRequest(0, 1, 0)
	uinputDevSetup  = uinputRequest(1, 3, unsafe.Sizeof(uinputSetup{}))
	uinputSetEvBit  = uinputRequest(1, 100, 4)
	uinputSetKeyBit = uinputRequest(1, 101, 4)
)

func uinputCall(fd int, request, argument uintptr) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, argument); errno != 0 {
		return errno
	}
	return nil
}

func newVirtualKeyboard() (*virtualKeyboard, error) {
	fd, err := syscall.Open("/dev/uinput", syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("/dev/uinput: %w", err)
	}
	setup := uinputSetup{bustype: busVirtual, vendor: 0x1209, product: 0x0001, version: 1}
	copy(setup.name[:], "fpvOS viewer keys")
	err = uinputCall(fd, uinputSetEvBit, evKey)
	for _, code := range virtualKeys {
		if err == nil {
			err = uinputCall(fd, uinputSetKeyBit, uintptr(code))
		}
	}
	if err == nil {
		err = uinputCall(fd, uinputDevSetup, uintptr(unsafe.Pointer(&setup)))
	}
	if err == nil {
		err = uinputCall(fd, uinputCreate, 0)
	}
	if err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("making a keyboard: %w", err)
	}
	return &virtualKeyboard{fd}, nil
}

// press is a key going down and coming up again. kestrel-gnd acts on the
// first and takes no repeats, so holding a key is the viewer's to do.
func (k *virtualKeyboard) press(code uint16) error {
	// struct input_event on a 64-bit kernel: a 16-byte time (the kernel
	// fills it in), type, code, value. Four of them.
	var events [4 * 24]byte
	for i, e := range [4][3]uint32{{evKey, uint32(code), 1}, {evSyn, 0, 0}, {evKey, uint32(code), 0}, {evSyn, 0, 0}} {
		at := events[i*24+16:]
		binary.LittleEndian.PutUint16(at, uint16(e[0]))
		binary.LittleEndian.PutUint16(at[2:], uint16(e[1]))
		binary.LittleEndian.PutUint32(at[4:], e[2])
	}
	_, err := syscall.Write(k.fd, events[:])
	return err
}

// kestrelPID finds the receiver's program among the running ones.
func kestrelPID() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if cmdline, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline"); err == nil && programOf(cmdline) == "kestrel-gnd" {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("kestrel-gnd is not running")
}

// serveKeys does what the viewer asks for on conn (keys.go) until the
// connection ends. keyboard is nil where none could be made: REC still works.
// pressed is told of each press, without waiting for it to listen: the HUD
// is about to change, anywhere on it.
func serveKeys(conn net.Conn, keyboard *virtualKeyboard, pressed chan<- struct{}) {
	var buffer [64]byte
	said := false
	for {
		n, err := conn.Read(buffer[:])
		for _, b := range buffer[:n] {
			code, record, ok := osdKeyAction(b)
			if ok {
				select {
				case pressed <- struct{}{}:
				default:
				}
			}
			switch {
			case !ok:
				continue
			case record:
				pid, err := kestrelPID()
				if err == nil {
					err = syscall.Kill(pid, syscall.SIGUSR1)
				}
				if err != nil {
					fmt.Fprintln(os.Stderr, "VRX OSD: REC from the viewer:", err)
				} else {
					fmt.Fprintln(os.Stderr, "VRX OSD: REC from the viewer")
				}
			case keyboard == nil:
			default:
				if err := keyboard.press(code); err != nil {
					fmt.Fprintln(os.Stderr, "VRX OSD: a key from the viewer:", err)
				} else if !said {
					fmt.Fprintln(os.Stderr, "VRX OSD: keys from the viewer work the receiver's menu")
					said = true
				}
			}
		}
		if err != nil {
			return
		}
	}
}
