//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// startOSD runs the osd command beside the sender, as a process of its own at
// a lower priority: its reading of the display's memory must never hold up
// the video. It ends when this process does, however that happens.
func startOSD(dest string, fps int) (stop func(), err error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, "osd", "-dest", dest, "-fps", strconv.Itoa(fps))
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	}, nil
}

// The kernel's DRM interface, as much of it as reading a plane takes. The
// structures are include/uapi/drm/drm.h and drm_mode.h's, laid out the same.
type (
	drmClientCap struct{ capability, value uint64 }
	drmPlaneList struct {
		ids   uint64
		count uint32
		_     uint32
	}
	drmPlane struct {
		id, crtc, fb, possibleCrtcs, gammaSize, formats uint32
		formatList                                      uint64
	}
	drmFramebuffer struct {
		id, width, height, format, flags uint32
		handles, pitches, offsets        [4]uint32
		_                                uint32
		modifier                         [4]uint64
	}
	drmPrime struct {
		handle, flags uint32
		fd            int32
	}
	drmHandle struct{ handle, pad uint32 }
)

// osdKeyDraw is how long after a key from the viewer the plane is read: time
// for kestrel-gnd to take the key and draw what it does.
const osdKeyDraw = 30 * time.Millisecond

const (
	drmFormatARGB8888 = 0x34325241 // "AR24": blue, green, red, alpha in memory
	drmUniversalPlane = 2
)

func drmRequest(direction, number, size uintptr) uintptr {
	return direction<<30 | size<<16 | 'd'<<8 | number
}

var (
	drmSetClientCap  = drmRequest(1, 0x0d, unsafe.Sizeof(drmClientCap{}))
	drmGetPlaneList  = drmRequest(3, 0xb5, unsafe.Sizeof(drmPlaneList{}))
	drmGetPlane      = drmRequest(3, 0xb6, unsafe.Sizeof(drmPlane{}))
	drmGetFB2        = drmRequest(3, 0xce, unsafe.Sizeof(drmFramebuffer{}))
	drmPrimeToFD     = drmRequest(3, 0x2d, unsafe.Sizeof(drmPrime{}))
	drmCloseHandle   = drmRequest(1, 0x09, unsafe.Sizeof(drmHandle{}))
	errNothingOnShow = errors.New("the HUD's plane shows nothing")
)

func drmCall(fd int, request uintptr, argument unsafe.Pointer) error {
	for {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(argument)); errno == 0 {
			return nil
		} else if errno != syscall.EINTR && errno != syscall.EAGAIN {
			return errno
		}
	}
}

// drmFramebufferOf is what a plane shows now. Its buffer handles are new
// references each time and are the caller's to close (drmRelease).
func drmFramebufferOf(fd int, plane uint32) (drmFramebuffer, error) {
	p := drmPlane{id: plane}
	if err := drmCall(fd, drmGetPlane, unsafe.Pointer(&p)); err != nil {
		return drmFramebuffer{}, fmt.Errorf("plane %d: %w", plane, err)
	}
	if p.fb == 0 {
		return drmFramebuffer{}, errNothingOnShow
	}
	fb := drmFramebuffer{id: p.fb}
	if err := drmCall(fd, drmGetFB2, unsafe.Pointer(&fb)); err != nil {
		return drmFramebuffer{}, fmt.Errorf("framebuffer %d: %w", p.fb, err)
	}
	return fb, nil
}

func drmRelease(fd int, fb drmFramebuffer) {
	for i, handle := range fb.handles {
		again := false
		for _, earlier := range fb.handles[:i] {
			again = again || earlier == handle
		}
		if handle != 0 && !again {
			_ = drmCall(fd, drmCloseHandle, unsafe.Pointer(&drmHandle{handle: handle}))
		}
	}
}

// hudPlane finds the plane the HUD is on: the one showing a picture with an
// alpha channel. The decoded video's is NV12.
func hudPlane(fd int) (uint32, error) {
	var list drmPlaneList
	if err := drmCall(fd, drmGetPlaneList, unsafe.Pointer(&list)); err != nil {
		return 0, err
	}
	ids := make([]uint32, list.count)
	if len(ids) == 0 {
		return 0, errNothingOnShow
	}
	list.ids = uint64(uintptr(unsafe.Pointer(&ids[0])))
	if err := drmCall(fd, drmGetPlaneList, unsafe.Pointer(&list)); err != nil {
		return 0, err
	}
	if int(list.count) < len(ids) {
		ids = ids[:list.count]
	}
	for _, id := range ids {
		fb, err := drmFramebufferOf(fd, id)
		if err != nil {
			continue
		}
		drmRelease(fd, fb)
		if fb.format == drmFormatARGB8888 {
			return id, nil
		}
	}
	return 0, errNothingOnShow
}

