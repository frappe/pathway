package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// mediaKeep is the largest inline media item the payload log keeps as sent. A screenshot fits; a
// photo or a minute of audio does not, and is logged as a placeholder naming its type, size and
// hash instead — enough for support to match a file the customer sends, without keeping it. Text
// is never cut (user call, 2026-08-31); only media past this is replaced.
const mediaKeep = 256 << 10

// mediaKeys hold raw base64 media on either surface: OpenAI's input_audio.data, audio.data and
// data[].b64_json, Anthropic's source.data.
var mediaKeys = map[string]bool{"data": true, "b64_json": true}

// scrubPayload readies a body for the payload log: inline media over mediaKeep becomes a
// placeholder and secrets become [SECRET:<label>]. Secrets are looked for in each JSON string that
// is not media — a base64 image can hold runs shaped like a key, and redacting
// those would corrupt an image the log is keeping. A body with nothing to change comes back as it
// was, byte-for-byte; most never get decoded.
func scrubPayload(body []byte) []byte {
	if len(body) <= mediaKeep && !mayHoldSecret(body) {
		return body
	}
	doc, ok := decodeJSON(body)
	if !ok {
		// Not JSON: text, scanned whole. It holds no media this could recognise.
		if redacted, changed := redactSecrets(string(body)); changed {
			return []byte(redacted)
		}
		return body
	}
	if !scrubValue(doc) {
		return body
	}
	if encoded, ok := encodeJSON(doc); ok {
		return encoded
	}
	return body
}

func decodeJSON(body []byte) (any, bool) {
	var doc any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber() // a re-encoded number must read as the client wrote it
	return doc, decoder.Decode(&doc) == nil
}

func encodeJSON(doc any) ([]byte, bool) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false) // a prompt's < and & stay as typed
	if encoder.Encode(doc) != nil {
		return nil, false
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), true
}

// piece is one string of one stream event, and how to write it back.
type piece struct {
	line int
	text string
	set  func(string)
}

// scrubStream is scrubPayload for an event stream, with secrets looked for in what the events spell
// together (one field, end to end): a model streams a key a few characters an event.
// ponytail: decodes and holds every event, ~3x the old cost; find first, decode again, if it shows.
func scrubStream(body []byte) []byte {
	lines := bytes.Split(body, []byte("\n"))
	docs := make([]any, len(lines))
	changed := map[int]bool{}
	runs := map[string][]piece{}
	dirty := false
	for i, line := range lines {
		payload, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		payload = bytes.TrimSpace(payload)
		doc, ok := decodeJSON(payload)
		if !ok {
			// [DONE], or text that is not JSON.
			if scrubbed := scrubPayload(payload); !bytes.Equal(scrubbed, payload) {
				lines[i], dirty = append([]byte("data: "), scrubbed...), true
			}
			continue
		}
		docs[i] = doc
		eachString(doc, "", func(path, key string, parent map[string]any, s string, set func(string)) {
			if _, _, media := mediaOf(key, s, parent); !media {
				runs[path] = append(runs[path], piece{i, s, set})
			} else if scrubbed, did := scrubString(key, s, parent); did {
				set(scrubbed)
				changed[i] = true
			}
		})
	}
	for _, run := range runs {
		for _, line := range redactAcross(run) {
			changed[line] = true
		}
	}
	for i := range changed {
		if encoded, ok := encodeJSON(docs[i]); ok {
			lines[i], dirty = append([]byte("data: "), encoded...), true
		}
	}
	if !dirty {
		return body
	}
	return bytes.Join(lines, []byte("\n"))
}

