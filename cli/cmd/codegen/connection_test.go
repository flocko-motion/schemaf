package codegen

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flocko-motion/schemaf/api"
)

// nodeDir returns a directory with the generated connection.gen.ts and the
// given files of testdata/.
func nodeDir(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(dir, "connection.gen.ts"): connectionGenTS})
	for _, f := range files {
		writeFiles(t, map[string]string{filepath.Join(dir, f): readFile(t, filepath.Join("testdata", f))})
	}
	return dir
}

// runNode runs node in dir. It needs a Node that runs TypeScript as it is
// (24 or later).
func runNode(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("these tests run connection.gen.ts and need Node 24 or later on the PATH")
	}
	cmd := exec.Command("node", args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node %s: %v\n%s%s", strings.Join(args, " "), err, out, stderr.String())
	}
	return out
}

// The behaviour of connection.gen.ts, with a fake fetch and clock.
func TestConnectionTS(t *testing.T) {
	runNode(t, nodeDir(t, "connection.test.ts"), "--test", "connection.test.ts")
}

// connection.gen.ts compiles in projects with stricter compiler options than
// the scaffold's: an app can't fix a generated file.
func TestConnectionTSTypeChecks(t *testing.T) {
	cmd := exec.Command("npx", "--yes", "--package=typescript@5.7.3", "tsc", "--noEmit", "--strict",
		"--exactOptionalPropertyTypes", "--noUnusedLocals", "--noUnusedParameters",
		"--target", "ES2020", "--lib", "ES2020,DOM,DOM.Iterable", "--module", "ESNext",
		"--moduleResolution", "bundler", "connection.gen.ts")
	cmd.Dir = nodeDir(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tsc: %v\n%s", err, out)
	}
}

// Codegen writes connection.gen.ts next to the client, which imports it.
func TestFrontendGenWritesConnectionTS(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, d := range []string{"frontend", "go"} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := runFrontendGen(); err != nil {
		t.Fatal(err)
	}
	s := readFile(t, "frontend/src/api/generated/connection.gen.ts")
	if !strings.Contains(s, "DO NOT EDIT") || !strings.Contains(s, "export function clientFetch(") {
		t.Errorf("connection.gen.ts:\n%s", s)
	}
}

// api.gen.ts ends with the finished client; what the generator wrote stays.
func TestAppendAPIInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.gen.ts")
	writeFiles(t, map[string]string{path: "export class Api {}\n"})
	if err := appendAPIInstance(path); err != nil {
		t.Fatal(err)
	}
	s := readFile(t, path)
	for _, want := range []string{
		"export class Api {}\n",
		`import { clientFetch } from "./connection.gen";`,
		"export const api = new Api({ customFetch: clientFetch }).api;\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("api.gen.ts lacks %q:\n%s", want, s)
		}
	}
}

// cutProxy is a TCP proxy whose connections can be cut.
type cutProxy struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
	down  bool
}

func startCutProxy(t *testing.T, backend string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{Listener: ln}
	t.Cleanup(func() { ln.Close(); p.set(true) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", backend)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, b)
			down := p.down
			p.mu.Unlock()
			if down {
				c.Close()
				b.Close()
				continue
			}
			go io.Copy(b, c)
			go io.Copy(c, b)
		}
	}()
	return p
}

// set takes the proxy down, cutting every connection, or up again.
func (p *cutProxy) set(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

// End to end: the connection is cut after the write reached the server. The
// server runs it once and to its end, and the client gets its answer.
func TestCutWrite(t *testing.T) {
	var runs atomic.Int64
	started := make(chan struct{}, 10)
	finish := make(chan struct{})
	api.Reset()
	t.Cleanup(api.Reset)
	paths, _ := api.FrameworkOpenAPI()
	paths["/api/games"] = map[string]any{"post": map[string]any{}}
	spec, err := json.Marshal(map[string]any{"openapi": "3.0.3", "paths": paths})
	if err != nil {
		t.Fatal(err)
	}
	api.SetOpenAPISpec(string(spec))
	api.Register(api.NewRawRoute(cutGame{func(w http.ResponseWriter, r *http.Request) error {
		n := runs.Add(1)
		started <- struct{}{}
		<-finish
		if err := r.Context().Err(); err != nil {
			t.Errorf("the handler's context: %v", err)
		}
		fmt.Fprintf(w, "run %d", n)
		return nil
	}}, "", ""))
	srv := httptest.NewServer(api.NewMux())
	t.Cleanup(srv.Close)
	proxy := startCutProxy(t, srv.Listener.Addr().String())

	go func() {
		select {
		case <-started:
		case <-time.After(20 * time.Second):
			t.Error("the write never reached the server")
		}
		proxy.set(true)
		time.Sleep(200 * time.Millisecond) // the client notices, its probe fails
		close(finish)
		proxy.set(false)
	}()
	out := runNode(t, nodeDir(t, "cut.ts"), "cut.ts", "http://"+proxy.Addr().String())
	var got struct {
		Status int
		Body   string
		States []string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Status != 200 || got.Body != "run 1" || runs.Load() != 1 {
		t.Errorf("answer = %+v after %d runs, want run 1 after one", got, runs.Load())
	}
	if !slices.Equal(got.States, []string{"unreachable", "online"}) {
		t.Errorf("states = %q", got.States)
	}
}

type cutGame struct {
	fn func(w http.ResponseWriter, r *http.Request) error
}

func (cutGame) Method() string                                           { return "POST" }
func (cutGame) Path() string                                             { return "/api/games" }
func (cutGame) Auth() api.AuthLevel                                      { return api.AuthNone }
func (g cutGame) HandleRaw(w http.ResponseWriter, r *http.Request) error { return g.fn(w, r) }
