package http

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/frappe/pathway/internal/config"
	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/repository/memory"
)

// The multipart endpoints — /v1/audio/transcriptions and friends — carry their model in a form
// field instead of a JSON key. Every one of them was refused with a 403 for an empty model name
// before the gateway learned to read the form.

// multipartForm builds a body from name/value pairs, in order. A name prefixed with "@" becomes a
// file part, which is what has to be walked past rather than held.
func multipartForm(t *testing.T, fields ...string) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for i := 0; i+1 < len(fields); i += 2 {
		name, value := fields[i], fields[i+1]
		var (
			part io.Writer
			err  error
		)
		if strings.HasPrefix(name, "@") {
			part, err = writer.CreateFormFile(strings.TrimPrefix(name, "@"), "sample.wav")
		} else {
			part, err = writer.CreateFormField(name)
		}
		if err != nil {
			t.Fatalf("multipart field %q: %v", name, err)
		}
		if _, err := io.WriteString(part, value); err != nil {
			t.Fatalf("multipart write %q: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	return buf.Bytes(), writer.FormDataContentType()
}

func (f *fixture) postForm(path string, body []byte, contentType string, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Content-Type", contentType)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// The model comes out of the form, the request routes, and the engine receives the bytes the client
// sent — same boundary, same ordering, same encoding. Byte-equality is the assertion that matters:
// a re-encoded form would still parse here and still break a real engine.
func TestAMultipartUploadIsRoutedAndForwardedByteForByte(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	body, contentType := multipartForm(t, "model", "qwen3-4b", "@file", "RIFFfake-wav-payload")

	resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if !bytes.Equal(f.seen.body, body) {
		t.Errorf("engine body was rewritten\n got %q\nwant %q", f.seen.body, body)
	}
	// Routed and counted: a body whose model was not parsed is refused before any engine is dialled.
	if got := f.store.UsageOf("abc123")["request_count"]; got != 1 {
		t.Errorf("request_count = %d, want 1", got)
	}
}

// The OpenAI SDKs send the file before the model, so the field is only reachable by walking past a
// file part. This is the case that decides whether the feature works at all.
func TestAMultipartUploadFindsTheModelAfterTheFile(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	body, contentType := multipartForm(t,
		"@file", strings.Repeat("audio-bytes", 512),
		"response_format", "json",
		"model", "qwen3-4b",
	)

	resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if !bytes.Equal(f.seen.body, body) {
		t.Errorf("engine body was rewritten (%d bytes sent, %d received)", len(body), len(f.seen.body))
	}
	if got := f.store.UsageOf("abc123")["request_count"]; got != 1 {
		t.Errorf("request_count = %d, want 1", got)
	}
}

// An ingress reads no body at all, so a multipart request reaches it with the model as a header —
// the one route kind where the parsed name has to survive the hop explicitly.
func TestAMultipartUploadOverAnIngressCarriesItsModelAsAHeader(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	f.store.Routes["qwen3-4b"][0].Kind = "ingress"
	body, contentType := multipartForm(t, "@file", "RIFFfake", "model", "qwen3-4b")

	if resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType); resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if f.seen.groveModel != "qwen3-4b" {
		t.Errorf("X-Grove-Model = %q, want qwen3-4b", f.seen.groveModel)
	}
	if !bytes.Equal(f.seen.body, body) {
		t.Error("the ingress received a rewritten body")
	}
}

// Past the real spill threshold, not a lowered one: a file big enough that the capture goes to disk
// still reaches the engine byte for byte. The spill mechanics are unit-tested in the middleware
// package; this is the shipped default carrying a realistic upload through the whole chain.
func TestAnUploadPastTheSpillThresholdStillArrivesIntact(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	body, contentType := multipartForm(t,
		"@file", strings.Repeat("audio-sample-bytes", 120_000), // ~2 MiB, model behind it
		"model", "qwen3-4b",
	)

	resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if !bytes.Equal(f.seen.body, body) {
		t.Errorf("engine got %d bytes, client sent %d", len(f.seen.body), len(body))
	}
}

// A form with no model part is unroutable, and refused the way a JSON body with no model is: a 400
// that says so, not the grant check's 403 for a model called "".
func TestAMultipartUploadWithNoModelIsRefused(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	body, contentType := multipartForm(t, "@file", "RIFFfake")

	resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType)

	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "names no model") {
		t.Errorf("status = %d, body = %s, want 400 naming the fault", resp.Code, resp.Body)
	}
	if f.seen.path != "" {
		t.Errorf("engine was reached at %q, want no upstream call", f.seen.path)
	}
}

