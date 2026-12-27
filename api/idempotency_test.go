// Part of the schemaf framework — https://github.com/flocko-motion/schemaf
// Read the docs, report bugs and feature requests as GitHub issues. We respond quickly.

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// rawFunc is a raw endpoint made of a function.
type rawFunc struct {
	method, path string
	auth         AuthLevel
	fn           func(w http.ResponseWriter, r *http.Request) error
}

func (e rawFunc) Method() string                                         { return e.method }
func (e rawFunc) Path() string                                           { return e.path }
func (e rawFunc) Auth() AuthLevel                                        { return e.auth }
func (e rawFunc) HandleRaw(w http.ResponseWriter, r *http.Request) error { return e.fn(w, r) }

type chessReq struct {
	Name string `json:"name"`
}
type chessResp struct {
	Name string `json:"name"`
	Run  int64  `json:"run"`
}

// typedGame is a typed write endpoint counting its runs.
type typedGame struct{ runs *atomic.Int64 }

func (typedGame) Method() string  { return "POST" }
func (typedGame) Path() string    { return "/api/games" }
func (typedGame) Auth() AuthLevel { return AuthNone }
func (e typedGame) Handle(_ context.Context, req chessReq) (chessResp, error) {
	return chessResp{Name: req.Name, Run: e.runs.Add(1)}, nil
}

// serveKeyed serves the endpoints on a real server, with a signing key.
func serveKeyed(t *testing.T, routes ...Route) string {
	t.Helper()
	Reset()
	t.Cleanup(Reset)
	InitAuth([]byte("test-key"))
	for _, r := range routes {
		Register(r)
	}
	SetOpenAPISpec(specFor(Routes()))
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)
	return srv.URL
}

type answer struct {
	status int
	header http.Header
	body   string
}

func (a answer) code(t *testing.T) string {
	t.Helper()
	var e errorResponse
	if err := json.Unmarshal([]byte(a.body), &e); err != nil {
		t.Fatalf("answer %d %q is no error body: %v", a.status, a.body, err)
	}
	return e.Code
}

// send sends a request; headers are name, value pairs.
func send(t *testing.T, method, url, body string, headers ...string) answer {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{resp.StatusCode, resp.Header, string(b)}
}

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestKeyedWriteRunsOnce(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRoute(typedGame{&runs}, "", "")) + "/api/games"

	first := send(t, "POST", url, `{"name":"chess"}`, "Idempotency-Key", "k1")
	again := send(t, "POST", url, `{"name":"chess"}`, "Idempotency-Key", "k1")
	if first.status != 200 || strings.TrimSpace(first.body) != `{"name":"chess","run":1}` {
		t.Fatalf("first answer = %d %q", first.status, first.body)
	}
	if again.status != 200 || again.body != first.body || again.header.Get("Content-Type") != "application/json" {
		t.Errorf("repeat = %d %q %v, want the first answer", again.status, again.body, again.header)
	}
	if other := send(t, "POST", url, `{"name":"go"}`, "Idempotency-Key", "k2"); !strings.Contains(other.body, `"run":2`) {
		t.Errorf("another key = %q, want a second run", other.body)
	}
	send(t, "POST", url, `{}`)
	send(t, "POST", url, `{}`)
	if n := runs.Load(); n != 4 {
		t.Errorf("%d runs, want 4: two keys, two calls without one", n)
	}
}

// The header means nothing on a read.
func TestKeyOnReadIsIgnored(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRawRoute(rawFunc{"GET", "/api/n", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		fmt.Fprint(w, runs.Add(1))
		return nil
	}}, "", ""))
	for _, want := range []string{"1", "2"} {
		if got := send(t, "GET", url+"/api/n", "", "Idempotency-Key", "k"); got.body != want {
			t.Errorf("GET = %q, want %q", got.body, want)
		}
	}
}

