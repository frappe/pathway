package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/vendor"
	"github.com/frappe/pathway/internal/transport/respond"
)

func quiet() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

func tlsEngine(t *testing.T) *httptest.Server {
	t.Helper()
	// httptest signs its own certificate, which is exactly what an engine inside the VPC does and
	// exactly what a vendor on the public internet must never be able to get away with.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(server.Close)
	return server
}

// forward is a hop to an engine of ours, or to a vendor the table does not name.
func forward(p *Proxy, target string, external bool) Outcome {
	if external {
		return forwardAs(p, target, vendor.Default)
	}
	return forwardAs(p, target, vendor.Engine)
}

// forwardAs is a hop to an upstream of the given type; external when it is not our engine.
func forwardAs(p *Proxy, target string, upstream vendor.Vendor) Outcome {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	var out Outcome
	p.Forward(httptest.NewRecorder(), r, target, upstream != vendor.Engine, false, upstream, ModelSwap{}, &out)
	return out
}

// The fleet default is off because an engine answers on a certificate we signed ourselves. A
// vendor hop carries that vendor's API key over the public internet, so an unverified one hands the
// key to whoever answers the address.
func TestAnExternalHopVerifiesTheCertificateWhateverTheFleetDefaultIs(t *testing.T) {
	engine := tlsEngine(t)
	p := New(Options{VerifyUpstream: false}, quiet())

	if outcome := forward(p, engine.URL, true); outcome.Status != 0 {
		t.Errorf("external hop to an untrusted certificate returned %d, want a failed hop", outcome.Status)
	}
}

// The same address, dialled as one of ours, still trusts the self-signed certificate — otherwise
// this change would take every engine hop down with it.
func TestAnInternalHopStillHonoursTheFleetDefault(t *testing.T) {
	engine := tlsEngine(t)
	p := New(Options{VerifyUpstream: false}, quiet())

	if outcome := forward(p, engine.URL, false); outcome.Status != http.StatusOK {
		t.Errorf("internal hop returned %d, want 200", outcome.Status)
	}
}

// Both hops reach one host. Pooling on the address alone would let the external one ride a
// connection already dialled without checks.
func TestOneHostGetsATransportPerVerificationSetting(t *testing.T) {
	engine := tlsEngine(t)
	p := New(Options{VerifyUpstream: false}, quiet())

	if outcome := forward(p, engine.URL, false); outcome.Status != http.StatusOK {
		t.Fatalf("internal hop returned %d, want 200", outcome.Status)
	}
	if outcome := forward(p, engine.URL, true); outcome.Status != 0 {
		t.Errorf("external hop reused the unverified pool and returned %d", outcome.Status)
	}
}

// A reload that moves the keepalive must reach the transports dialled after it.
func TestTheKeepaliveTimeoutReachesTheTransport(t *testing.T) {
	base, _ := url.Parse("https://engine.internal")
	p := New(Options{}, quiet())
	if got := p.transportFor(base, false).(*http.Transport).IdleConnTimeout; got != 300*time.Second {
		t.Errorf("default idle close = %v, want 300s", got)
	}
	p.Reconfigure(Options{KeepaliveTimeout: 10 * time.Minute})
	if got := p.transportFor(base, false).(*http.Transport).IdleConnTimeout; got != 10*time.Minute {
		t.Errorf("idle close after a reconfigure = %v, want 10m", got)
	}
}

// A reload that moves nothing a transport is built with must not cost every upstream a redial.
func TestAReloadThatChangesNoTransportSettingKeepsThePool(t *testing.T) {
	base, _ := url.Parse("https://engine.internal")
	p := New(Options{}, quiet())
	before := p.transportFor(base, false)
	p.Reconfigure(Options{StreamTimeline: true, RealtimeTick: time.Minute, RealtimeMaxDuration: time.Hour})
	if p.transportFor(base, false) != before {
		t.Error("the pool was dropped by a reload that changed no transport setting")
	}
	if !p.streamTimeline() {
		t.Error("the reload's own change did not land")
	}
}

// A hop reads the options a reload is replacing; under -race this fails if it reads them unlocked.
func TestAReloadUnderTrafficIsNoRace(t *testing.T) {
	base, _ := url.Parse("https://engine.internal")
	p := New(Options{}, quiet())
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		for i := range 200 {
			p.Reconfigure(Options{VerifyUpstream: i%2 == 0})
		}
	}()
	for range 200 {
		p.transportFor(base, false)
	}
	<-reloaded
}