// The size cap applies before anything is read, so an upload past the limit is a 413 rather than a
// body streamed to an engine and cut off halfway.
func TestAnOversizedMultipartUploadIsRefused(t *testing.T) {
	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	handler := buildHandler(t, store, config.Config{}, 128)

	body, contentType := multipartForm(t, "model", "qwen3-4b", "@file", strings.Repeat("a", 4096))
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

// An upload sent without a Content-Length — a chunked request — cannot be measured up front, so the
// cap is enforced mid-stream instead. It has to fail, not hang and not panic, which is the only
// thing worth asserting: the size is discovered after the route was already picked.
func TestAnUnmeasurableMultipartUploadStillHitsTheCap(t *testing.T) {
	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("qwen3-4b")}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"text":"hello"}`)
	}))
	t.Cleanup(engine.Close)
	store.Routes["qwen3-4b"] = []domain.Route{{EngineURL: engine.URL, Healthy: true, Kind: "direct", Pricing: free}}
	handler := buildHandler(t, store, config.Config{}, 256)

	body, contentType := multipartForm(t, "model", "qwen3-4b", "@file", strings.Repeat("a", 8192))
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Content-Type", contentType)
	r.ContentLength = -1 // what net/http reports for a chunked body

	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code < 400 {
			t.Errorf("status = %d, want a refusal once the cap is crossed", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an oversized chunked upload hung instead of being refused")
	}
}

// `user` is the same best-effort session hint the JSON path reads, and the header still beats it.
// Only a value sent before `model` is seen — the parse stops as soon as it can route.
func TestAMultipartFormPinsItsSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []string
		want    string
	}{
		{name: "from the form", want: "caller-7"},
		{name: "header wins", headers: []string{"X-Grove-Session", "explicit-9"}, want: "explicit-9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, jsonEngine(`{"text":"hello"}`))
			body, contentType := multipartForm(t, "user", "caller-7", "model", "qwen3-4b", "@file", "RIFF")

			if resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType, tc.headers...); resp.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
			}
			if _, pinned := f.store.Sticky[tc.want]; !pinned {
				t.Errorf("session %q was not pinned, sticky = %v", tc.want, f.store.Sticky)
			}
		})
	}
}

// Everything above drives the handler directly, which skips net/http's own body plumbing. This one
// goes over TCP through a real server with a real client, and streams the form from a pipe so the
// request is genuinely chunked — no Content-Length, the shape an SDK uploading a large file sends.
func TestARealChunkedMultipartUploadStreamsThrough(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	front := httptest.NewServer(f.handler)
	t.Cleanup(front.Close)

	var sent bytes.Buffer
	reader, pipe := io.Pipe()
	writer := multipart.NewWriter(io.MultiWriter(pipe, &sent))
	go func() {
		field, _ := writer.CreateFormField("model")
		_, _ = io.WriteString(field, "qwen3-4b")
		file, _ := writer.CreateFormFile("file", "sample.wav")
		_, _ = io.WriteString(file, strings.Repeat("audio", 4096))
		_ = writer.Close()
		_ = pipe.Close()
	}()

	request, err := http.NewRequest(http.MethodPost, front.URL+"/openai/v1/audio/transcriptions", reader)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	request.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := front.Client().Do(request)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	// A pipe has no length net/http can announce, so this went out chunked and arrived at the
	// gateway with ContentLength -1 — past the up-front size check, through the streaming path.
	if !bytes.Equal(f.seen.body, sent.Bytes()) {
		t.Errorf("engine got %d bytes, client sent %d", len(f.seen.body), sent.Len())
	}
}

// A form part named `model` cannot be used to make the gateway hold a large value: it takes a
// bounded prefix and drains the rest, and the body still reaches the engine whole.
func TestAnEnormousModelFieldIsBounded(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"text":"hello"}`))
	body, contentType := multipartForm(t, "model", strings.Repeat("x", 64<<10))

	resp := f.postForm("/openai/v1/audio/transcriptions", body, contentType)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for an unknown model", resp.Code)
	}
	if got := len(f.seen.body); got != 0 {
		t.Errorf("engine received %d bytes, want no upstream call", got)
	}
}

