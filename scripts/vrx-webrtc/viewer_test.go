package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRTPListener(t *testing.T) {
	for _, tc := range []struct{ bind, state, want string }{
		{"0100007F:15E2", "07", "123456"},
		{"0100007F:15E0", "07", ""}, // QGC
		{"00000000:15E2", "07", ""},
		{"0100007F:15E2", "01", ""}, // connected sender
	} {
		table := "sl local_address rem_address st\n  44: " + tc.bind +
			" 00000000:0000 " + tc.state + " 00000000:00000000 00:00000000 00000000 0 0 123456 2\n"
		if got := rtpInode([]byte(table)); got != tc.want {
			t.Fatalf("%s %s: got %q, want %q", tc.bind, tc.state, got, tc.want)
		}
	}
}

func TestCaptureOnDemand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var active atomic.Bool
	events := make(chan string, 8)
	go func() {
		watchPublisher(ctx, func() (bool, error) {
			return active.Load(), nil
		}, func(child context.Context) error {
			events <- "start"
			<-child.Done()
			events <- "stop"
			return nil
		})
		events <- "exit"
	}()
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %s", want)
		}
	}
	active.Store(true)
	expect("start")
	time.Sleep(600 * time.Millisecond) // another poll must not start a second capture
	active.Store(false)
	expect("stop")
	active.Store(true)
	expect("start")
	cancel()
	expect("stop")
	expect("exit")
}

func TestViewerRoutes(t *testing.T) {
	const post = "/live/whep"
	const session = post + "/a511a444-f934-4cff-838e-526a11a92926"
	const usb = "192.168.3.1:8080"
	const wifi = "192.168.4.1:8080"
	const client = "192.168.3.200:55100"
	const phone = "192.168.4.102:55101"
	for _, tc := range []struct {
		method, path, host, peer, origin, content string
		status                                    int
	}{
		{"GET", "/", usb, client, "", "", 200},
		{"GET", "/viewer.js", wifi, phone, "", "", 200},
		{"POST", post + "?ignored=1", usb, client, "http://" + usb, "application/sdp", 201},
		{"POST", post, wifi, phone, "http://" + wifi, "application/sdp", 201},
		{"DELETE", session, wifi, phone, "http://" + wifi, "", 204},
		{"DELETE", post + "/../whip", wifi, phone, "", "", 404},
		{"POST", "/live/whip", usb, client, "", "application/sdp", 404},
		{"POST", post, usb, client, "", "text/plain", 404},
		{"POST", post, usb, client, "https://example.org", "application/sdp", 403},
		{"GET", "/", usb, phone, "", "", 403},
		{"GET", "/", wifi, client, "", "", 403},
		{"GET", "/", "example.com", client, "", "", 403},
		{"GET", "/mediamtx.yml", usb, client, "", "", 404},
	} {
		t.Run(tc.method+tc.path+"-"+tc.peer, func(t *testing.T) {
			handler := vrxWebHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RawQuery != "" {
					t.Fatal("forwarded the query")
				}
				if r.Method == "DELETE" {
					w.WriteHeader(204)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "offer" {
					t.Fatal("bad SDP")
				}
				w.Header().Set("Location", session)
				w.WriteHeader(201)
				w.Write([]byte("answer"))
			}))
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, strings.NewReader("offer"))
			req.RemoteAddr = tc.peer
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", tc.content)
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("got %v want %v", rec.Code, tc.status)
			}
			if tc.status == 200 && rec.Body.Len() < 100 {
				t.Fatal("empty page")
			}
			if tc.status == 201 && (rec.Body.String() != "answer" || rec.Header().Get("Location") != session) {
				t.Fatal("broken WHEP response")
			}
		})
	}
}
