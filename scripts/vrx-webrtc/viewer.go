// USB / Wi-Fi viewer for the Ascent VRX Pro. MediaMTX owns WebRTC, RTCP,
// reader counting and the lifetime of a single on-demand publisher.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var page []byte

//go:embed viewer.js
var script []byte

var sessionPath = regexp.MustCompile("^/live/whep/[0-9a-fA-F-]{36}$")

// The init script sends both descriptors to the same tmpfs file. A tab
// left reconnecting overnight must not fill the capture volume.
type viewerLog struct {
	mu      sync.Mutex
	written int
}

func (l *viewerLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.written+len(p) > 512<<10 {
		if os.Stdout.Truncate(0) == nil {
			os.Stdout.Seek(0, 0)
		}
		l.written = 0
	}
	n, err := os.Stdout.Write(p)
	l.written += n
	return n, err
}

// Restrict both the destination and the peer, including when the AP comes
// up after boot. No file server, arbitrary proxy, WHIP or router controls.
func vrxWebHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, _, _ := net.SplitHostPort(r.RemoteAddr)
		usb := r.Host == "192.168.3.1:8080" && strings.HasPrefix(peer, "192.168.3.")
		ap := r.Host == "192.168.4.1:8080" && strings.HasPrefix(peer, "192.168.4.")
		local := r.Host == "127.0.0.1:8080" && peer == "127.0.0.1"
		origin := r.Header.Get("Origin")
		if !(usb || ap || local) || (origin != "" && origin != "http://"+r.Host) {
			http.Error(w, "Local viewer only", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		switch {
		case r.Method == "GET" && r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Write(page)
		case r.Method == "GET" && r.URL.Path == "/viewer.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Write(script)
		case r.Method == "POST" && r.URL.Path == "/live/whep" && r.Header.Get("Content-Type") == "application/sdp",
			r.Method == "DELETE" && sessionPath.MatchString(r.URL.Path):
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
			r.URL.RawQuery = ""
			next.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// MediaMTX opens the RTP socket for the first WHEP request and closes it
// after the last reader leaves. runOnRead would be too late: it needs RTP
// to be flowing already. Check ownership so an unrelated bind cannot start
// capture. Linux ARM64 stores IPv4 addresses little endian in /proc/net/udp.
func rtpInode(table []byte) string {
	for _, row := range strings.Split(string(table), "\n") {
		fields := strings.Fields(row)
		if len(fields) >= 10 && fields[1] == "0100007F:15E2" && fields[3] == "07" {
			return fields[9]
		}
	}
	return ""
}

func wantsRTP(pid int) (bool, error) {
	table, err := os.ReadFile("/proc/net/udp")
	if err != nil {
		return false, err
	}
	inode := rtpInode(table)
	if inode == "" {
		return false, nil
	}
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	files, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, f := range files {
		link, _ := os.Readlink(dir + "/" + f.Name())
		if link == "socket:["+inode+"]" {
			return true, nil
		}
	}
	return false, nil
}

func watchPublisher(ctx context.Context, demand func() (bool, error), publish func(context.Context) error) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var cancel context.CancelFunc
	var done chan error
	var retryAfter time.Time
	stop := func() {
		if done != nil {
			cancel()
			<-done
			done = nil
		}
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-done:
			done = nil
			retryAfter = time.Now().Add(2 * time.Second)
			log.Printf("RTP publisher exited: %v", err)
		case <-tick.C:
			active, err := demand()
			if err != nil {
				log.Print(err)
				stop()
				continue
			}
			if !active {
				stop()
				retryAfter = time.Time{}
			} else if done == nil && time.Now().After(retryAfter) {
				child, release := context.WithCancel(ctx)
				result := make(chan error, 1)
				cancel, done = release, result
				go func() {
					defer release()
					result <- publish(child)
				}()
			}
		}
	}
}

func publishHEVC(ctx context.Context) error {
	data, err := os.ReadFile("fps")
	if err != nil {
		return err
	}
	fps := strings.TrimSpace(string(data))
	if fps != "60" && fps != "100" {
		return fmt.Errorf("invalid fps %q", fps)
	}
	// As in vrx-udp.sh, tee avoids FFmpeg's automatic HEVC SDP generation.
	// The fixed payload mapping lives in mediamtx.yml, VPS/SPS/PPS stay in-band.
	log.Printf("Starting RTP/H.265 on localhost:5602 at %s fps", fps)
	cmd := exec.Command("/bin/bash", "-o", "pipefail", "-c", `
		sh ./capture.sh | ./strip | ffmpeg -nostdin -hide_banner -loglevel error \
			-f hevc -framerate "$1" -probesize 32768 -analyzeduration 1 -i pipe:0 \
			-map 0:v:0 -c:v copy -bsf:v "setts=ts=N/($1*TB):duration=1/($1*TB)" \
			-f tee "[f=rtp:payload_type=96:rtpflags=skip_rtcp:flush_packets=1]rtp://127.0.0.1:5602?pkt_size=1200"
	`, "publish", fps)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = log.Writer()
	cmd.WaitDelay = time.Second
	return supervise(ctx, cmd, true)
}

func supervise(ctx context.Context, cmd *exec.Cmd, group bool) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	if !group {
		watch, cancel := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			watchPublisher(watch, func() (bool, error) { return wantsRTP(cmd.Process.Pid) }, publishHEVC)
		}()
		defer func() { cancel(); <-stopped }()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	if group {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	} else {
		cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		if group {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		} else {
			cmd.Process.Kill()
		}
		<-done
	}
	return nil
}

func main() {
	if err := os.Chdir("/opt/fpvos-webrtc"); err != nil {
		log.Fatal(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "health" {
		for _, port := range []string{"8080", "8889"} {
			conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
			if err != nil {
				log.Fatal(err)
			}
			conn.Close()
		}
		return
	}
	target, _ := url.Parse("http://127.0.0.1:8889")
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		p.Out.Header.Del("Origin")
	}}
	srv := &http.Server{Handler: vrxWebHandler(proxy), ReadTimeout: 8 * time.Second,
		WriteTimeout: 25 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
	listener, err := net.Listen("tcp4", ":8080")
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Print(err)
			syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}
	}()
	mtx := exec.Command("./mediamtx", "./mediamtx.yml")
	output := &viewerLog{}
	log.SetOutput(output)
	mtx.Stdout, mtx.Stderr = output, output
	mtx.WaitDelay = time.Second
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = supervise(ctx, mtx, false)
	srv.Close()
	if err != nil {
		log.Fatal(err)
	}
}
