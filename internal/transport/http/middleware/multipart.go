package middleware

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/bytedance/sonic"

	"github.com/frappe/pathway/internal/domain"
)

// The OpenAI endpoints that carry a file — audio/transcriptions, audio/translations, images/edits,
// files — need the same two facts as any other request: the model, and optionally a session hint.
// The difference is that the body must not be materialised to get them.

const (
	modelField   = "model"
	sessionField = "user"
	formatField  = "response_format"
	// maxFieldBytes bounds a form value this reads. A model name is tens of bytes; the limit is here
	// so a part *named* `model` cannot make the gateway hold a large one.
	maxFieldBytes = 4 << 10
)

// spillThreshold is how much of a capture is held in memory before it goes to a file — nginx's
// client_body_buffer_size, and the same reasoning. A var so a test can lower it.
var spillThreshold = 1 << 20

// spillBuffer captures what the parse consumed: in memory up to the threshold, on disk past it. The
// file lands in os.TempDir(), so a box that wants it elsewhere sets TMPDIR on the unit.
type spillBuffer struct {
	mem     bytes.Buffer
	file    *os.File
	log     *slog.Logger
	noSpill bool // CreateTemp failed once — stop trying it on every write
}

func (s *spillBuffer) Write(p []byte) (int, error) {
	if s.file == nil {
		if s.noSpill || s.mem.Len()+len(p) <= spillThreshold {
			return s.mem.Write(p)
		}
		file, err := os.CreateTemp("", "grove-upload-*")
		if err != nil {
			// Degrade rather than refuse: staying in memory is still bounded by max_body_bytes, so
			// an unwritable spill directory costs memory, not uploads.
			s.log.Warn("could not spill an upload to disk, holding it in memory",
				"dir", os.TempDir(), "err", err)
			s.noSpill = true
			return s.mem.Write(p)
		}
		// Unlinked while open: the descriptor is the only handle left, so the space comes back when
		// it closes and nothing is stranded if the process dies first.
		_ = os.Remove(file.Name())
		s.file = file
	}
	return s.file.Write(p)
}

// Reader replays the capture in order — what stayed in memory, then what went to disk.
func (s *spillBuffer) Reader() (io.Reader, error) {
	if s.file == nil {
		return &s.mem, nil
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.MultiReader(&s.mem, s.file), nil
}

func (s *spillBuffer) Close() error {
	if s.file == nil {
		return nil
	}
	file := s.file
	s.file = nil // Close runs twice: once from the proxy, once from the server finishing the request
	return file.Close()
}

// readCloser replaces a request body while net/http keeps closing the connection's real one, and
// takes the spill file with it so a temp file cannot outlive its request.
type readCloser struct {
	io.Reader
	spill  *spillBuffer
	origin io.Closer
}

func (rc readCloser) Close() error {
	_ = rc.spill.Close()
	return rc.origin.Close()
}

// formFields is an upload's parts by name, for the payload log: a text field's value (bounded like
// the routing ones) and a stand-in per file, never the file. Locked: a vendor route's rewrite goes
// on walking the form on its own goroutine while the hop reads it.
type formFields struct {
	mu     sync.Mutex
	values map[string]string
}

func (f *formFields) set(name, value string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[name] = value
}

func (f *formFields) MarshalJSON() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sonic.Marshal(f.values)
}

// uploadSettings are the form fields the access line carries for every upload: how it asked to be
// answered, which is what it is billed by, never what it held. settingKeep bounds each on the line.
var uploadSettings = []string{formatField, "stream", "language"}

const settingKeep = 32

// settings is those of them the client sent, as the access line's `form` group. With none sent the
// group is empty, which a slog handler leaves off the line.
func (f *formFields) settings() slog.Attr {
	f.mu.Lock()
	defer f.mu.Unlock()
	var attrs []any
	for _, name := range uploadSettings {
		if value := f.values[name]; value != "" {
			attrs = append(attrs, slog.String(name, value[:min(len(value), settingKeep)]))
		}
	}
	return slog.Group("form", attrs...)
}

// fileStandIn is what the payload log says of a file part: its name and its type.
func fileStandIn(part *multipart.Part) string {
	return "[file " + part.FileName() + " " + or(part.Header.Get("Content-Type"), "-") + "]"
}

// fieldTap notes a text field's value as it streams upstream: whole on the wire, bounded in the note.
type fieldTap struct {
	part io.Reader
	form *formFields
	name string
	head []byte
}

func (t *fieldTap) Read(p []byte) (int, error) {
	n, err := t.part.Read(p)
	t.head = append(t.head, p[:min(n, maxFieldBytes-len(t.head))]...)
	if err == io.EOF {
		t.form.set(t.name, strings.TrimSpace(string(t.head)))
	}
	return n, err
}

// multipartBoundary answers "" for anything that is not a multipart body, which is the signal to
// take the JSON path.
func multipartBoundary(r *http.Request) string {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return ""
	}
	return params["boundary"]
}