// A connection dialled again to a host resumes the TLS session of the one before it.
func TestARedialResumesTheTLSSession(t *testing.T) {
	engine := tlsEngine(t)
	base, _ := url.Parse(engine.URL)
	transport := New(Options{}, quiet()).transportFor(base, false).(*http.Transport)
	client := &http.Client{Transport: transport}
	var resumed bool
	for range 2 {
		resp, err := client.Get(engine.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		resumed = resp.TLS.DidResume
		transport.CloseIdleConnections()
	}
	if !resumed {
		t.Error("the second connection handshook in full")
	}
}

// deadClient is a browser tab closed mid-stream: the response writer refuses the copy, which is
// what makes net/http's ReverseProxy panic with http.ErrAbortHandler.
type deadClient struct{ *httptest.ResponseRecorder }

func (deadClient) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func (d deadClient) Unwrap() http.ResponseWriter { return d.ResponseRecorder }

// leavingClient is one that hangs up as the first bytes of the answer reach it.
type leavingClient struct {
	deadClient
	leave func()
}

func (c leavingClient) Write(p []byte) (int, error) {
	c.leave()
	return c.deadClient.Write(p)
}

// Past carryLimit the tee keeps only the tail of a body. The usage object is in that tail, so the
// request must still meter — under the limit and over it.
func TestUsageSurvivesABodyPastTheCarryLimit(t *testing.T) {
	for name, padding := range map[string]int{"under": carryLimit / 2, "over": carryLimit * 2} {
		body := `{"choices":[{"text":"` + strings.Repeat("a", padding) +
			`"}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`
		tee := newUsageTee(io.NopCloser(strings.NewReader(body)), false)
		if _, err := io.Copy(io.Discard, tee); err != nil {
			t.Fatal(err)
		}
		if u, ok := domain.ParseUsage([]byte(tee.Usage())); !ok || u.Total != 9 {
			t.Errorf("%s the limit: got %+v ok=%v, want Total=9", name, u, ok)
		}
	}
}

// A client that hangs up mid-stream unwinds Forward through the panic, but the vendor billed
// whatever it had already generated — so the usage frame the tee caught must still reach the
// caller, or every abandoned stream meters as zero tokens.
func TestUsageSurvivesAClientHangup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`+"\n\n")
	}))
	t.Cleanup(server.Close)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	// ReverseProxy only panics on a copy error when it can tell it is serving a real connection.
	r = r.WithContext(context.WithValue(r.Context(), http.ServerContextKey, &http.Server{}))

	var out Outcome
	func() {
		defer func() {
			if p := recover(); p == nil {
				t.Fatal("a refused copy did not abort the handler")
			} else if !errors.Is(p.(error), http.ErrAbortHandler) {
				t.Fatalf("panic = %v, want ErrAbortHandler", p)
			}
		}()
		New(Options{}, quiet()).Forward(deadClient{httptest.NewRecorder()}, r, server.URL, false, false,
			vendor.Engine, ModelSwap{}, &out)
	}()

	if !strings.Contains(out.Usage, `"total_tokens":9`) {
		t.Errorf("usage lost to the hangup: %q", out.Usage)
	}
	if at, _ := out.Hop.stamps(); at[hopDone].IsZero() {
		t.Error("the hop's end was not stamped through the unwind")
	}
}

// An Anthropic stream reports the prompt on its first event and the output on its last, so both
// lines reach the caller. A response with one usage line has no start.
func TestTheFirstAndLastUsageLinesAreBothKept(t *testing.T) {
	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"usage":{"input_tokens":66,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":26}}` + "\n\n"
	for name, tc := range map[string]struct{ contentType, body, start, last string }{
		"split": {"text/event-stream; charset=utf-8", stream, `"input_tokens":66`, `"output_tokens":26`},
		"whole": {"application/json", `{"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`, "", `"total_tokens":9`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", tc.contentType)
			_, _ = io.WriteString(w, tc.body)
		}))
		t.Cleanup(server.Close)

		out := forward(New(Options{}, quiet()), server.URL, false)
		if !strings.Contains(out.Usage, tc.last) || (tc.start == "") != (out.UsageStart == "") ||
			!strings.Contains(out.UsageStart, tc.start) {
			t.Errorf("%s: start %q, last %q", name, out.UsageStart, out.Usage)
		}
	}
}

// A compressed body is one the tee cannot read, so the upstream is never offered the choice.
func TestTheUpstreamIsNeverAskedToCompress(t *testing.T) {
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Accept-Encoding")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(server.Close)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	r.Header.Set("Accept-Encoding", "gzip, br")
	var out Outcome
	New(Options{}, quiet()).Forward(httptest.NewRecorder(), r, server.URL, false, false, vendor.Engine, ModelSwap{}, &out)
	if out.Status != http.StatusOK || asked != "" {
		t.Errorf("status %d, upstream saw Accept-Encoding %q", out.Status, asked)
	}
}