// The JSON path must not notice any of this: a body that is not multipart still decodes, routes
// and meters.
func TestJSONBodiesAreUnaffectedByTheMultipartBranch(t *testing.T) {
	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))

	resp := f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body)
	}
	if got := f.store.UsageOf("abc123")["total_tokens"]; got != 120 {
		t.Errorf("total_tokens = %d, want 120", got)
	}
}

func TestAProviderMultipartTranscriptionRewritesModelAndMeters(t *testing.T) {
	var gotModels []string
	var gotFile, gotAuth string
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for {
			part, perr := mr.NextPart()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				http.Error(w, perr.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			switch part.FormName() {
			case "model":
				gotModels = append(gotModels, string(data))
			case "file":
				gotFile = string(data)
			}
			part.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello","usage":{"type":"duration","seconds":5.2}}`))
	}))
	t.Cleanup(vendor.Close)

	store := vendorTranscriptionStore(vendor.URL)
	handler := buildHandler(t, store, config.Config{}, 0)

	// Include a duplicate `model` part after the file to confirm every model field is rewritten.
	body, contentType := multipartForm(t, "model", "morph/transcribe", "@file", "RIFFfake-wav-payload", "model", "unauthorized-model")
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body)
	}
	if len(gotModels) != 2 || gotModels[0] != "morph-transcribe" || gotModels[1] != "morph-transcribe" || gotFile != "RIFFfake-wav-payload" || gotAuth != "Bearer morph-secret" {
		t.Fatalf("upstream saw models=%v file=%q auth=%q", gotModels, gotFile, gotAuth)
	}
	if got := store.UsageOf("abc123")["audio_seconds"]; got != 6 {
		t.Errorf("audio_seconds = %d, want 6 (ceil of 5.2)", got)
	}
}

// vendorTranscriptionStore grants the test key one vendor transcription model, sold under its own id.
func vendorTranscriptionStore(vendorURL string) *memory.Store {
	store := memory.New()
	store.Keys[domain.SHA256Hex(secret)] = domain.KeyRecord{
		Status: "active", Team: "test-team", KeyPrefix: "abc123", Groups: domain.ModelSet("acme"), Budget: 1_000_000_000_000,
	}
	store.Groups["acme"] = domain.GroupRecord{Models: domain.ModelSet("morph/transcribe")}
	store.Routes["morph/transcribe"] = []domain.Route{{
		EngineURL:        vendorURL,
		Healthy:          true,
		Kind:             "provider",
		Vendor:           "morph",
		Dialect:          domain.DialectOpenAI,
		UpstreamModel:    "morph-transcribe",
		Credentials:      []domain.Credential{{ID: "k-morph-1", Secret: "morph-secret"}},
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"transcription"},
		Pricing:          free,
	}}
	return store
}

