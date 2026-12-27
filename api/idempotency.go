// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// IdempotencyKeyHeader is the request header that makes a write run once: a
// repeat with the same key gets the first run's answer. See EXTEND.md,
// "Dropped connections".
const IdempotencyKeyHeader = "Idempotency-Key"

// Limits of the stored answers. Not configurable. The generated TypeScript
// client stops resending after 5 minutes (connection.gen.ts), well inside
// idempotencyTTL.
const (
	idempotencyTTL       = 10 * time.Minute // how long an answer is kept after its handler finished
	idempotencySweep     = time.Minute      // how often expired answers are deleted
	idempotencyKeyMaxLen = 255              // bytes
)

// A keyed handler must not wait for a client that no longer reads: every
// keyedWriteChunk of the answer has keyedWriteStall to get through, else the
// client counts as gone. Vars only so tests can shorten the time.
var keyedWriteStall = 10 * time.Second

const keyedWriteChunk = 32 << 10

// callID identifies a keyed write: keys are separate per subject, and all
// anonymous callers share one space.
type callID struct {
	subject       string
	authenticated bool
	key           string
}

// keyedCall is a write that runs or ran under an idempotency key.
type keyedCall struct {
	method, path string
	done         chan struct{} // closed when the handler finished

	// Written before done is closed, read only after.
	answer *storedAnswer // nil: the call counts as not run
	until  time.Time     // when answer expires
}

// idempotencyTable holds the keyed writes of one server run, in memory.
type idempotencyTable struct {
	mu    sync.Mutex
	calls map[callID]*keyedCall
}

func newIdempotencyTable() *idempotencyTable {
	return &idempotencyTable{calls: map[callID]*keyedCall{}}
}

// idempotency is the current table; Reset replaces it. A handler still
// running then finishes into the table it started in.
var idempotency atomic.Pointer[idempotencyTable]

func init() { idempotency.Store(newIdempotencyTable()) }

// claim returns the call for id: a new one the caller must run (mine), or
// the one that runs or ran already.
func (t *idempotencyTable) claim(id callID, method, path string) (c *keyedCall, mine bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.calls[id]; ok && !c.expired() {
		return c, false
	}
	c = &keyedCall{method: method, path: path, done: make(chan struct{})}
	t.calls[id] = c
	return c, true
}

// finish ends c with its answer; nil forgets the call, so a repeat runs it.
func (t *idempotencyTable) finish(id callID, c *keyedCall, answer *storedAnswer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if answer == nil {
		delete(t.calls, id)
	}
	c.answer = answer
	c.until = now().Add(idempotencyTTL)
	close(c.done)
}

// expired reports whether c finished more than idempotencyTTL ago.
func (c *keyedCall) expired() bool {
	select {
	case <-c.done:
		return !now().Before(c.until)
	default:
		return false
	}
}

// sweep deletes the expired answers.
func (t *idempotencyTable) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, c := range t.calls {
		if c.expired() {
			delete(t.calls, id)
		}
	}
}

// RunIdempotencySweep deletes expired answers every minute until ctx is
// done. Started by the schemaf app at server start.
func RunIdempotencySweep(ctx context.Context) {
	ticker := time.NewTicker(idempotencySweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			idempotency.Load().sweep()
		}
	}
}

// isWrite reports whether an Idempotency-Key means something on method.
func isWrite(method string) bool {
	return hasBody(method) || method == http.MethodDelete
}

// runOnce runs the OnRequest hook and next for r, whose context already
// carries the authentication result. A write with an Idempotency-Key runs
// once per key and subject, on a context the client's disconnect doesn't
// cancel; a repeat gets the stored answer, waiting for it if necessary.
func runOnce(w http.ResponseWriter, r *http.Request, next http.Handler) {
	keys := r.Header.Values(IdempotencyKeyHeader)
	if len(keys) == 0 || !isWrite(r.Method) {
		runOnRequest(w, r, next)
		return
	}
	if len(keys) > 1 || keys[0] == "" || len(keys[0]) > idempotencyKeyMaxLen {
		WriteError(w, r, Error(ErrBadRequest, "bad_request",
			fmt.Sprintf("%s must be sent once, with 1 to %d bytes", IdempotencyKeyHeader, idempotencyKeyMaxLen)))
		return
	}
	id := callID{key: keys[0]}
	id.subject, id.authenticated = Subject(r.Context())

	table := idempotency.Load()
	for {
		call, mine := table.claim(id, r.Method, r.URL.Path)
		if mine {
			runKeyed(w, r, next, func(answer *storedAnswer) { table.finish(id, call, answer) })
			return
		}
		if call.method != r.Method || call.path != r.URL.Path {
			WriteError(w, r, Error(ErrUnprocessable, "idempotency_key_reused",
				fmt.Sprintf("this %s was already used for %s %s", IdempotencyKeyHeader, call.method, call.path)))
			return
		}
		select {
		case <-call.done:
		case <-r.Context().Done(): // this repeat's client left
			return
		}
		if call.answer != nil {
			// Browsers want their whole upload read before they take an
			// answer; net/http would close the connection instead.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return // this repeat's client left
			}
			call.answer.replay(w)
			return
		}
		// The call counts as not run: this repeat runs it.
	}
}