// OpenAI prints a body that is not streamed over many lines, as measured on the wire: the line
// that names "usage" holds none of it. The body is one document and is read as one.
func TestUsageIsReadOutOfABodyPrintedOverManyLines(t *testing.T) {
	body := "{\n  \"id\": \"chatcmpl-1\",\n  \"object\": \"chat.completion\",\n  \"choices\": [\n    {\n" +
		"      \"message\": {\n        \"content\": \"the \\\"usage\\\" of a word\"\n      }\n    }\n  ],\n" +
		"  \"usage\": {\n    \"prompt_tokens\": 2328,\n    \"completion_tokens\": 16,\n    \"total_tokens\": 2344,\n" +
		"    \"prompt_tokens_details\": {\n      \"cached_tokens\": 0,\n      \"cache_write_tokens\": 2325\n    }\n  },\n" +
		"  \"system_fingerprint\": null\n}\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	out := forward(New(Options{}, quiet()), server.URL, false)
	u, ok := domain.ParseUsage([]byte(out.Usage))
	if !ok || u.Prompt != 2328 || u.Completion != 16 || u.CacheWrite != 2325 || out.UsageStart != "" {
		t.Errorf("got %+v ok=%v start=%q", u, ok, out.UsageStart)
	}
}

// The same printed body, too long to hold whole: its tail still carries the usage.
func TestUsageIsReadOutOfTheTailOfALongPrintedBody(t *testing.T) {
	body := "{\n  \"choices\": [\n    {\n      \"text\": \"" + strings.Repeat("a\\n", carryLimit) + "\"\n    }\n  ],\n" +
		"  \"usage\": {\n    \"prompt_tokens\": 7,\n    \"completion_tokens\": 2,\n    \"total_tokens\": 9\n  }\n}\n"
	tee := newUsageTee(io.NopCloser(strings.NewReader(body)), false)
	if _, err := io.Copy(io.Discard, tee); err != nil {
		t.Fatal(err)
	}
	if u, ok := domain.ParseUsage([]byte(tee.Usage())); !ok || u.Total != 9 || len(tee.Usage()) > carryLimit {
		t.Errorf("got %+v ok=%v from %d bytes", u, ok, len(tee.Usage()))
	}
}

// A client that leaves before the upstream answers is nobody's failure: the upstream is told to
// stop, the line reads 499 and not 502, and the hop carries no status to count against anyone.
func TestAClientThatLeavesBeforeTheAnswerIsNotAFailedHop(t *testing.T) {
	told := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// A server only notices its peer closing once the request body has been read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		close(told)
	}))
	t.Cleanup(server.Close)

	ctx, leave := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
	time.AfterFunc(50*time.Millisecond, leave)
	recorder := httptest.NewRecorder()
	var out Outcome
	New(Options{}, quiet()).Forward(recorder, r, server.URL, false, false, vendor.Engine, ModelSwap{}, &out)

	if out.Cut != domain.CutClientLeft || out.Class != domain.ClassCancelled || out.Status != 0 || recorder.Code != StatusClientClosed {
		t.Errorf("cut %q, class %q, upstream status %d, answered %d", out.Cut, out.Class, out.Status, recorder.Code)
	}
	select {
	case <-told:
	case <-time.After(2 * time.Second):
		t.Error("the upstream was never told to stop")
	}
}

// The read timeout bounds silence, not length: a stream that keeps talking outlives it, one that
// stops is cut and says so.
func TestAnUpstreamGoneSilentIsCutAndASlowOneIsNot(t *testing.T) {
	const limit = 200 * time.Millisecond
	frame := `data: {"choices":[{"delta":{"content":"w"}}],"usage":null}` + "\n\n"
	for name, tc := range map[string]struct {
		frames int
		silent bool
		cut    string
	}{
		"slow":   {frames: 6, cut: ""},
		"silent": {frames: 2, silent: true, cut: domain.CutUpstreamIdle},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			for range tc.frames {
				_, _ = io.WriteString(w, frame)
				w.(http.Flusher).Flush()
				time.Sleep(limit / 3)
			}
			if tc.silent {
				<-r.Context().Done()
			}
		}))
		t.Cleanup(server.Close)

		start := time.Now()
		out := forward(New(Options{ReadTimeout: limit}, quiet()), server.URL, false)
		if out.Cut != tc.cut || out.Status != http.StatusOK {
			t.Errorf("%s: cut %q, status %d, want cut %q", name, out.Cut, out.Status, tc.cut)
		}
		if want := map[bool]string{true: domain.ClassTimeout, false: ""}[tc.silent]; out.Class != want {
			t.Errorf("%s: class %q, want %q", name, out.Class, want)
		}
		if elapsed := time.Since(start); tc.silent && elapsed > 10*limit {
			t.Errorf("%s: held for %s past a limit of %s", name, elapsed, limit)
		}
	}
}