// readPlane hands what the plane shows now to use: its memory, mapped for
// the call only, and its size in pixels and bytes a row.
//
// Every picture is asked for again, mapped and let go: what FFmpeg's kmsgrab
// does, which ran here for a minute at 15 a second. Nothing of the display's
// is held between pictures.
func readPlane(fd int, plane uint32, use func(pixels []byte, width, height, pitch int)) error {
	fb, err := drmFramebufferOf(fd, plane)
	if err != nil {
		return err
	}
	defer drmRelease(fd, fb)
	if fb.format != drmFormatARGB8888 {
		return fmt.Errorf("plane %d shows format %#x, not ARGB8888", plane, fb.format)
	}
	if fb.handles[0] == 0 {
		return fmt.Errorf("no access to the plane's buffer: run as root")
	}
	prime := drmPrime{handle: fb.handles[0], flags: syscall.O_CLOEXEC}
	if err := drmCall(fd, drmPrimeToFD, unsafe.Pointer(&prime)); err != nil {
		return fmt.Errorf("exporting the plane's buffer: %w", err)
	}
	defer syscall.Close(int(prime.fd))
	length := int(fb.offsets[0]) + int(fb.pitches[0])*int(fb.height)
	memory, err := syscall.Mmap(int(prime.fd), 0, length, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mapping the plane's buffer: %w", err)
	}
	defer syscall.Munmap(memory)
	use(memory[fb.offsets[0]:], int(fb.width), int(fb.height), int(fb.pitches[0]))
	return nil
}

// writeSteadily sends a picture in pieces, at no more than rate bytes a
// second, instead of handing the network a megabyte at once.
func writeSteadily(conn net.Conn, message []byte, rate int) error {
	const piece = 16 << 10
	for len(message) > 0 {
		n := len(message)
		if n > piece {
			n = piece
		}
		started := time.Now()
		if _, err := conn.Write(message[:n]); err != nil {
			return err
		}
		message = message[n:]
		if wait := time.Duration(n)*time.Second/time.Duration(rate) - time.Since(started); wait > 0 && len(message) > 0 {
			time.Sleep(wait)
		}
	}
	return nil
}

