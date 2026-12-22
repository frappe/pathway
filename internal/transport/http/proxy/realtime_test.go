package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/vendor"
)

// floodEngine upgrades, then writes for as long as anything takes it: what fills a client that has
// stopped reading and leaves the hop blocked in its write to them.
func floodEngine(t *testing.T) *httptest.Server {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buffered.Flush()
		for chunk := make([]byte, 64<<10); ; {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}))
	t.Cleanup(engine.Close)
	return engine
}

// Closing the upstream alone leaves the hop blocked writing to a client that stopped reading: its
// slot held, nothing metered, and a drain waiting on it for good. The cap and a drain close the
// client's side too, the read timeout ends it well before either, and the hop says which it was.
func TestARealtimeSessionWhoseClientStoppedReadingIsStillEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		opts    Options
		end     func(*Proxy)
		want    string
		wantCut string
	}{
		"at its max duration": {opts: Options{RealtimeMaxDuration: 150 * time.Millisecond}, want: reasonMaxDuration},
		"at a drain": {end: func(p *Proxy) {
			// Long enough for the flood to fill the client and block the hop in its write.
			time.Sleep(200 * time.Millisecond)
			p.CloseRealtime()
		}, want: reasonDraining},
		// Long before either: the wait any client that stops reading a response is given.
		"once the read timeout passes": {opts: Options{ReadTimeout: 150 * time.Millisecond},
			want: reasonClientIdle, wantCut: domain.CutClientLeft},
	} {
		t.Run(name, func(t *testing.T) {
			engine := floodEngine(t)
			p := New(tc.opts, quiet())
			ended := make(chan Outcome, 1)
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var out Outcome
				p.Forward(w, r, engine.URL, false, false, vendor.Engine, ModelSwap{}, &out)
				ended <- out
			}))
			t.Cleanup(front.Close)

			client, err := net.Dial("tcp", front.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer client.Close()
			_, _ = io.WriteString(client, "GET /v1/realtime HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			// The status line, and nothing after it.
			if status, err := bufio.NewReader(client).ReadString('\n'); err != nil || !strings.Contains(status, "101") {
				t.Fatalf("status line %q, err %v, want a 101", status, err)
			}

			if tc.end != nil {
				tc.end(p)
			}
			select {
			case out := <-ended:
				if out.Reason != tc.want || out.Cut != tc.wantCut {
					t.Errorf("reason = %q, cut = %q, want %q and %q", out.Reason, out.Cut, tc.want, tc.wantCut)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the hop outlived its session, blocked on the client")
			}
		})
	}
}

// The clock is on a client with bytes to take, not on the session: one nobody is speaking into
// stays open past the read timeout, and ends when the client hangs up, as nobody's cut.
func TestAQuietRealtimeSessionIsNotCutAtTheReadTimeout(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buffered.Flush()
		_, _ = buffered.ReadByte()
	}))
	t.Cleanup(engine.Close)

	const limit = 100 * time.Millisecond
	p := New(Options{ReadTimeout: limit}, quiet())
	ended := make(chan Outcome, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out Outcome
		p.Forward(w, r, engine.URL, false, false, vendor.Engine, ModelSwap{}, &out)
		ended <- out
	}))
	t.Cleanup(front.Close)

	client, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	_, _ = io.WriteString(client, "GET /v1/realtime HTTP/1.1\r\nHost: gateway\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	if status, err := bufio.NewReader(client).ReadString('\n'); err != nil || !strings.Contains(status, "101") {
		t.Fatalf("status line %q, err %v, want a 101", status, err)
	}

	select {
	case out := <-ended:
		t.Fatalf("a quiet session was ended: reason %q, cut %q", out.Reason, out.Cut)
	case <-time.After(4 * limit):
	}
	client.Close()
	select {
	case out := <-ended:
		if out.Reason != "" || out.Cut != "" {
			t.Errorf("reason = %q, cut = %q, want neither for a client that hung up", out.Reason, out.Cut)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the hop outlived its client")
	}
}