// An upstream that answers 200 and then breaks off is marked, so the request can be found.
func TestAnUpstreamThatBreaksOffIsMarked(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"w"}}],"usage":null}`+"\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)

	if out := forward(New(Options{}, quiet()), server.URL, false); out.Cut != domain.CutUpstream || out.Status != http.StatusOK {
		t.Errorf("cut %q, status %d", out.Cut, out.Status)
	}
}

// A stream cut inside a frame is billed by the last frame that arrived whole: an engine of ours
// reports the running count on every chunk.
func TestACutStreamKeepsItsLastWholeUsageFrame(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"usage":{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}}`+"\n\n"+
			`data: {"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`+"\n\n"+
			`data: {"usage":{"prompt_tokens":7,"comple`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)

	out := forward(New(Options{}, quiet()), server.URL, false)
	if out.Cut != domain.CutUpstream || !strings.Contains(out.Usage, `"total_tokens":9`) ||
		!strings.Contains(out.UsageStart, `"total_tokens":8`) {
		t.Errorf("cut %q, start %q, last %q", out.Cut, out.UsageStart, out.Usage)
	}
}

// An upstream may report its running count on more than one message_delta. A messages stream cut
// midway is then counted by the newest of them that arrived whole: its output, and its prompt
// where it carries one, else the prompt of message_start.
func TestACutMessagesStreamIsCountedByItsNewestUsageLine(t *testing.T) {
	const start = "event: message_start\n" + `data: {"type":"message_start","message":{"usage":` +
		`{"input_tokens":100,"cache_read_input_tokens":40,"output_tokens":1}}}` + "\n\n"
	delta := func(usage string) string {
		return "event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":null},"usage":` + usage + "}\n\n"
	}
	for name, tc := range map[string]struct {
		deltas [2]string
		want   domain.Usage
	}{
		"the running output alone": {
			[2]string{`{"output_tokens":9}`, `{"output_tokens":20}`},
			domain.Usage{Prompt: 140, Completion: 20, Total: 160, Cached: 40},
		},
		"the running prompt as well": {
			[2]string{
				`{"input_tokens":100,"cache_read_input_tokens":40,"output_tokens":9}`,
				`{"input_tokens":300,"cache_read_input_tokens":40,"output_tokens":20}`,
			},
			domain.Usage{Prompt: 340, Completion: 20, Total: 360, Cached: 40},
		},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, start+delta(tc.deltas[0])+delta(tc.deltas[1])+
				"event: message_delta\n"+`data: {"type":"message_delta","usage":{"output_to`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		t.Cleanup(server.Close)

		out := forward(New(Options{}, quiet()), server.URL, false)
		got, ok := domain.ParseSplitUsage([]byte(out.UsageStart), []byte(out.Usage))
		if out.Cut != domain.CutUpstream || !ok || got != tc.want {
			t.Errorf("%s: cut %q, got %+v ok=%v, want %+v", name, out.Cut, got, ok, tc.want)
		}
	}
}

// A hop set to complete is read to the upstream's last byte after its client has gone, and the
// upstream is never told: the vendor bills the whole answer, so the whole answer is counted. One
// set to cancel lets the upstream go and counts what had arrived.
func TestAHopSetToCompleteOutlivesItsClient(t *testing.T) {
	const start = "event: message_start\n" + `data: {"type":"message_start","message":{"usage":` +
		`{"input_tokens":28,"output_tokens":2}}}` + "\n\n"
	const end = "event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":626}}` + "\n\n"
	for name, tc := range map[string]struct {
		complete bool
		want     int
	}{"complete": {true, 626}, "cancel": {false, 2}} {
		left, told := make(chan struct{}), make(chan bool, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, start)
			w.(http.Flusher).Flush()
			<-left
			if !tc.complete {
				// The rest is written only once the gateway has let go, so none of it can be read.
				<-r.Context().Done()
			}
			told <- r.Context().Err() != nil
			_, _ = io.WriteString(w, end)
		}))
		t.Cleanup(server.Close)

		ctx, hangUp := context.WithCancel(context.WithValue(context.Background(), http.ServerContextKey, &http.Server{}))
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`)).WithContext(ctx)
		// Gone as the first event reaches it, so that event is read whichever way the row is set.
		client := leavingClient{deadClient{httptest.NewRecorder()}, sync.OnceFunc(func() { hangUp(); close(left) })}
		var out Outcome
		func() {
			defer func() { _ = recover() }()
			New(Options{}, quiet()).Forward(client, r, server.URL, true, tc.complete, vendor.Engine, ModelSwap{}, &out)
		}()

		got, ok := domain.ParseSplitUsage([]byte(out.UsageStart), []byte(out.Usage))
		if !ok || got.Prompt != 28 || got.Completion != tc.want {
			t.Errorf("%s: counted %+v ok=%v, want 28 in and %d out", name, got, ok, tc.want)
		}
		if wasTold := <-told; wasTold == tc.complete {
			t.Errorf("%s: upstream cancelled = %v", name, wasTold)
		}
		if tc.complete && (out.Cut != domain.CutClientLeft || out.Status != http.StatusOK) {
			t.Errorf("complete: cut %q status %d, want the client's cut on a 200", out.Cut, out.Status)
		}
	}
}