// Status, headers and cookies are replayed, whatever the status; headers the
// repeat gets on its own (here from the response-headers hook) stay its own.
func TestReplayKeepsStatusHeadersAndCookies(t *testing.T) {
	var runs, seen atomic.Int64
	Reset()
	route := NewRawRoute(rawFunc{"PUT", "/api/r", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		runs.Add(1)
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "b", Value: "2"})
		w.Header().Set("X-Mine", "yes")
		w.Header().Del("X-Dropped")
		w.WriteHeader(http.StatusTeapot)
		fmt.Fprint(w, "short ")
		fmt.Fprint(w, "and stout")
		return nil
	}}, "", "")
	t.Cleanup(Reset)
	Register(route)
	SetOpenAPISpec(specFor(Routes()))
	SetOnResponseHeaders(func(r *http.Request, h http.Header) {
		h.Set("X-Request", fmt.Sprint(seen.Add(1)))
		h.Set("X-Dropped", "x")
		h.Add("Set-Cookie", fmt.Sprintf("hook=%d", seen.Load()))
	})
	srv := httptest.NewServer(NewMux())
	t.Cleanup(srv.Close)

	for i := 1; i <= 2; i++ {
		got := send(t, "PUT", srv.URL+"/api/r", "", "Idempotency-Key", "k")
		if got.status != http.StatusTeapot || got.body != "short and stout" || got.header.Get("X-Mine") != "yes" {
			t.Errorf("answer %d = %d %q %v", i, got.status, got.body, got.header)
		}
		if c, want := strings.Join(got.header["Set-Cookie"], "|"), fmt.Sprintf("hook=%d|a=1|b=2", i); c != want {
			t.Errorf("answer %d cookies = %q, want %q", i, c, want)
		}
		if x := got.header.Get("X-Request"); x != fmt.Sprint(i) {
			t.Errorf("answer %d X-Request = %q, want its own", i, x)
		}
		if x := got.header.Get("X-Dropped"); x != "" {
			t.Errorf("answer %d has X-Dropped, which the handler deleted", i)
		}
	}
	if runs.Load() != 1 {
		t.Errorf("%d runs, want 1", runs.Load())
	}
}

func TestRepeatWaitsForRunningCall(t *testing.T) {
	var runs atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/slow", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		n := runs.Add(1)
		close(started)
		<-release
		fmt.Fprintf(w, "run %d", n)
		return nil
	}}, "", "")) + "/api/slow"

	answers := make(chan answer, 2)
	go func() { answers <- send(t, "POST", url, "", "Idempotency-Key", "k") }()
	waitFor(t, "the first call", started)
	go func() { answers <- send(t, "POST", url, "", "Idempotency-Key", "k") }()
	select {
	case a := <-answers:
		t.Fatalf("an answer %q before the handler finished", a.body)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if a := <-answers; a.body != "run 1" {
			t.Errorf("answer = %q, want run 1", a.body)
		}
	}
}

// A client that leaves cancels the context of an unkeyed handler, not that of
// a keyed one; the keyed answer waits for the repeat.
func TestDisconnect(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		t.Run(fmt.Sprintf("keyed=%v", keyed), func(t *testing.T) {
			started, left, cancelled := make(chan struct{}, 1), make(chan struct{}), make(chan bool, 1)
			var runs atomic.Int64
			url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/work", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
				io.Copy(io.Discard, r.Body)
				runs.Add(1)
				started <- struct{}{}
				<-left
				select {
				case <-r.Context().Done():
					cancelled <- true
				case <-time.After(300 * time.Millisecond):
					cancelled <- false
				}
				// The client is gone: writing must not disturb the handler.
				if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20)); keyed && err != nil {
					t.Errorf("writing to a gone client: %v", err)
				}
				return nil
			}}, "", "")) + "/api/work"

			ctx, leave := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader("{}"))
			if keyed {
				req.Header.Set("Idempotency-Key", "k")
			}
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
			waitFor(t, "the handler", started)
			leave()
			close(left)
			if got := <-cancelled; got == keyed {
				t.Fatalf("handler context cancelled = %v", got)
			}
			if keyed {
				if a := send(t, "POST", url, "{}", "Idempotency-Key", "k"); len(a.body) != 1<<20 || runs.Load() != 1 {
					t.Errorf("repeat: %d bytes after %d runs, want the stored answer", len(a.body), runs.Load())
				}
			}
		})
	}
}

