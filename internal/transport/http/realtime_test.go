package http

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository/memory"
	"github.com/frappe/pathway/internal/transport/http/proxy"
)

// A realtime session is a WebSocket upgrade: a GET with no body, so the model cannot come from
// where every other request puts it. It comes from the query string, which is where the OpenAI
// realtime API puts it — and the connection then has to survive being handed to the engine.

// echoEngine accepts an upgrade, answers 101, and echoes one line back so the test can prove bytes
// move in both directions after the handover.
func echoEngine(t *testing.T) *httptest.Server {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "the upgrade headers did not survive the hop", http.StatusBadRequest)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("engine could not hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()

		line, err := buf.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = buf.WriteString("echo:" + line)
		_ = buf.Flush()
	}))
	t.Cleanup(engine.Close)
	return engine
}

func realtimeStore(t *testing.T, engineURL, output string) *memory.Store {
	t.Helper()
	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{
		Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000,
	}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("nemotron-asr")}
	store.Routes["nemotron-asr"] = []domain.Route{{
		EngineURL: engineURL, Healthy: true, Deployment: "pod-1",
		Kind: "direct", OutputModalities: []string{output}, Pricing: free,
	}}
	return store
}

// upgrade dials the gateway directly and speaks raw HTTP, because an upgrade is exactly the thing
// an http.Client will not hand back.
func upgrade(t *testing.T, front *httptest.Server, target string) (*http.Response, *bufio.ReadWriter, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	request := "GET " + target + " HTTP/1.1\r\n" +
		"Host: gateway\r\n" +
		"Authorization: Bearer " + secret + "\r\n" +
		"Connection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}
	buf := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	resp, err := http.ReadResponse(buf.Reader, nil)
	if err != nil {
		conn.Close()
		t.Fatalf("read response: %v", err)
	}
	return resp, buf, conn
}

// The whole point: the model is read from the query, the request routes, the 101 comes back, and
// the connection carries bytes both ways afterwards.
func TestARealtimeUpgradeReachesTheEngineAndCarriesBytes(t *testing.T) {
	engine := echoEngine(t)
	store := realtimeStore(t, engine.URL, "transcription")
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, buf, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101 — the upgrade did not survive the gateway", resp.StatusCode)
	}
	if _, err := buf.WriteString("hello\n"); err != nil {
		t.Fatalf("write after upgrade: %v", err)
	}
	if err := buf.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	line, err := buf.ReadString('\n')
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if strings.TrimSpace(line) != "echo:hello" {
		t.Errorf("echo = %q, want %q", strings.TrimSpace(line), "echo:hello")
	}

	// Metering is deferred and a hijacked handler does not return until the session ends, so usage
	// lands at DISCONNECT — an open session is unbilled while it stays open. Nothing waits on such a
	// handler (httptest.Close included), so poll through Drain, which locks and cannot race.
	conn.Close()
	var drained map[string]map[string]map[string]string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		snapshot, err := store.Repositories().Usage.Drain(context.Background(), "d", nil)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if len(snapshot["d"]) > 0 {
			drained = snapshot["d"]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := drained["abc123"][domain.DayOf(time.Now())]["request_count"]; got != "1" {
		t.Errorf("request_count = %q, want 1 once the session closed", got)
	}
}

// No model in the query is the same refusal a body with no model gets. It must not reach an engine.
func TestARealtimeUpgradeWithNoModelIsRefused(t *testing.T) {
	engine := echoEngine(t)
	store := realtimeStore(t, engine.URL, "transcription")
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime")
	defer conn.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

// The grant check still applies — an upgrade is not a way around it.
func TestARealtimeUpgradeStillNeedsTheGrant(t *testing.T) {
	engine := echoEngine(t)
	store := realtimeStore(t, engine.URL, "transcription")
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("something-else")}
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

// The realtime twin of the modelmap transform. A container advertising its own name 400s the Grove
// id — and the transform never sees an upgrade, because an upgrade has no body to rewrite.
func TestARealtimeUpgradeCarriesTheUpstreamsOwnModelID(t *testing.T) {
	seen := make(chan string, 1)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Query().Get("model")
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("engine could not hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
	}))
	t.Cleanup(engine.Close)

	store := realtimeStore(t, engine.URL, "transcription")
	route := store.Routes["nemotron-asr"][0]
	route.UpstreamModel = "nemotron-3.5-asr-streaming-0.6b"
	store.Routes["nemotron-asr"] = []domain.Route{route}

	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	select {
	case got := <-seen:
		if got != "nemotron-3.5-asr-streaming-0.6b" {
			t.Errorf("upstream was asked for %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the engine was never reached")
	}
}