// A client sees only what it needs of an upstream's headers. A vendor's ids, cookies, rate limits
// and our own ingress's headers stop at the gateway.
func TestOnlyTheRelayedHeadersReachTheClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range map[string]string{
			"Content-Type": "application/json", "Cache-Control": "no-store", "Retry-After": "7",
			"Set-Cookie": "__cf_bm=1", "Alt-Svc": `h3=":443"`, "Via": "1.1 google", "Server": "vendor",
			"Strict-Transport-Security": "max-age=1", "X-Ratelimit-Remaining-Requests": "9",
			"X-Baseten-Model-Id": "abc", "Openai-Organization": "org", "X-Request-Id": "theirs",
			"Request-Id": "theirs", "X-Grove-Engine": "MD-1", "X-Grove-Reason": "no-replica",
		} {
			w.Header().Set(name, value)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)

	out, w := forwardOn(New(Options{}, quiet()), server.URL, domain.DialectOpenAI)
	got := []string{}
	for name := range w.Header() {
		if name != "Content-Length" && name != "Date" {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	if want := []string{"Cache-Control", "Content-Type", "Retry-After"}; !slices.Equal(got, want) {
		t.Errorf("headers = %v, want %v", got, want)
	}
	if out.Deployment != "MD-1" || out.Reason != "no-replica" {
		t.Errorf("outcome = %+v; what the gateway reads off an ingress must still be read", out)
	}
}

// forwardOn is forward on a surface, keeping what the client received.
func forwardOn(p *Proxy, target, dialect string) (Outcome, *httptest.ResponseRecorder) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	r = r.WithContext(respond.WithDialect(r.Context(), dialect))
	w := httptest.NewRecorder()
	var out Outcome
	p.Forward(w, r, target, false, false, vendor.Engine, ModelSwap{}, &out)
	return out, w
}

// A wait for headers that runs out is a 504 that says so, not the 502 of a refused connection.
func TestAHeaderTimeoutIsA504(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // read to the end, or the server never sees the hop leave
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	out, w := forwardOn(New(Options{ReadTimeout: 100 * time.Millisecond}, quiet()), server.URL, domain.DialectOpenAI)
	if w.Code != http.StatusGatewayTimeout || !strings.Contains(w.Body.String(), "upstream timed out") {
		t.Errorf("status %d, body %s", w.Code, w.Body)
	}
	if out.Status != 0 {
		t.Errorf("outcome status = %d; a hop with no answer must stay 0 to count against the upstream", out.Status)
	}
	if out.Reason != "upstream timed out" || out.Class != domain.ClassTimeout {
		t.Errorf("reason = %q, class = %q; the access log must say why a hop gave no status", out.Reason, out.Class)
	}

	// A refused connection is the other way a hop gives no status.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	out, w = forwardOn(New(Options{}, quiet()), dead.URL, domain.DialectOpenAI)
	if w.Code != http.StatusBadGateway || out.Status != 0 || out.Reason != "upstream unavailable" || out.Class != domain.ClassTransient {
		t.Errorf("refused: status %d, outcome %d, reason %q, class %q", w.Code, out.Status, out.Reason, out.Class)
	}
}

// mutedListener hands out connections whose writes can be switched off: the far end still reads
// and thinks it answers, and nothing arrives — a peer that vanished without a FIN.
type mutedListener struct {
	net.Listener
	muted *atomic.Bool
}

func (l mutedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return mutedConn{Conn: conn, muted: l.muted}, nil
}

type mutedConn struct {
	net.Conn
	muted *atomic.Bool
}

