package http

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const (
	frameData     = 0x0
	frameHeaders  = 0x1
	frameSettings = 0x4
	frameGoAway   = 0x7

	flagEndStream  = 0x1
	flagEndHeaders = 0x4

	clientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	// hpackStatus200 is `:status: 200` out of the static table.
	hpackStatus200 = 0x88
)

// leavingUpstream speaks HTTP/2 by hand, as net/http's server never refuses a stream it has read.
// Its first connection reads a request whole and then says GOAWAY with no stream taken; every
// later one answers 200. It remembers the body each connection was sent.
type leavingUpstream struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (u *leavingUpstream) serve(_ *http.Server, conn *tls.Conn, _ http.Handler) {
	defer conn.Close()
	if _, err := io.ReadFull(conn, make([]byte, len(clientPreface))); err != nil {
		return
	}
	writeFrame(conn, frameSettings, 0, 0, nil)
	stream, body, err := readRequest(conn)
	if err != nil {
		return
	}
	u.mu.Lock()
	u.bodies = append(u.bodies, body)
	first := len(u.bodies) == 1
	u.mu.Unlock()
	if first {
		writeFrame(conn, frameGoAway, 0, 0, make([]byte, 8)) // last stream 0, NO_ERROR
	} else {
		writeFrame(conn, frameHeaders, flagEndStream|flagEndHeaders, stream, []byte{hpackStatus200})
	}
	_, _ = io.Copy(io.Discard, conn)
}

func writeFrame(w io.Writer, kind, flags byte, stream uint32, payload []byte) {
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(payload))<<8|uint32(kind))
	frame = binary.BigEndian.AppendUint32(append(frame, flags), stream)
	_, _ = w.Write(append(frame, payload...))
}

// readRequest reads frames up to the end of one request's body.
func readRequest(r io.Reader) (stream uint32, body []byte, err error) {
	header := make([]byte, 9)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			return 0, nil, err
		}
		payload := make([]byte, binary.BigEndian.Uint32(header)>>8)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if header[3] != frameData {
			continue
		}
		body = append(body, payload...)
		if header[4]&flagEndStream != 0 {
			return binary.BigEndian.Uint32(header[5:]), body, nil
		}
	}
}

// An upstream that closes its connection gracefully names the streams it never took. Those are
// sent again on a fresh connection, body and all: the client sees nothing of it, and the target is
// not counted as failing.
func TestARequestAGoAwayLeftUntakenIsSentAgain(t *testing.T) {
	upstream := &leavingUpstream{}
	server := httptest.NewUnstartedServer(nil)
	server.TLS = &tls.Config{NextProtos: []string{"h2"}}
	server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){"h2": upstream.serve}
	server.StartTLS()
	t.Cleanup(server.Close)

	f := newFixture(t, jsonEngine(`{}`))
	f.store.Routes["qwen3-4b"][0].EngineURL = server.URL

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[{"role":"user","content":"hi"}]}`)
	if resp.Code != http.StatusOK {
		t.Errorf("status = %d, body = %s, want 200 off the second connection", resp.Code, resp.Body)
	}
	if failures := f.store.Failures[server.URL]; failures != 0 {
		t.Errorf("failures = %d, want a GOAWAY not to count against the target", failures)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.bodies) != 2 || len(upstream.bodies[0]) == 0 || !bytes.Equal(upstream.bodies[0], upstream.bodies[1]) {
		t.Errorf("bodies sent = %q, want the same one twice", upstream.bodies)
	}
}