// Blank is every route we run ourselves: the engine answers to the Grove id, so rewriting it would
// ask for a name nothing serves.
func TestARealtimeUpgradeWithNoUpstreamModelIsUntouched(t *testing.T) {
	seen := make(chan string, 1)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Query().Get("model")
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
	}))
	t.Cleanup(engine.Close)

	front := httptest.NewServer(buildHandler(t, realtimeStore(t, engine.URL, "transcription"), config.Config{}, 0))
	t.Cleanup(front.Close)

	_, _, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()

	select {
	case got := <-seen:
		if got != "nemotron-asr" {
			t.Errorf("upstream was asked for %q, want the id the caller sent", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the engine was never reached")
	}
}

func TestARealtimeSessionMetersAudioSecondsAndCost(t *testing.T) {
	engine := echoEngine(t)
	store := realtimeStore(t, engine.URL, "transcription")
	route := store.Routes["nemotron-asr"][0]
	route.Pricing = &domain.Pricing{
		ID: "mp-asr",
		Counters: domain.CounterTable{
			{Name: "request_count", Divisor: 1},
			{Name: "audio_seconds", Divisor: 60},
		},
		Rates: map[string]int64{"audio_seconds": 6_000_000},
	}
	store.Routes["nemotron-asr"] = []domain.Route{route}

	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	time.Sleep(50 * time.Millisecond)
	conn.Close()

	var drained map[string]map[string]map[string]string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		snapshot, err := store.Repositories().Usage.Drain(context.Background(), "d", nil)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if len(snapshot["d"]) > 0 {
			drained = snapshot["d"]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	day := drained["abc123"][domain.DayOf(time.Now())]
	if day["audio_seconds"] == "" || day["audio_seconds"] == "0" {
		t.Errorf("audio_seconds = %q, want >= 1", day["audio_seconds"])
	}
	if day["p:mp-asr:audio_seconds"] != day["audio_seconds"] {
		t.Errorf("p:mp-asr:audio_seconds = %q, want %q", day["p:mp-asr:audio_seconds"], day["audio_seconds"])
	}
	if day["cost"] == "" || day["cost"] == "0" {
		t.Errorf("cost = %q, want > 0 when audio_seconds is priced", day["cost"])
	}
}

func TestARealtimeSessionIsClosedAtMaxDuration(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		_, _ = buf.ReadByte()
	}))
	t.Cleanup(engine.Close)

	store := realtimeStore(t, engine.URL, "transcription")
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0, func(s *Services) {
		s.Proxy.Reconfigure(proxy.Options{RealtimeMaxDuration: 150 * time.Millisecond})
	}))
	t.Cleanup(front.Close)

	started := time.Now()
	resp, buf, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	done := make(chan error, 1)
	go func() {
		_, err := buf.ReadByte()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected EOF/error when gateway closed the session")
		}
		if elapsed := time.Since(started); elapsed < 100*time.Millisecond {
			t.Fatalf("session closed too early: %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session stayed open past RealtimeMaxDuration")
	}

	var drained map[string]map[string]map[string]string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		snapshot, err := store.Repositories().Usage.Drain(context.Background(), "d", nil)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if len(snapshot["d"]) > 0 {
			drained = snapshot["d"]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	day := drained["abc123"][domain.DayOf(time.Now())]
	if day["request_count"] != "1" {
		t.Errorf("request_count = %q, want 1", day["request_count"])
	}
	if day["audio_seconds"] == "" || day["audio_seconds"] == "0" {
		t.Errorf("audio_seconds = %q, want >= 1", day["audio_seconds"])
	}
}

func TestCloseRealtimeClosesAndMetersOpenSession(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		_, _ = buf.ReadByte()
	}))
	t.Cleanup(engine.Close)

	store := realtimeStore(t, engine.URL, "transcription")
	var px *proxy.Proxy
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0, func(s *Services) {
		px = s.Proxy
	}))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime?model=nemotron-asr")
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	px.CloseRealtime()

	snapshot, err := store.Repositories().Usage.Drain(context.Background(), "d", nil)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	day := snapshot["d"]["abc123"][domain.DayOf(time.Now())]
	if day["request_count"] != "1" || day["audio_seconds"] == "" || day["audio_seconds"] == "0" {
		t.Errorf("drained = %v, want request_count=1 and audio_seconds>=1", day)
	}
}

func TestAProviderRealtimeRouteRewritesModelPreservesQueryAndMeters(t *testing.T) {
	type seenReq struct {
		model, intent, auth string
	}
	seen := make(chan seenReq, 1)
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- seenReq{
			model:  r.URL.Query().Get("model"),
			intent: r.URL.Query().Get("intent"),
			auth:   r.Header.Get("Authorization"),
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		_, _ = buf.ReadByte()
	}))
	t.Cleanup(vendor.Close)

	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{
		Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000,
	}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("morph/transcribe-live")}
	store.Routes["morph/transcribe-live"] = []domain.Route{{
		EngineURL:        vendor.URL,
		Healthy:          true,
		Kind:             "provider",
		Vendor:           "morph",
		Dialect:          domain.DialectOpenAI,
		UpstreamModel:    "morph-transcribe-live",
		Credentials:      []domain.Credential{{ID: "k-morph-1", Secret: "morph-secret"}},
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"transcription"},
		Pricing:          free,
	}}
	front := httptest.NewServer(buildHandler(t, store, config.Config{}, 0))
	t.Cleanup(front.Close)

	resp, _, conn := upgrade(t, front, "/openai/v1/realtime?intent=transcription&model=morph/transcribe-live")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	got := <-seen
	if got.model != "morph-transcribe-live" || got.intent != "transcription" || got.auth != "Bearer morph-secret" {
		conn.Close()
		t.Fatalf("upstream saw %+v, want model=morph-transcribe-live intent=transcription auth=Bearer morph-secret", got)
	}
	conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := store.Repositories().Usage.Drain(context.Background(), "d", nil)
		if err == nil && snapshot["d"]["abc123"][domain.DayOf(time.Now())]["audio_seconds"] != "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("provider realtime session was not metered in audio_seconds")
}