// runKeyed runs next for the first request of a key and calls finish exactly
// once: with the recorded answer, or with nil if the call counts as not run.
func runKeyed(w http.ResponseWriter, r *http.Request, next http.Handler, finish func(*storedAnswer)) {
	rec := newAnswerRecorder(w)
	r = r.WithContext(context.WithoutCancel(r.Context()))
	body := &watchedBody{ReadCloser: r.Body}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = body
	}

	returned := false
	defer func() {
		p := recover()
		if p != nil && !rec.started && p != http.ErrAbortHandler {
			// net/http would cut the connection; the client would take that
			// for an outage and resend into the same panic.
			rec.restoreHeader()
			WriteError(rec, r, fmt.Errorf("panic: %v\n\n%s", p, debug.Stack()))
			p, returned = nil, true
		}
		if !returned || body.broken.Load() {
			finish(nil)
		} else {
			finish(rec.answer())
		}
		if p != nil {
			panic(p)
		}
	}()
	runOnRequest(rec, r, next)
	returned = true
}

// watchedBody is a request body that notes when reading it failed: the
// connection broke, so what the handler made of it is no answer.
type watchedBody struct {
	io.ReadCloser
	broken atomic.Bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	if err != nil && err != io.EOF && !errors.Is(err, http.ErrBodyReadAfterClose) && !errors.As(err, &tooLarge) {
		b.broken.Store(true)
	}
	return n, err
}

// storedAnswer is the answer of a finished handler.
type storedAnswer struct {
	status int
	header []headerChange
	body   []byte
}

// headerChange is what a handler did to one response header. Only the
// changes are stored: headers set before the handler (X-Schemaf-Version, the
// OnResponseHeaders hook's, a renewed session cookie) belong to each request.
type headerChange struct {
	name   string
	values []string
	add    bool // values were added to the ones already there, not set
}

func (a *storedAnswer) replay(w http.ResponseWriter) {
	h := w.Header()
	for _, c := range a.header {
		switch {
		case c.add:
			h[c.name] = append(h[c.name], c.values...)
		case c.values == nil:
			delete(h, c.name)
		default:
			h[c.name] = slices.Clone(c.values)
		}
	}
	w.WriteHeader(a.status)
	if len(a.body) > 0 {
		w.Write(a.body)
	}
}

// headerChanges returns what turned before into after.
func headerChanges(before, after http.Header) []headerChange {
	var changes []headerChange
	for name, values := range after {
		old := before[name]
		switch {
		case slices.Equal(old, values):
		case len(old) > 0 && len(values) > len(old) && slices.Equal(old, values[:len(old)]):
			changes = append(changes, headerChange{name, slices.Clone(values[len(old):]), true})
		default:
			changes = append(changes, headerChange{name, append([]string{}, values...), false})
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			changes = append(changes, headerChange{name: name})
		}
	}
	return changes
}

// answerRecorder passes a response through to the client and records it. The
// client may be gone: that is no error for the handler, which runs on.
type answerRecorder struct {
	http.ResponseWriter
	before  http.Header // the headers before the handler
	started bool
	gone    bool // the client doesn't take the answer any more
	stored  storedAnswer
	body    bytes.Buffer
}

func newAnswerRecorder(w http.ResponseWriter) *answerRecorder {
	return &answerRecorder{ResponseWriter: w, before: w.Header().Clone()}
}

func (a *answerRecorder) WriteHeader(status int) {
	// 1xx are interim answers, except 101.
	if !a.started && (status >= 200 || status == http.StatusSwitchingProtocols) {
		a.started = true
		a.stored.status = status
		a.stored.header = headerChanges(a.before, a.Header())
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *answerRecorder) Write(p []byte) (int, error) {
	if !a.started {
		a.WriteHeader(http.StatusOK)
	}
	written := 0
	for chunk := range slices.Chunk(p, keyedWriteChunk) {
		if !a.gone {
			err := a.limited(func() error {
				_, err := a.ResponseWriter.Write(chunk)
				return err
			})
			// The handler's own mistakes stay errors, and are no part of the answer.
			if errors.Is(err, http.ErrBodyNotAllowed) || errors.Is(err, http.ErrContentLength) {
				return written, err
			}
			a.gone = err != nil
		}
		a.body.Write(chunk)
		written += len(chunk)
	}
	return written, nil
}

// limited runs write, which sends to the client, for at most keyedWriteStall.
// A ResponseWriter without deadlines (a test's recorder) can't stall.
func (a *answerRecorder) limited(write func() error) error {
	rc := http.NewResponseController(a.ResponseWriter)
	_ = rc.SetWriteDeadline(time.Now().Add(keyedWriteStall))
	err := write()
	if err == nil {
		_ = rc.SetWriteDeadline(time.Time{})
	}
	return err
}

func (a *answerRecorder) Flush() { _ = a.FlushError() }

// FlushError is what http.ResponseController calls.
func (a *answerRecorder) FlushError() error {
	if !a.started {
		a.WriteHeader(http.StatusOK)
	}
	if a.gone {
		return nil
	}
	err := a.limited(http.NewResponseController(a.ResponseWriter).Flush)
	if errors.Is(err, http.ErrNotSupported) {
		return err
	}
	a.gone = err != nil
	return nil
}

// Unwrap gives http.ResponseController the methods not recorded here.
func (a *answerRecorder) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// restoreHeader undoes the handler's header changes.
func (a *answerRecorder) restoreHeader() {
	h := a.Header()
	clear(h)
	for name, values := range a.before {
		h[name] = slices.Clone(values)
	}
}

// answer returns the recorded answer of a handler that returned.
func (a *answerRecorder) answer() *storedAnswer {
	if !a.started { // net/http answers 200 without a body
		a.stored.status = http.StatusOK
		a.stored.header = headerChanges(a.before, a.Header())
	}
	a.stored.body = a.body.Bytes()
	return &a.stored
}