func (c mutedConn) Write(p []byte) (int, error) {
	if c.muted.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

// An HTTP/2 connection that dies without a FIN would otherwise keep taking requests, each one
// hanging for the read timeout, until the kernel gave up on it. The ping closes it instead, and the
// next request dials a fresh one.
func TestAnUpstreamConnectionThatDiesQuietlyIsPingedOut(t *testing.T) {
	var muted, sawHTTP2 atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHTTP2.Store(r.ProtoMajor == 2)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	server.Listener = mutedListener{Listener: server.Listener, muted: &muted}
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	const ping = 50 * time.Millisecond
	p := New(Options{ReadTimeout: 100 * ping, PingAfter: ping, PingTimeout: ping}, quiet())
	if out := forward(p, server.URL, false); out.Status != http.StatusOK || !sawHTTP2.Load() {
		t.Fatalf("first hop: status %d, HTTP/2 %t, want 200 over HTTP/2", out.Status, sawHTTP2.Load())
	}

	muted.Store(true)
	start := time.Now()
	out, w := forwardOn(p, server.URL, domain.DialectOpenAI)
	if out.Status != 0 || w.Code != http.StatusBadGateway {
		t.Errorf("hop on the dead connection: outcome %d, client saw %d, want a failed hop and a 502", out.Status, w.Code)
	}
	if elapsed := time.Since(start); elapsed > 20*ping {
		t.Errorf("the dead connection held its request for %s, want it pinged out in about %s", elapsed, 2*ping)
	}

	muted.Store(false)
	if out := forward(p, server.URL, false); out.Status != http.StatusOK {
		t.Errorf("hop after the dead connection was closed returned %d, want 200 on a fresh one", out.Status)
	}
}

// A stream the upstream abandons ends in an error event the client's SDK raises on, in its own
// surface's shape, after whatever had already arrived. Usage and the cut are read as before.
func TestAnAbandonedStreamEndsInAnErrorEvent(t *testing.T) {
	const limit = 100 * time.Millisecond
	first := `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}` + "\n\n"
	for name, tc := range map[string]struct {
		dialect, sent, cut, want string
		silent                   bool
	}{
		"silent, openai": {domain.DialectOpenAI, first, domain.CutUpstreamIdle,
			first + `data: {"error":{"message":"upstream went silent","type":"api_error"}}` + "\n\n", true},
		"silent, anthropic": {domain.DialectAnthropic, first, domain.CutUpstreamIdle,
			first + "event: error\ndata: " + `{"error":{"message":"upstream went silent","type":"api_error"},"type":"error"}` + "\n\n", true},
		"broke off mid-line": {domain.DialectOpenAI, first + `data: {"cho`, domain.CutUpstream,
			first + `data: {"cho` + "\n\n" + `data: {"error":{"message":"upstream broke off the stream","type":"api_error"}}` + "\n\n", false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, tc.sent)
			w.(http.Flusher).Flush()
			if tc.silent {
				<-r.Context().Done()
				return
			}
			panic(http.ErrAbortHandler)
		}))
		t.Cleanup(server.Close)

		out, w := forwardOn(New(Options{ReadTimeout: limit}, quiet()), server.URL, tc.dialect)
		if got := w.Body.String(); got != tc.want {
			t.Errorf("%s: client got\n%q\nwant\n%q", name, got, tc.want)
		}
		if out.Cut != tc.cut {
			t.Errorf("%s: cut %q, want %q", name, out.Cut, tc.cut)
		}
		if !strings.Contains(out.Usage, `"prompt_tokens":3`) {
			t.Errorf("%s: usage lost: %q", name, out.Usage)
		}
	}
}

// stalledClient takes the first write and then nothing until released: a client that stopped
// reading while its connection stayed open.
type stalledClient struct {
	*httptest.ResponseRecorder
	writes  int
	release chan struct{}
}

func (c *stalledClient) Write(p []byte) (int, error) {
	if c.writes++; c.writes > 1 {
		<-c.release
	}
	return c.ResponseRecorder.Write(p)
}

// A client that stops taking a stream is not the upstream's silence. The upstream is still let go
// after the read timeout, but the cut is the client's, the hop counts against nobody, and a client
// that comes back is told it was the one that stopped.
func TestAClientThatStopsReadingIsNotTheUpstreamsSilence(t *testing.T) {
	const limit = 100 * time.Millisecond
	frame := `data: {"choices":[{"delta":{"content":"w"}}],"usage":null}` + "\n\n"
	told := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			_, _ = io.WriteString(w, frame)
			w.(http.Flusher).Flush()
			time.Sleep(limit / 10)
		}
		close(told)
	}))
	t.Cleanup(server.Close)

	client := &stalledClient{ResponseRecorder: httptest.NewRecorder(), release: make(chan struct{})}
	// The client comes back only once the upstream has been let go, or never is.
	go func() {
		select {
		case <-told:
		case <-time.After(20 * limit):
		}
		close(client.release)
	}()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	var out Outcome
	New(Options{ReadTimeout: limit}, quiet()).Forward(client, r, server.URL, false, false, vendor.Engine, ModelSwap{}, &out)

	if out.Cut != domain.CutClientLeft || out.Class != domain.ClassCancelled || domain.IsHopFailure("200", "", out.Cut) {
		t.Errorf("cut %q, class %q, want the client's cut and a hop that counts against nobody", out.Cut, out.Class)
	}
	select {
	case <-told:
	default:
		t.Error("the upstream was never let go")
	}
	want := `data: {"error":{"message":"client stopped reading the stream","type":"api_error"}}` + "\n\n"
	if got := client.Body.String(); !strings.HasSuffix(got, want) {
		t.Errorf("client got ...%q, want it to end in %q", got[max(0, len(got)-len(want)):], want)
	}
}