// redactAcross is redactSecrets over a run read end to end: the piece a secret starts in gets the
// placeholder, the pieces it runs on into lose their share. It returns the lines it changed.
func redactAcross(run []piece) (lines []int) {
	text := joinPieces(run)
	for _, format := range secretFormats {
		if !format.possible(text) {
			continue
		}
		spans := format.re.FindAllStringIndex(text, -1)
		if spans == nil {
			continue
		}
		// Back to front, so a cut never moves an offset still to be used.
		end := len(text)
		for i := len(run) - 1; i >= 0; i-- {
			p := &run[i]
			start := end - len(p.text)
			for s := len(spans) - 1; s >= 0; s-- {
				from, to := spans[s][0], spans[s][1]
				if to <= start || from >= end {
					continue
				}
				mark := ""
				if from >= start {
					mark = "[SECRET:" + format.label + "]"
				}
				p.text = p.text[:max(from, start)-start] + mark + p.text[min(to, end)-start:]
				p.set(p.text)
				lines = append(lines, p.line)
			}
			end = start
		}
		text = joinPieces(run)
	}
	return lines
}

func joinPieces(run []piece) string {
	var text strings.Builder
	for _, p := range run {
		text.WriteString(p.text)
	}
	return text.String()
}

// scrubValue scrubs every string of a decoded document in place and reports whether any changed.
func scrubValue(v any) bool {
	changed := false
	eachString(v, "", func(_, key string, parent map[string]any, s string, set func(string)) {
		if scrubbed, did := scrubString(key, s, parent); did {
			set(scrubbed)
			changed = true
		}
	})
	return changed
}

// eachString calls fn for every string of a decoded document; key and parent are an object's.
func eachString(v any, path string, fn func(path, key string, parent map[string]any, s string, set func(string))) {
	switch node := v.(type) {
	case map[string]any:
		for key, child := range node {
			at := path + "." + key
			if s, ok := child.(string); ok {
				fn(at, key, node, s, func(to string) { node[key] = to })
				continue
			}
			eachString(child, at, fn)
		}
	case []any:
		for i, child := range node {
			at := path + "." + strconv.Itoa(i)
			if s, ok := child.(string); ok {
				fn(at, "", nil, s, func(to string) { node[i] = to })
				continue
			}
			eachString(child, at, fn)
		}
	}
}

// scrubString is one string value: media is replaced when big and otherwise kept untouched;
// anything else is text, and has its secrets redacted.
func scrubString(key, s string, parent map[string]any) (string, bool) {
	mediaType, encoded, isMedia := mediaOf(key, s, parent)
	if !isMedia {
		return redactSecrets(s)
	}
	if len(s) <= mediaKeep {
		return s, false
	}
	// Hashed and sized as the file it is, so it matches the customer's copy. Undecodable is still
	// replaced — it is not text anyone reads — and then hashed as sent.
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw = []byte(encoded)
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("[media %s %d bytes sha256:%s]", mediaType, len(raw), hex.EncodeToString(sum[:8])), true
}

// mediaMin is the shortest base64 under a media key taken for media. Below it a value is checked
// as text — an access key someone put in a `data` field is short and must still be caught.
const mediaMin = 1 << 10

// mediaOf says whether a string is inline media: a data: URI anywhere, or base64 under a media
// key, with its type from the URI or a sibling `media_type` / `format`.
func mediaOf(key, s string, parent map[string]any) (mediaType, encoded string, ok bool) {
	if strings.HasPrefix(s, "data:") && strings.Contains(s, ";base64,") {
		mediaType, encoded, _ = strings.Cut(strings.TrimPrefix(s, "data:"), ";base64,")
		return mediaType, encoded, true
	}
	if !mediaKeys[key] || len(s) < mediaMin || !looksBase64(s) {
		return "", "", false
	}
	mediaType = "application/octet-stream"
	for _, sibling := range []string{"media_type", "format"} {
		if t, ok := parent[sibling].(string); ok && t != "" {
			mediaType = t
			break
		}
	}
	return mediaType, s, true
}

// looksBase64 checks the head only: a long `data` field of prose is not media and must be kept.
func looksBase64(s string) bool {
	for _, c := range s[:min(len(s), 1024)] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

// binaryMediaType reports whether a response is a file rather than text — speech audio, a
// rendered image — which a JSON log line cannot hold as it is.
func binaryMediaType(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.TrimSpace(strings.ToLower(mediaType))
	for _, prefix := range []string{"audio/", "image/", "video/"} {
		if strings.HasPrefix(mediaType, prefix) {
			return true
		}
	}
	return mediaType == "application/octet-stream"
}
