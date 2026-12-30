package middleware

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// r is a run of one character, so the samples below are assembled rather than written out whole —
// a repo secret scanner reading this file must not take a test fixture for a leaked key.
func r(s string, n int) string { return strings.Repeat(s, n) }

// End to end through the log: prompt, stream output and upload fields, a key in a kept image left
// alone, and a body with nothing in it logged byte-for-byte.
func TestThePayloadLineCarriesNoSecrets(t *testing.T) {
	ghp := "ghp_" + r("a", 36)
	aws := "AKIA" + "IOSFODNN7EXAMPLE"
	pem := `-----BEGIN ` + `PRIVATE KEY-----\nMIIsecretbody\n-----END ` + `PRIVATE KEY-----`
	// A base64 image with a run shaped like an AWS key, between two '+'.
	image := "data:image/png;base64," + r("A", 600) + "+AKIA" + r("Z", 16) + "+" + r("A", 600)

	t.Run("prompt", func(t *testing.T) {
		body := `{"messages":[{"role":"user","content":"deploy with ` + ghp + `"},{"role":"user","content":"` + pem + `"},` +
			`{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + image + `"}}]}],"n":1.50}`
		line, _ := payloadLine(t, func(s *State) { s.Raw = []byte(body) }, post(),
			func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
		prompt := line["prompt"].(string)
		var doc map[string]any
		if err := json.Unmarshal([]byte(prompt), &doc); err != nil {
			t.Fatalf("redacted prompt is not JSON: %v", err)
		}
		for _, want := range []string{"[SECRET:github-token]", "[SECRET:private-key-block]", image, `"n":1.50`} {
			if !strings.Contains(prompt, want) {
				t.Errorf("prompt lacks %.60q", want)
			}
		}
		for _, leaked := range []string{ghp, "MIIsecretbody"} {
			if strings.Contains(prompt, leaked) {
				t.Errorf("prompt still holds %q", leaked)
			}
		}
	})

	t.Run("stream", func(t *testing.T) {
		frame := `data: {"choices":[{"delta":{"content":"here: ` + aws + `"}}]}` + "\n\n"
		line, w := payloadLine(t, func(s *State) { s.Raw = []byte(`{}`) }, post(),
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, frame)
			})
		if out := line["output"].(string); strings.Contains(out, aws) || !strings.Contains(out, "[SECRET:aws-access-key-id]") {
			t.Errorf("output = %q", out)
		}
		if w.Body.String() != frame {
			t.Error("the client's stream was changed")
		}
	})

	t.Run("upload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
		line, _ := payloadLine(t, func(s *State) {
			s.Form = &formFields{values: map[string]string{"model": "whisper", "prompt": "token " + ghp}}
		}, req,
			func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"text":"hi"}`) })
		if prompt := line["prompt"].(string); strings.Contains(prompt, ghp) {
			t.Errorf("upload prompt = %q", prompt)
		}
	})

	t.Run("nothing to redact", func(t *testing.T) {
		body := `{"model": "qwen",   "messages":[{"content":"a < b & c"}]}`
		line, _ := payloadLine(t, func(s *State) { s.Raw = []byte(body) }, post(),
			func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
		if line["prompt"] != body {
			t.Errorf("prompt = %q, want the body byte-for-byte", line["prompt"])
		}
	})
}