// A slow client does not use up the upstream's wait: each side has the whole limit to itself.
func TestASlowClientDoesNotUseUpTheUpstreamsWait(t *testing.T) {
	const limit = 300 * time.Millisecond
	upstream, feed := io.Pipe()
	cut := make(chan error, 1)
	body := newIdleBody(upstream, limit, func(cause error) { cut <- cause }, &Hop{})
	t.Cleanup(func() { _ = body.Close() })

	go func() { _, _ = feed.Write([]byte("first")) }()
	if _, err := body.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	// The client takes 0.6 of the limit over what was read, the upstream 0.6 over its next bytes.
	time.Sleep(6 * limit / 10)
	time.AfterFunc(6*limit/10, func() { _, _ = feed.Write([]byte("second")) })
	if _, err := body.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	select {
	case cause := <-cut:
		t.Errorf("cut for %q with neither side silent for the limit", cause)
	default:
	}
}

// A vendor's request id is read under whichever name that vendor's type says it sends it. An
// engine echoes our own id under those names, which is not a vendor's, so an internal hop keeps none.
func TestTheUpstreamRequestIDIsReadUnderEachVendorsName(t *testing.T) {
	for name, upstream := range map[string]vendor.Vendor{
		"X-Request-Id": vendor.Default, "Request-Id": vendor.Default, "X-Baseten-Request-Id": vendor.For("baseten"),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(name, "theirs")
			_, _ = io.WriteString(w, `{}`)
		}))
		t.Cleanup(server.Close)
		if out := forwardAs(New(Options{}, quiet()), server.URL, upstream); out.UpstreamRID != "theirs" {
			t.Errorf("%s: upstream rid = %q, want the vendor's", name, out.UpstreamRID)
		}
		if out := forward(New(Options{}, quiet()), server.URL, false); out.UpstreamRID != "" {
			t.Errorf("%s: an engine's echo kept as a vendor's id: %q", name, out.UpstreamRID)
		}
	}
}

// What a vendor says of the hop in its headers is kept for the access line, as its type reads
// them: its own timing, its own retries, and on a refusal its back-off. An engine has none of this
// to say.
func TestAVendorsAccountOfTheHopIsKeptForTheAccessLine(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range map[string]string{
			"Openai-Processing-Ms": "123", "X-Baseten-Model-Prediction-Attempts": "2", "Retry-After": "7",
		} {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)
	p := New(Options{}, quiet())

	out := forwardAs(p, server.URL, vendor.For("baseten"))
	if out.UpstreamMS != 123 || out.UpstreamAttempts != 2 || out.RetryAfter != "" {
		t.Errorf("on an answer: %+v", out)
	}
	status = http.StatusTooManyRequests
	out = forwardAs(p, server.URL, vendor.For("baseten"))
	if out.UpstreamMS != 123 || out.RetryAfter != "7" {
		t.Errorf("on a refusal: %+v", out)
	}
	if out := forward(p, server.URL, false); out.UpstreamMS != 0 || out.UpstreamAttempts != 0 || out.RetryAfter != "" {
		t.Errorf("an engine's headers kept as a vendor's: %+v", out)
	}
}

// stamps is the hop's raw marks, read under its lock: a late callback may still be writing.
func (h *Hop) stamps() ([hopDone + 1]time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.at, h.reused
}

// The hop's events are stamped as the transport reports them: a dial on the first request to a
// host and none on the second, which rides the pooled connection; the upstream's silence before
// its first byte; the body after it. A TLS hop has its handshake.
func TestTheHopsEventsAreStamped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	p := New(Options{}, quiet())

	at, reused := forward(p, server.URL, false).Hop.stamps()
	if reused || at[hopConnectDone].IsZero() || at[hopGotConn].IsZero() || at[hopWroteRequest].IsZero() {
		t.Errorf("first hop: reused=%v, stamps=%v; want a dial", reused, at)
	}
	if wait := at[hopFirstByte].Sub(at[hopWroteRequest]); wait < 50*time.Millisecond {
		t.Errorf("wait = %v, want the upstream's 50ms silence", wait)
	}
	if at[hopFirstBody].IsZero() || at[hopFirstBody].Before(at[hopFirstByte]) {
		t.Errorf("first body byte at %v, headers at %v; want the body stamped after the headers", at[hopFirstBody], at[hopFirstByte])
	}
	if stream := at[hopDone].Sub(at[hopFirstByte]); stream < 30*time.Millisecond {
		t.Errorf("stream = %v, want the 30ms body", stream)
	}
	if legs := (&Hop{at: at, reused: reused}).Legs(); legs.Total < legs.Wait+legs.Stream || legs.Connect <= 0 || legs.TLS != 0 {
		t.Errorf("legs = %+v, want the whole hop with a connect and no tls", legs)
	}

	// The transport returns the connection to its pool on its own goroutine once the body is read.
	time.Sleep(10 * time.Millisecond)
	if at, reused := forward(p, server.URL, false).Hop.stamps(); !reused || !at[hopConnectStart].IsZero() {
		t.Errorf("second hop: reused=%v, connect=%v; want the pooled connection", reused, at[hopConnectStart])
	}

	engine := tlsEngine(t)
	if at, _ := forward(New(Options{VerifyUpstream: false}, quiet()), engine.URL, false).Hop.stamps(); at[hopTLSDone].IsZero() || at[hopTLSDone].Before(at[hopTLSStart]) {
		t.Errorf("tls hop: start=%v done=%v; want a handshake", at[hopTLSStart], at[hopTLSDone])
	}
}

