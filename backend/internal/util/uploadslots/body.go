package uploadslots

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// startBytes is what must be there after startTimeout, unless the body is shorter.
const startBytes = 3 << 10

// Variables so a test needn't wait them out.
var (
	startTimeout = 3 * time.Second
	bodyTimeout  = 10 * time.Second
)

// SetTimeoutsForTests changes how long a body may take, until restore is called.
func SetTimeoutsForTests(start, whole time.Duration) (restore func()) {
	previousStart, previousWhole := startTimeout, bodyTimeout
	startTimeout, bodyTimeout = start, whole
	return func() { startTimeout, bodyTimeout = previousStart, previousWhole }
}

// LimitUnread bounds the body of a request that may be refused without reading it:
// net/http reads what is left of it before it answers. Body.Read sets its own limits.
func LimitUnread(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(startTimeout))
}

// ErrCut is a body that was cut off because its place went to another sender.
var ErrCut = errors.New("cut off in favor of another upload")

// Body is a request's body, which may be cut off while it is read.
type Body struct {
	w        http.ResponseWriter
	r        *http.Request
	maxBytes int64

	mu         sync.Mutex
	ended, cut bool
}

// NewBody bounds r's body: over maxBytes, Read fails with a *http.MaxBytesError.
func NewBody(w http.ResponseWriter, r *http.Request, maxBytes int64) *Body {
	return &Body{w: w, r: r, maxBytes: maxBytes}
}

// Read reads the whole body, which must arrive within 10 s and not slower than a
// browser sends it: 3 KB, or all of it, within 3 s.
func (b *Body) Read() ([]byte, error) {
	start := time.Now()
	if !b.setDeadline(start.Add(startTimeout)) {
		return nil, ErrCut
	}
	limited := http.MaxBytesReader(b.w, b.r.Body, b.maxBytes)
	var body bytes.Buffer
	_, err := io.CopyN(&body, limited, startBytes)
	if err == nil {
		if !b.setDeadline(start.Add(bodyTimeout)) {
			return nil, ErrCut
		}
		_, err = body.ReadFrom(limited)
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if !b.end(err == nil) {
		return nil, ErrCut
	}
	if err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}

// setDeadline is false once the body is cut off, whose deadline must stay as it is. A
// writer without deadlines (a test's recorder) is read without them.
func (b *Body) setDeadline(at time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.cut {
		_ = http.NewResponseController(b.w).SetReadDeadline(at)
	}
	return !b.cut
}

// end is false when the body was cut off first. After it, it can't be.
func (b *Body) end(arrived bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cut {
		return false
	}
	b.ended = true
	if arrived {
		// The limit was the body's only, not the rest of the request's.
		_ = http.NewResponseController(b.w).SetReadDeadline(time.Time{})
	}
	return true
}

// cutOff ends the reading at once; false when it has ended already.
func (b *Body) cutOff() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ended || b.cut {
		return false
	}
	b.cut = true
	_ = http.NewResponseController(b.w).SetReadDeadline(time.Unix(1, 0))
	return true
}