// The SDKs lead a form with `model`, which is where the gateway stops reading to route. A vendor
// route walks the form whole on its way up, so the payload line still has every field and the
// file's stand-in, the model as the client named it, and a long field is cut in the line alone.
func TestAVendorUploadIsLoggedWithTheFieldsAfterItsModel(t *testing.T) {
	long := strings.Repeat("p", 6<<10)
	var sentModel string
	var sentPrompt int
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			sentModel, sentPrompt = r.FormValue("model"), len(r.FormValue("prompt"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hi","usage":{"type":"duration","seconds":1}}`)
	}))
	t.Cleanup(vendor.Close)
	store := vendorTranscriptionStore(vendor.URL)
	key := store.Keys[domain.SHA256Hex(secret)]
	key.LogPayloads = true
	store.Keys[domain.SHA256Hex(secret)] = key
	var payload bytes.Buffer
	handler := buildHandler(t, store, config.Config{}, 0, func(s *Services) {
		s.Payload = slog.New(slog.NewJSONHandler(&payload, nil))
	})

	body, contentType := multipartForm(t,
		"model", "morph/transcribe", "response_format", "verbose_json", "language", "en", "@file", "RIFF", "prompt", long)
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK || sentModel != "morph-transcribe" || sentPrompt != len(long) {
		t.Fatalf("status %d, vendor got model %q and a %d-byte prompt, want the whole %d", w.Code, sentModel, sentPrompt, len(long))
	}
	var form map[string]string
	if err := json.Unmarshal([]byte(jsonLine(t, &payload)["prompt"].(string)), &form); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"model": "morph/transcribe", "response_format": "verbose_json", "language": "en",
		"file": "[file sample.wav application/octet-stream]", "prompt": long[:4<<10],
	}
	if !maps.Equal(form, want) {
		t.Errorf("logged form = %.300v, want every field with the prompt cut at 4 KiB", form)
	}
}

// How an upload asked to be answered decides what it is billed by, so the access line has it for
// every team, opted into the payload log or not: the settings its form set and no others, and
// nothing of the kind on an upload that set none or a request that is not an upload.
func TestAnUploadsAccessLineCarriesItsSettings(t *testing.T) {
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hi","usage":{"type":"duration","seconds":1}}`)
	}))
	t.Cleanup(vendor.Close)
	var access bytes.Buffer
	handler := buildHandler(t, vendorTranscriptionStore(vendor.URL), config.Config{}, 0, func(s *Services) {
		s.Access = slog.New(slog.NewJSONHandler(&access, nil))
	})
	upload := func(fields ...string) map[string]any {
		access.Reset()
		body, contentType := multipartForm(t, fields...)
		r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Authorization", "Bearer "+secret)
		handler.ServeHTTP(httptest.NewRecorder(), r)
		form, _ := accessLines(t, &access)[0]["form"].(map[string]any)
		return form
	}

	asked := upload("model", "morph/transcribe", "@file", "RIFF", "stream", "true", "response_format", "text",
		"prompt", "a name the line must not hold")
	if want := map[string]any{"response_format": "text", "stream": "true"}; !maps.Equal(asked, want) {
		t.Errorf("form = %v, want %v", asked, want)
	}
	long := upload("model", "morph/transcribe", "@file", "RIFF", "language", strings.Repeat("x", 100))
	if want := map[string]any{"language": strings.Repeat("x", 32)}; !maps.Equal(long, want) {
		t.Errorf("form = %v, want %v", long, want)
	}
	if bare := upload("model", "morph/transcribe", "@file", "RIFF"); bare != nil {
		t.Errorf("an upload that set nothing has form = %v", bare)
	}

	f := newFixture(t, jsonEngine(`{`+usageObject+`}`))
	chat := captureAccess(t, f)
	f.post("/openai/v1/chat/completions", `{"model":"qwen3-4b","messages":[]}`)
	if line := accessLines(t, chat)[0]; line["form"] != nil {
		t.Errorf("a chat request's line has form = %v", line["form"])
	}
}