// Every read that brings bytes is counted, and the longest silence between two of them kept: a
// stream that stalls short of the idle timeout has nowhere else to show.
func TestAStreamsReadsAreCountedAndItsLongestSilenceKept(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i, pause := range []time.Duration{0, 10 * time.Millisecond, 40 * time.Millisecond} {
			time.Sleep(pause)
			_, _ = fmt.Fprintf(w, "data: {\"i\":%d}\n\n", i)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(server.Close)

	legs := forward(New(Options{}, quiet()), server.URL, false).Hop.Legs()
	if legs.Chunks < 3 {
		t.Errorf("chunks = %d, want one per flush", legs.Chunks)
	}
	if legs.GapMax < 40*time.Millisecond || legs.GapMax > legs.Stream {
		t.Errorf("gap_max = %v, want the 40ms pause, within stream = %v", legs.GapMax, legs.Stream)
	}
}

// A server that answers before reading the body leaves the transport still writing it when Forward
// returns; its WroteRequest then lands on a Hop the access line may be reading. Under -race this is
// the test that fails if Hop loses its lock.
func TestAnEarlyAnswerRacesNothingOnTheHop(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Repeat("x", 1<<20)))
	var out Outcome
	New(Options{}, quiet()).Forward(httptest.NewRecorder(), r, server.URL, false, false, vendor.Engine, ModelSwap{}, &out)
	if out.Hop == nil {
		t.Fatal("no hop on a served request")
	}
	if legs := out.Hop.Legs(); legs.Total <= 0 || legs.First.IsZero() {
		t.Errorf("legs = %+v, want a served hop", legs)
	}
}

// A failed hop is logged as an error, as the gateway had to answer in the upstream's place, and
// carries the request id the route stage stamped on the hop, so one grep joins it to the access line.
func TestAFailedHopIsAnErrorLoggedUnderTheRequestID(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	var log strings.Builder
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	r.Header.Set("X-Request-Id", "01999999-0000-7000-8000-000000000001")
	var out Outcome
	New(Options{}, slog.New(slog.NewJSONHandler(&log, nil))).Forward(httptest.NewRecorder(), r, dead.URL, false, false, vendor.Engine, ModelSwap{}, &out)
	if !strings.Contains(log.String(), `"rid":"01999999-0000-7000-8000-000000000001"`) {
		t.Errorf("error log line = %s, want the request id on it", log.String())
	}
	if !strings.Contains(log.String(), `"level":"ERROR"`) {
		t.Errorf("error log line = %s, want it logged as an error", log.String())
	}
}

// With stream_timeline on the hop keeps when each read arrived and says so on one line: where in the
// stream a stall was. Off, it keeps nothing.
func TestAStreamsTimelineIsOneLineWhenAsked(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, pause := range []time.Duration{0, 10 * time.Millisecond, 40 * time.Millisecond} {
			time.Sleep(pause)
			_, _ = io.WriteString(w, "data: {}\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(server.Close)

	var log strings.Builder
	timed := New(Options{StreamTimeline: true}, slog.New(slog.NewJSONHandler(&log, nil)))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	r.Header.Set("X-Request-Id", "rid-1")
	var out Outcome
	timed.Forward(httptest.NewRecorder(), r, server.URL, false, false, vendor.Engine, ModelSwap{}, &out)
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	var line struct {
		Msg   string    `json:"msg"`
		RID   string    `json:"rid"`
		Cut   string    `json:"cut"`
		Reads []float64 `json:"reads_ms"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &line); err != nil {
		t.Fatalf("last line %q: %v", lines[len(lines)-1], err)
	}
	chunks := out.Hop.Legs().Chunks
	if line.Msg != "stream timeline" || line.RID != "rid-1" || line.Cut != "-" || len(line.Reads) != chunks || chunks < 3 ||
		line.Reads[0] != 0 || !slices.IsSorted(line.Reads) || line.Reads[len(line.Reads)-1] < 40 {
		t.Errorf("timeline line = %+v with %d chunks, want cut=- with one read at 0 and the last past the 40ms pause", line, chunks)
	}

	if kept := forward(New(Options{}, quiet()), server.URL, false).Hop.Timeline(); kept != nil {
		t.Errorf("off, the hop kept a timeline of %d reads, want none", len(kept))
	}
}