// osd -dest HOST:PORT [-fps N] [-step N] [-budget-kb N] [-seconds N]
func osdCommand(args []string) int {
	flags := flag.NewFlagSet("osd", flag.ContinueOnError)
	dest := flags.String("dest", "", "the viewer's TCP address")
	fps := flags.Int("fps", 10, "pictures a second at most, 1-30")
	step := flags.Int("step", 1, "take every N-th pixel of every N-th row, 1-4")
	budget := flags.Int("budget-kb", 8000, "kB a second at most, 100-20000")
	seconds := flags.Int("seconds", 0, "stop after this long (0: run until stopped)")
	device := flags.String("device", "/dev/dri/card0", "the display")
	if flags.Parse(args) != nil || *dest == "" || *fps < 1 || *fps > 30 || *step < 1 || *step > 4 ||
		*budget < 100 || *budget > 20000 || *seconds < 0 {
		fmt.Fprintln(os.Stderr, "usage: osd -dest HOST:PORT [-fps 1-30] [-step 1-4] [-budget-kb 100-20000] [-seconds N]")
		return 2
	}
	// Never in the way of the receiver's own work, or of the video's sender.
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 10)
	fd, err := syscall.Open(*device, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "VRX OSD: %s: %v\n", *device, err)
		return 1
	}
	defer syscall.Close(fd)
	_ = drmCall(fd, drmSetClientCap, unsafe.Pointer(&drmClientCap{drmUniversalPlane, 1}))
	// The viewer's keys for the receiver's menu (keys.go). Made once, before
	// any viewer: kestrel-gnd takes up to two seconds to find a new keyboard.
	keyboard, err := newVirtualKeyboard()
	if err != nil {
		fmt.Fprintf(os.Stderr, "VRX OSD: no keys from the viewer (%v)\n", err)
	}

	var (
		conn            net.Conn
		plane           uint32
		frame           []byte
		scanner         = osdScanner{step: *step, look: *fps}
		unchanged       int
		planeBytes      int
		number          uint32
		saidWaiting     bool
		saidNothing     bool
		pictures, same  int
		sentBytes       int
		readTime, worst time.Duration
		reported        = time.Now()
		stop            time.Time
		// A key from the viewer: until hurried is past, every picture looks
		// at the whole plane and none waits for a still screen to move.
		pressed = make(chan struct{}, 1)
		hurried time.Time
	)
	if *seconds > 0 {
		stop = time.Now().Add(time.Duration(*seconds) * time.Second)
	}
	for stop.IsZero() || time.Now().Before(stop) {
		if conn == nil {
			if conn, err = net.DialTimeout("tcp4", *dest, 2*time.Second); err != nil {
				if !saidWaiting {
					fmt.Fprintf(os.Stderr, "VRX OSD: no viewer at %s yet. Trying every second...\n", *dest)
					saidWaiting = true
				}
				conn = nil
				time.Sleep(time.Second)
				continue
			}
			fmt.Fprintf(os.Stderr, "VRX OSD: sending the HUD to %s, up to %d pictures a second\n", *dest, *fps)
			saidWaiting, scanner.whole = false, true
			go serveKeys(conn, keyboard, pressed)
		}
		if plane == 0 {
			if plane, err = hudPlane(fd); err != nil {
				if !saidNothing {
					fmt.Fprintln(os.Stderr, "VRX OSD: no HUD on the display yet. Waiting for it...")
					saidNothing = true
				}
				plane = 0
				time.Sleep(time.Second)
				continue
			}
			saidNothing = false
		}
		started := time.Now()
		hurry := started.Before(hurried)
		if hurry {
			scanner.lookNow()
		}
		payload := frame[:0]
		var width, height int
		var kind byte
		err = readPlane(fd, plane, func(pixels []byte, w, h, pitch int) {
			payload, kind, width, height = scanner.scan(payload, pixels, w, h, pitch)
		})
		took := time.Since(started)
		if err != nil {
			// A plane that went away (the display's mode changed) is looked for again.
			if !errors.Is(err, errNothingOnShow) {
				fmt.Fprintln(os.Stderr, "VRX OSD:", err)
			}
			// What the scanner believes the viewer has may no longer hold.
			plane, scanner.whole = 0, true
			time.Sleep(time.Second)
			continue
		}
		frame = payload
		message := append(osdFrameHeader(make([]byte, 0, osdHeader+len(payload)), kind, width, height, number, len(payload)), payload...)
		if kind == osdSame {
			same++
			unchanged++
		} else {
			unchanged = 0
		}
		number++
		// The network to the viewer stood still for several seconds when the
		// Air Unit was switched off (2026-12-18): long enough to wait that out.
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err = writeSteadily(conn, message, *budget*1000); err != nil {
			fmt.Fprintf(os.Stderr, "VRX OSD: the viewer at %s went away (%v)\n", *dest, err)
			conn.Close()
			conn = nil
			continue
		}
		pictures++
		sentBytes += len(message)
		planeBytes += scanner.read
		readTime += took
		if took > worst {
			worst = took
		}
		if since := time.Since(reported); since >= 5*time.Second {
			fmt.Fprintf(os.Stderr, "VRX OSD: %d pictures (%d unchanged) of %dx%d, %.0f kB/s, reading %.0f%% of the plane in %.1f ms mean, %.1f ms longest\n",
				pictures, same, width, height, float64(sentBytes)/1000/since.Seconds(),
				100*float64(planeBytes)/float64(pictures)/float64(width**step*height**step*4),
				float64(readTime.Microseconds())/1000/float64(pictures), float64(worst.Microseconds())/1000)
			pictures, same, sentBytes, planeBytes, readTime, worst, reported = 0, 0, 0, 0, 0, 0, time.Now()
		}
		wait := osdWait(len(message), *fps, *budget*1000)
		// A screen that stands still - the idle screen, a menu left open - is
		// looked at twice a second until it moves again.
		if unchanged >= *fps && wait < 500*time.Millisecond && !hurry {
			wait = 500 * time.Millisecond
		}
		if wait -= time.Since(started); wait > 0 {
			select {
			case <-time.After(wait):
			case <-pressed:
				// The menu opens, or moves, anywhere on the screen: not
				// something to find at the next look, up to a second on.
				// kestrel-gnd draws it within a refresh or two.
				time.Sleep(osdKeyDraw)
				hurried = time.Now().Add(time.Second)
			}
		}
	}
	if conn != nil {
		conn.Close()
	}
	return 0
}