func TestPanicBecomesStored500(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/boom", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		runs.Add(1)
		w.Header().Set("Content-Length", "3")
		panic("kaboom")
	}}, "", "")) + "/api/boom"

	first := send(t, "POST", url, "", "Idempotency-Key", "k")
	again := send(t, "POST", url, "", "Idempotency-Key", "k")
	if first.status != 500 || first.code(t) != "internal" || strings.Contains(first.body, "kaboom") {
		t.Errorf("answer = %d %q, want a mute 500", first.status, first.body)
	}
	if again.body != first.body || runs.Load() != 1 {
		t.Errorf("repeat = %q after %d runs, want the stored 500", again.body, runs.Load())
	}
	var body errorResponse
	json.Unmarshal([]byte(first.body), &body)
	if d, ok := LookupError(body.ID); !ok || !strings.Contains(d.Error, "kaboom") || !strings.Contains(d.Error, "idempotency_test.go") {
		t.Errorf("details of the panic = %+v, want its value and stack", d)
	}
}

// Once the response started, a panic can't become a 500: the connection is
// cut and nothing is stored.
func TestPanicAfterResponseStartedIsNoRun(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/boom", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		if runs.Add(1) == 1 {
			fmt.Fprint(w, "half")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler) // quiet in the log
		}
		fmt.Fprint(w, "whole")
		return nil
	}}, "", "")) + "/api/boom"

	req, _ := http.NewRequest("POST", url, nil)
	req.Header.Set("Idempotency-Key", "k")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		if _, err := io.ReadAll(resp.Body); err == nil {
			t.Error("the broken answer was read to its end")
		}
		resp.Body.Close()
	}
	if a := send(t, "POST", url, "", "Idempotency-Key", "k"); a.body != "whole" {
		t.Errorf("repeat = %q, want a new run", a.body)
	}
}

// A body the connection cut off is no run: the repeat runs the handler.
func TestBrokenBodyIsNoRun(t *testing.T) {
	var runs atomic.Int64
	base := serveKeyed(t, NewRoute(typedGame{&runs}, "", ""))
	done := make(chan struct{})
	SetOnRequest(func(ctx context.Context, _ *Admission) (context.Context, error) { return ctx, nil })

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "POST /api/games HTTP/1.1\r\nHost: x\r\nIdempotency-Key: k\r\nContent-Length: 100\r\n\r\n{\"na")
	time.Sleep(50 * time.Millisecond) // the handler is reading the body
	go func() {
		defer close(done)
		if a := send(t, "POST", base+"/api/games", `{"name":"chess"}`, "Idempotency-Key", "k"); a.status != 200 || !strings.Contains(a.body, `"run":1`) {
			t.Errorf("waiting repeat = %d %q, want the first full run", a.status, a.body)
		}
	}()
	time.Sleep(50 * time.Millisecond) // the repeat waits for it
	conn.Close()
	waitFor(t, "the repeat", done)
}

// A body over a size limit is a real answer, and stored.
func TestTooLargeBodyIsStored(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/up", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		runs.Add(1)
		_, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 3))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ErrTooLarge
		}
		return err
	}}, "", "")) + "/api/up"
	for range 2 {
		if a := send(t, "POST", url, "12345", "Idempotency-Key", "k"); a.status != 413 {
			t.Errorf("answer = %d %q, want 413", a.status, a.body)
		}
	}
	if runs.Load() != 1 {
		t.Errorf("%d runs, want 1", runs.Load())
	}
}

