package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unsafe"
)

func bodyRequest(body string, length int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.NopCloser(strings.NewReader(body)))
	r.ContentLength = length
	return r
}

// A body that says its length lands in one buffer of that size, never regrown.
func TestABodyOfAKnownLengthIsReadIntoOneBuffer(t *testing.T) {
	body := strings.Repeat("x", 300<<10)
	raw, err := readBody(httptest.NewRecorder(), bodyRequest(body, int64(len(body))), 1<<20)
	if err != nil || string(raw) != body {
		t.Fatalf("read %d bytes, %v", len(raw), err)
	}
	if cap(raw) != len(body)+bytes.MinRead {
		t.Errorf("cap = %d, want the length said plus %d: the buffer was regrown", cap(raw), bytes.MinRead)
	}
}

// A chunked body says no length, and an empty one is still a body: nil is what an upload leaves.
func TestABodyOfNoKnownLengthIsStillRead(t *testing.T) {
	raw, err := readBody(httptest.NewRecorder(), bodyRequest(`{"model":"m"}`, -1), 1<<20)
	if err != nil || string(raw) != `{"model":"m"}` {
		t.Errorf("chunked: %q, %v", raw, err)
	}
	if raw, err := readBody(httptest.NewRecorder(), bodyRequest("", 0), 1<<20); err != nil || raw == nil {
		t.Errorf("empty: %v, %v, want a body of no bytes", raw, err)
	}
}

// A length past the cap sizes nothing: the cap is what an honest caller is held to.
func TestABodyPastTheCapIsRefusedWithoutItsBufferBeingMade(t *testing.T) {
	for _, said := range []int64{2 << 30, -1} {
		raw, err := readBody(httptest.NewRecorder(), bodyRequest(strings.Repeat("x", 2048), said), 1024)
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			t.Errorf("length %d: err = %v, want the cap's refusal", said, err)
		}
		if cap(raw) > 1<<20 {
			t.Errorf("length %d: a buffer of %d bytes was made for a body past the cap", said, cap(raw))
		}
	}
}

// A transform appends to a value and cuts it. That is safe only while no value shares memory with
// the client's bytes, which are read back for a replay and the payload log.
func TestADecodedBodysValuesAreItsOwn(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	sent := string(raw)
	body, err := decodeBody(raw)
	if err != nil || stringField(body, "model") != "m" || len(body) != 3 {
		t.Fatalf("decoded %v, %v", body, err)
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(raw)))
	for field, value := range body {
		if at := uintptr(unsafe.Pointer(unsafe.SliceData(value))); at >= start && at < start+uintptr(len(raw)) {
			t.Errorf("%s points into the client's bytes", field)
		}
		body[field] = append(value[:1], "overwritten"...)
	}
	if string(raw) != sent {
		t.Errorf("rewriting the decoded body changed the client's bytes: %s", raw)
	}
}

func TestABodyThatIsNotAJSONObjectIsNotDecoded(t *testing.T) {
	for _, raw := range []string{`[1,2]`, `{"model":`, `"text"`, `{"model":"m"} trailing`} {
		if _, err := decodeBody([]byte(raw)); err == nil {
			t.Errorf("%s decoded", raw)
		}
	}
	if body, err := decodeBody(nil); err != nil || body != nil {
		t.Errorf("an empty body: %v, %v", body, err)
	}
}
