package middleware

import (
	"errors"
	"strings"

	"github.com/bytedance/sonic"
)

// reach is how much of a JSON value is text a model reads. The secrets stage opens that and
// nothing else: a thinking block's signature, an encrypted blob, a URL or an id can hold a run
// shaped like a key, and a request with one of those rewritten is refused upstream.
type reach int

const (
	keyed     reach = iota // only what sits under a text key further down
	text                   // a string here, or straight in an array here
	arguments              // text, and every string of an object here: a tool call's arguments
	whole                  // every string below
	opaque                 // nothing below: a reasoning summary travels with its encrypted blob
)

// textKeys hold text on both surfaces. `input` and `arguments` do too, and are named in under.
var textKeys = map[string]bool{
	"content": true, "text": true, "output": true, "system": true, "instructions": true, "prompt": true,
}

// under is the reach of the value an object holds under key.
func (r reach) under(key string) reach {
	switch {
	case r == whole:
		return whole
	case r == opaque || key == "summary":
		return opaque
	case key == "input" || key == "arguments":
		return arguments
	case textKeys[key]:
		return text
	}
	return keyed
}

// inObject is the reach an object's members start from.
func (r reach) inObject() reach {
	switch r {
	case arguments, whole:
		return whole
	case opaque:
		return opaque
	}
	return keyed
}

// inArray is the reach of an array's items: the Responses API's `input` is a list of items, not
// arguments.
func (r reach) inArray() reach {
	if r == arguments {
		return text
	}
	return r
}

func (r reach) holdsText() bool { return r == text || r == arguments || r == whole }

var errMalformed = errors.New("malformed JSON")

// maxDepth bounds the walk's recursion. No prompt nests this deep.
const maxDepth = 512

// textWalk goes over one JSON value and rewrites the text strings that hold a secret. Every other
// byte is copied as it was sent: decoding the value and encoding it again would reorder a tool
// call's arguments and spell every number and escape anew.
type textWalk struct {
	raw    []byte
	at     int      // the next byte to read
	out    []byte   // the value as rewritten up to copied; nil while nothing has changed
	copied int      // raw[:copied] is in out
	labels []string // each format replaced
	depth  int
}

func (w *textWalk) run(r reach) error {
	if err := w.value(r); err != nil {
		return err
	}
	if w.peek() != 0 {
		return errMalformed
	}
	return nil
}

// rewritten is the value with its replaced strings in place.
func (w *textWalk) rewritten() []byte { return append(w.out, w.raw[w.copied:]...) }

// peek is the next byte past any space, 0 at the end.
func (w *textWalk) peek() byte {
	for w.at < len(w.raw) && strings.IndexByte(" \n\t\r", w.raw[w.at]) >= 0 {
		w.at++
	}
	if w.at == len(w.raw) {
		return 0
	}
	return w.raw[w.at]
}

func (w *textWalk) value(r reach) error {
	switch w.peek() {
	case 0:
		return errMalformed
	case '{':
		return w.nested('}', r.inObject(), w.member)
	case '[':
		return w.nested(']', r.inArray(), w.value)
	case '"':
		start := w.at
		escaped, err := w.quoted()
		if err != nil || !r.holdsText() {
			return err
		}
		return w.redact(start, escaped)
	}
	// A number, true, false or null.
	for w.at < len(w.raw) && strings.IndexByte(",]} \n\t\r", w.raw[w.at]) < 0 {
		w.at++
	}
	return nil
}

// nested walks an object's members or an array's items through the closing bracket.
func (w *textWalk) nested(closing byte, r reach, item func(reach) error) error {
	if w.depth++; w.depth > maxDepth {
		return errMalformed
	}
	defer func() { w.depth-- }()
	w.at++
	if w.peek() == closing {
		w.at++
		return nil
	}
	for {
		if err := item(r); err != nil {
			return err
		}
		switch w.peek() {
		case ',':
			w.at++
		case closing:
			w.at++
			return nil
		default:
			return errMalformed
		}
	}
}

// member is one `"key": value` of an object.
func (w *textWalk) member(r reach) error {
	if w.peek() != '"' {
		return errMalformed
	}
	start := w.at
	escaped, err := w.quoted()
	if err != nil {
		return err
	}
	key, err := unquote(w.raw[start:w.at], escaped)
	if err != nil || w.peek() != ':' {
		return errMalformed
	}
	w.at++
	return w.value(r.under(key))
}

// quoted reads the string token at w.at through its closing quote, and reports whether it holds
// an escape.
func (w *textWalk) quoted() (escaped bool, err error) {
	for i := w.at + 1; i < len(w.raw); i++ {
		switch w.raw[i] {
		case '\\':
			escaped = true
			i++
		case '"':
			w.at = i + 1
			return escaped, nil
		}
	}
	return false, errMalformed
}

// redact rewrites the string token raw[start:w.at] when its text holds a secret.
// ponytail: 11 to 15 ms a megabyte, most of it one substring search per prefix per string; one
// pass over all the prefixes if it ever shows on a box.
func (w *textWalk) redact(start int, escaped bool) error {
	s, err := unquote(w.raw[start:w.at], escaped)
	if err != nil {
		return err
	}
	redacted, labels := redactFormats(s, wireFormats)
	if len(labels) == 0 {
		return nil
	}
	// Without an escape the placeholder needs none either, and the rest stays byte for byte.
	token := []byte(`"` + redacted + `"`)
	if escaped {
		if token, err = sonic.Marshal(redacted); err != nil {
			return err
		}
	}
	w.out = append(append(w.out, w.raw[w.copied:start]...), token...)
	w.copied = w.at
	w.labels = append(w.labels, labels...)
	return nil
}

// unquote is the text of a string token; one without an escape is its own bytes.
func unquote(token []byte, escaped bool) (string, error) {
	if !escaped {
		return string(token[1 : len(token)-1]), nil
	}
	var s string
	if err := sonic.Unmarshal(token, &s); err != nil {
		return "", errMalformed
	}
	return s, nil
}