func TestKeysAreSeparatePerSubject(t *testing.T) {
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/who", AuthOptional, func(w http.ResponseWriter, r *http.Request) error {
		sub, ok := Subject(r.Context())
		fmt.Fprintf(w, "%q %v", sub, ok)
		return nil
	}}, "", "")) + "/api/who"
	bearer := func(sub string) string {
		tok, err := IssueToken(sub, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + tok
	}
	for _, c := range []struct {
		want    string
		headers []string
	}{
		{`"alice" true`, []string{"Authorization", bearer("alice")}},
		{`"bob" true`, []string{"Authorization", bearer("bob")}},
		{`"" false`, nil},
	} {
		if a := send(t, "POST", url, "", append(c.headers, "Idempotency-Key", "k")...); a.body != c.want {
			t.Errorf("answer = %s, want %s", a.body, c.want)
		}
	}
	// Authentication runs on every repeat.
	if a := send(t, "POST", url, "", "Idempotency-Key", "k", "Authorization", "Bearer nonsense"); a.status != 401 {
		t.Errorf("repeat with a bad token = %d, want 401", a.status)
	}
}

func TestKeyMisuse(t *testing.T) {
	ok := func(w http.ResponseWriter, r *http.Request) error { fmt.Fprint(w, "ok"); return nil }
	url := serveKeyed(t,
		NewRawRoute(rawFunc{"POST", "/api/things/{id}", AuthNone, ok}, "", ""),
		NewRawRoute(rawFunc{"DELETE", "/api/things/{id}", AuthNone, ok}, "", ""))
	if a := send(t, "POST", url+"/api/things/1", "", "Idempotency-Key", "k"); a.body != "ok" {
		t.Fatalf("first use = %d %q", a.status, a.body)
	}
	for _, c := range []struct {
		name, method, path string
		headers            []string
		status             int
		code               string
	}{
		{"other path", "POST", "/api/things/2", []string{"Idempotency-Key", "k"}, 422, "idempotency_key_reused"},
		{"other method", "DELETE", "/api/things/1", []string{"Idempotency-Key", "k"}, 422, "idempotency_key_reused"},
		{"empty", "POST", "/api/things/1", []string{"Idempotency-Key", ""}, 400, "bad_request"},
		{"overlong", "POST", "/api/things/1", []string{"Idempotency-Key", strings.Repeat("k", 256)}, 400, "bad_request"},
		{"two keys", "POST", "/api/things/1", []string{"Idempotency-Key", "a", "Idempotency-Key", "b"}, 400, "bad_request"},
	} {
		if a := send(t, c.method, url+c.path, "", c.headers...); a.status != c.status || a.code(t) != c.code {
			t.Errorf("%s: %d %q, want %d %s", c.name, a.status, a.body, c.status, c.code)
		}
	}
	if a := send(t, "POST", url+"/api/things/1", "", "Idempotency-Key", strings.Repeat("k", 255)); a.body != "ok" {
		t.Errorf("a key of 255 bytes = %d %q, want ok", a.status, a.body)
	}
}

// An answer is kept for 10 minutes after its handler finished; the sweep
// deletes it then. Reset forgets everything.
func TestAnswersExpire(t *testing.T) {
	var runs atomic.Int64
	url := serveKeyed(t, NewRoute(typedGame{&runs}, "", "")) + "/api/games"
	var offset atomic.Int64
	now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { now = time.Now })
	run := func() string {
		return strings.TrimSpace(send(t, "POST", url, `{}`, "Idempotency-Key", "k").body)
	}

	run()
	offset.Store(int64(9*time.Minute + 50*time.Second))
	idempotency.Load().sweep()
	if got := run(); !strings.Contains(got, `"run":1`) {
		t.Errorf("after 9:50 = %s, want the stored answer", got)
	}
	offset.Store(int64(10*time.Minute + time.Second))
	idempotency.Load().sweep()
	if n := len(idempotency.Load().calls); n != 0 {
		t.Errorf("%d answers kept after the sweep, want 0", n)
	}
	if got := run(); !strings.Contains(got, `"run":2`) {
		t.Errorf("after 10 minutes = %s, want a new run", got)
	}
	Reset()
	if got := run(); !strings.Contains(got, `"run":3`) {
		t.Errorf("after Reset = %s, want a new run", got)
	}
}