// Morph answers a subtitle file with no usage and bills the audio all the same, so the gateway
// would charge nothing for it. Refused as the client's 400 wherever the field sits in the form,
// and a format that is metered, or a vendor nobody measured, goes through as sent.
func TestASubtitleAnswerIsRefusedAtAVendorThatReportsNoUsageForIt(t *testing.T) {
	for _, tc := range []struct {
		name, vendor string
		form         []string
		want         int
	}{
		{"srt before the file", "morph", []string{"model", "morph/transcribe", "response_format", "srt", "@file", "RIFF"}, 400},
		{"vtt after the file", "morph", []string{"model", "morph/transcribe", "@file", "RIFF", "response_format", "vtt"}, 400},
		{"in capitals", "morph", []string{"model", "morph/transcribe", "response_format", "SRT", "@file", "RIFF"}, 400},
		{"text is still sent", "morph", []string{"model", "morph/transcribe", "response_format", "text", "@file", "RIFF"}, 200},
		{"another vendor", "openai", []string{"model", "morph/transcribe", "response_format", "srt", "@file", "RIFF"}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent string
			vendor := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if err := r.ParseMultipartForm(1 << 20); err == nil {
					sent = r.FormValue("response_format")
				}
			}))
			t.Cleanup(vendor.Close)
			store := vendorTranscriptionStore(vendor.URL)
			store.Routes["morph/transcribe"][0].Vendor = tc.vendor
			handler := buildHandler(t, store, config.Config{}, 0)

			format := tc.form[slices.Index(tc.form, "response_format")+1]
			body, contentType := multipartForm(t, tc.form...)
			r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
			r.Header.Set("Content-Type", contentType)
			r.Header.Set("Authorization", "Bearer "+secret)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			if w.Code != tc.want {
				t.Fatalf("status = %d, body = %s, want %d", w.Code, w.Body, tc.want)
			}
			if tc.want == http.StatusOK {
				if sent != format {
					t.Errorf("the vendor was sent response_format %q, want %q as the client sent it", sent, format)
				}
				return
			}
			if !strings.Contains(w.Body.String(), "response_format "+format+" is not supported") {
				t.Errorf("body = %s, want it to name the format", w.Body)
			}
			if sent != "" {
				t.Errorf("the vendor read a whole form asking for %q", sent)
			}
			if stats := store.KeyStats["k-morph-1"]; stats.Requests != 0 {
				t.Errorf("the vendor's key was counted for a format the gateway refused: %+v", stats)
			}
			if usage := store.UsageOf("abc123"); len(usage) != 0 {
				t.Errorf("usage = %v, want none for a request nobody served", usage)
			}
		})
	}
}

// The rewrite reads the whole form, so it is the gateway that finds one broken past its model. That
// is the client's to fix: their 400, not a 502 that reads as the vendor failing, and not an attempt
// held against the vendor's key.
func TestAFormAVendorRouteCannotRewriteIsTheClientsToFix(t *testing.T) {
	vendor := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(vendor.Close)
	store := vendorTranscriptionStore(vendor.URL)
	handler := buildHandler(t, store, config.Config{}, 0)

	body, contentType := multipartForm(t, "model", "morph/transcribe", "@file", "RIFFfake-wav-payload")
	// Without its closing boundary: sound HTTP, a form that does not end.
	body = body[:bytes.LastIndex(body, []byte("\r\n--"))]
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/audio/transcriptions", bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "could not read request body") {
		t.Errorf("status = %d, body = %s, want our 400 for an unreadable body", w.Code, w.Body)
	}
	if stats := store.KeyStats["k-morph-1"]; stats.Requests != 0 {
		t.Errorf("the vendor's key was counted for the client's form: %+v", stats)
	}
	if usage := store.UsageOf("abc123"); len(usage) != 0 {
		t.Errorf("usage = %v, want none for a request nobody served", usage)
	}
}