// readMultipart takes the routing fields and hands the body on byte-exact, replaying what the tee
// captured (including read-ahead) before the unread rest. It stops at `model`, so a form leading
// with it captures almost nothing. No model part is refused later by the access check, as with JSON.
// form is every part it walked, for the payload log: a text field's value (bounded like the routing
// ones) and a stand-in for a file — never the file. Parts after `model` are not seen here; a vendor
// route's rewrite notes them as it walks the rest.
func readMultipart(w http.ResponseWriter, r *http.Request, boundary string, limit int64, log *slog.Logger) (model, session string, form map[string]string, err error) {
	form = map[string]string{}
	original := r.Body
	limited := http.MaxBytesReader(w, original, limit)

	seen := &spillBuffer{log: log}
	reader := multipart.NewReader(io.TeeReader(limited, seen), boundary)

	for {
		part, perr := reader.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			err = perr
			break
		}
		name := part.FormName()
		if part.FileName() == "" {
			value, verr := readFormValue(part)
			part.Close()
			if verr != nil {
				err = verr
				break
			}
			form[name] = value
			if name == modelField {
				model = value
				break
			}
			if name == sessionField {
				session = value
			}
			continue
		}
		// A file is walked past and never held. The tee already has these bytes for the upstream;
		// this only advances the reader to the next boundary.
		form[name] = fileStandIn(part)
		_, cerr := io.Copy(io.Discard, part)
		part.Close()
		if cerr != nil {
			err = cerr
			break
		}
	}

	replay, rerr := seen.Reader()
	if rerr != nil {
		// The capture is unreadable, so the body cannot be put back together. Refusing is the only
		// honest answer — forwarding what is left would send the engine a truncated form.
		_ = seen.Close()
		return "", "", nil, rerr
	}
	r.Body = readCloser{Reader: io.MultiReader(replay, limited), spill: seen, origin: original}
	return model, session, form, err
}

// readFormValue takes a bounded prefix of a part and drains the rest, so the reader still lands on
// the next boundary when a value was longer than the gateway will hold.
func readFormValue(part *multipart.Part) (string, error) {
	value, err := io.ReadAll(io.LimitReader(part, maxFieldBytes))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(io.Discard, part); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(value)), nil
}

// rewriteMultipartModel wraps a multipart body so every `model` form field is replaced with
// upstreamModel on read, streaming all other parts (including files) without buffering them, and
// a `response_format` among refusedFormats ends the upload as the client's 400. Each part it
// passes is noted in form, so the payload log has the fields the routing read stopped short of.
// The worker starts lazily on the first Read so an early return before proxying leaks nothing;
// Close interrupts both ends so an aborted upload never strands the goroutine or spill file.
func rewriteMultipartModel(r *http.Request, upstreamModel string, refusedFormats []string, form *formFields) {
	if upstreamModel == "" && len(refusedFormats) == 0 {
		return
	}
	boundary := multipartBoundary(r)
	if boundary == "" {
		return
	}
	r.Body = &multipartModelRewriter{
		orig:           r.Body,
		boundary:       boundary,
		upstreamModel:  upstreamModel,
		refusedFormats: refusedFormats,
		form:           form,
	}
	r.ContentLength = -1
	r.Header.Del("Content-Length")
}

type multipartModelRewriter struct {
	orig           io.ReadCloser
	boundary       string
	upstreamModel  string
	refusedFormats []string
	form           *formFields

	mu        sync.Mutex
	pr        *io.PipeReader
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func (m *multipartModelRewriter) closeOrig() error {
	m.closeOnce.Do(func() {
		m.closeErr = m.orig.Close()
	})
	return m.closeErr
}

func (m *multipartModelRewriter) Read(p []byte) (int, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if m.pr == nil {
		pr, pw := io.Pipe()
		m.pr = pr
		go m.pump(pw)
	}
	pr := m.pr
	m.mu.Unlock()
	return pr.Read(p)
}

func (m *multipartModelRewriter) Close() error {
	m.mu.Lock()
	m.closed = true
	pr := m.pr
	m.mu.Unlock()
	if pr != nil {
		_ = pr.Close()
	}
	return m.closeOrig()
}

// pump ends the pipe on what stopped the rewrite. Whatever did was in the client's form, so the
// hop is handed a refusal of the body: the client's to hear of, not a failure of the upstream.
func (m *multipartModelRewriter) pump(pw *io.PipeWriter) {
	defer m.closeOrig()
	err := m.rewrite(pw)
	var refused domain.Denial
	if err != nil && !errors.As(err, &refused) {
		err = unreadableBody(err)
	}
	_ = pw.CloseWithError(err)
}

func (m *multipartModelRewriter) rewrite(pw *io.PipeWriter) error {
	mr := multipart.NewReader(m.orig, m.boundary)
	mw := multipart.NewWriter(pw)
	if err := mw.SetBoundary(m.boundary); err != nil {
		return err
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return mw.Close()
		}
		if err != nil {
			return err
		}
		body, err := m.partBody(part)
		if err != nil {
			return err
		}
		dst, err := mw.CreatePart(part.Header)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, body); err != nil {
			return err
		}
		_ = part.Close()
	}
}

// partBody is what goes upstream for a part: the upstream's name for a `model` field, a
// `response_format` once it is one the vendor is sent, and any other part as it came. The form
// keeps the client's own `model`, noted when the request was routed.
func (m *multipartModelRewriter) partBody(part *multipart.Part) (io.Reader, error) {
	name := part.FormName()
	if part.FileName() != "" {
		m.form.set(name, fileStandIn(part))
		return part, nil
	}
	switch {
	case name == modelField && m.upstreamModel != "":
		return strings.NewReader(m.upstreamModel), nil
	case name == formatField && len(m.refusedFormats) > 0:
		format, err := readFormValue(part)
		if err != nil {
			return nil, err
		}
		m.form.set(name, format)
		if slices.Contains(m.refusedFormats, strings.ToLower(format)) {
			return nil, domain.Deny(http.StatusBadRequest,
				"response_format "+format+" is not supported for this model: ask for json, verbose_json or text")
		}
		return strings.NewReader(format), nil
	}
	return &fieldTap{part: part, form: m.form, name: name}, nil
}
