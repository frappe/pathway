package middleware

import (
	"bytes"
	"io"
	"net/http"
	"unsafe"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/service/transform"
)

// readBody reads a JSON body whole, up to maxBytes. One that says its length is read into a
// buffer of that size: io.ReadAll starts small and copies what it holds each time it grows.
func readBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	if r.ContentLength < 0 || r.ContentLength > maxBytes {
		// No length to size by, or one past the cap, which the reader refuses on the way.
		return io.ReadAll(body)
	}
	// ReadFrom wants bytes.MinRead of room before the read that finds the end.
	buffer := bytes.NewBuffer(make([]byte, 0, r.ContentLength+bytes.MinRead))
	_, err := buffer.ReadFrom(body)
	return buffer.Bytes(), err
}

// decodeBody is a JSON body's top-level fields, nil for an empty one. The keys point into raw
// itself, where sonic.Unmarshal would first copy it whole: raw is never written to, since a replay
// and the payload log read it back. Each value is a copy, a transform's to rewrite.
func decodeBody(raw []byte) (transform.Body, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var decoded transform.Body
	err := sonic.UnmarshalString(unsafe.String(unsafe.SliceData(raw), len(raw)), &decoded)
	return decoded, err
}