// A keyed write that streams its answer still streams it.
func TestKeyedStreamingAnswerIsFlushed(t *testing.T) {
	read := make(chan struct{})
	url := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/stream", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		fmt.Fprint(w, "one,")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		<-read
		fmt.Fprint(w, "two")
		return nil
	}}, "", "")) + "/api/stream"
	req, _ := http.NewRequest("POST", url, nil)
	req.Header.Set("Idempotency-Key", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "one," {
		t.Fatalf("first chunk = %q, %v", buf, err)
	}
	close(read)
	io.Copy(io.Discard, resp.Body)
	if a := send(t, "POST", url, "", "Idempotency-Key", "k"); a.body != "one,two" {
		t.Errorf("replay = %q", a.body)
	}
}

// A replay skips the OnRequest hook: the first run went through it.
func TestReplaySkipsOnRequest(t *testing.T) {
	var runs, hooks atomic.Int64
	url := serveKeyed(t, NewRoute(typedGame{&runs}, "", "")) + "/api/games"
	SetOnRequest(func(ctx context.Context, _ *Admission) (context.Context, error) {
		hooks.Add(1)
		return ctx, nil
	})
	for range 3 {
		send(t, "POST", url, `{}`, "Idempotency-Key", "k")
	}
	if hooks.Load() != 1 || runs.Load() != 1 {
		t.Errorf("%d hook calls, %d runs, want one each", hooks.Load(), runs.Load())
	}
}

// A client that stops reading without closing its connection doesn't hold up
// the handler, nor the repeat that waits for it.
func TestStalledClientDoesNotBlock(t *testing.T) {
	keyedWriteStall = 200 * time.Millisecond
	t.Cleanup(func() { keyedWriteStall = 10 * time.Second })
	const size = 20 << 20
	started := make(chan struct{}, 2)
	base := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/big", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		started <- struct{}{}
		_, err := w.Write(make([]byte, size))
		return err
	}}, "", ""))
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() // never read, not closed before the repeat is answered
	fmt.Fprint(conn, "POST /api/big HTTP/1.1\r\nHost: x\r\nIdempotency-Key: k\r\nContent-Length: 0\r\n\r\n")
	waitFor(t, "the first call", started)
	got := make(chan answer, 1)
	go func() { got <- send(t, "POST", base+"/api/big", "", "Idempotency-Key", "k") }()
	select {
	case a := <-got:
		if len(a.body) != size || len(started) != 0 {
			t.Errorf("repeat: %d bytes, %d more runs", len(a.body), len(started))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the repeat waits for the stalled client")
	}
}

// A replay reads the repeat's upload before it answers: a browser whose
// upload is cut short reports a network error instead of the answer.
func TestReplayReadsTheUpload(t *testing.T) {
	base := serveKeyed(t, NewRawRoute(rawFunc{"POST", "/api/up", AuthNone, func(w http.ResponseWriter, r *http.Request) error {
		n, err := io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, n)
		return err
	}}, "", ""))
	const size = 30 << 20
	body := strings.Repeat("x", size)
	send(t, "POST", base+"/api/up", body, "Idempotency-Key", "k")

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /api/up HTTP/1.1\r\nHost: x\r\nIdempotency-Key: k\r\nContent-Length: %d\r\n\r\n", size)
	// Like a browser: the whole upload first, then the answer.
	if _, err := io.WriteString(conn, body); err != nil {
		t.Fatalf("the upload was cut short: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != fmt.Sprint(size) || resp.Close {
		t.Errorf("replay = %q, connection closed: %v", b, resp.Close)
	}
}
