package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer safe for concurrent use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// resp is a JSON-RPC response as a client reads it.
type resp struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
	line   string
}

// client drives Serve in process over pipes.
type client struct {
	t     *testing.T
	w     *io.PipeWriter
	resps chan resp
	done  chan error
	log   *syncBuffer
	once  sync.Once
}

// timeout bounds every wait in these tests: generous, for a loaded machine.
const timeout = 20 * time.Second

func startServer(t *testing.T, att string) *client {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &client{t: t, w: inW, resps: make(chan resp, 100), done: make(chan error, 1), log: &syncBuffer{}}
	go func() {
		err := Serve(context.Background(), inR, outW, c.log, att)
		outW.Close()
		c.done <- err
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			var r resp
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				r.line = "UNPARSABLE: " + sc.Text()
			} else {
				r.line = sc.Text()
			}
			c.resps <- r
		}
		close(c.resps)
	}()
	t.Cleanup(func() { c.close() })
	return c
}

// close ends stdin and waits for Serve to return nil.
func (c *client) close() {
	c.once.Do(func() {
		c.w.Close()
		select {
		case err := <-c.done:
			if err != nil {
				c.t.Errorf("Serve returned %v", err)
			}
		case <-time.After(timeout):
			c.t.Errorf("Serve did not return after stdin closed")
		}
	})
}

func (c *client) send(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.w, line+"\n"); err != nil {
		c.t.Fatalf("writing %.80q: %v", line, err)
	}
}

func (c *client) next() resp {
	c.t.Helper()
	select {
	case r, ok := <-c.resps:
		if !ok {
			c.t.Fatal("the server closed its output")
		}
		return r
	case <-time.After(timeout):
		c.t.Fatal("no response")
	}
	return resp{}
}

// noResponse checks that nothing arrives for d.
func (c *client) noResponse(d time.Duration) {
	c.t.Helper()
	select {
	case r, ok := <-c.resps:
		if ok {
			c.t.Fatalf("unexpected response %s", r.line)
		}
	case <-time.After(d):
	}
}

// request sends a request and returns the next response, which must have
// the same ID.
func (c *client) request(id any, method string, params any) resp {
	c.t.Helper()
	c.sendRequest(id, method, params)
	r := c.next()
	idb, _ := json.Marshal(id)
	if string(r.ID) != string(idb) {
		c.t.Fatalf("response %s, want ID %s", r.line, idb)
	}
	return r
}

func (c *client) sendRequest(id any, method string, params any) {
	c.t.Helper()
	m := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	b, _ := json.Marshal(m)
	c.send(string(b))
}

// callResult is a decoded tools/call result.
type callResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func (r callResult) text() string {
	if len(r.Content) != 1 {
		return fmt.Sprintf("%d content items", len(r.Content))
	}
	return r.Content[0].Text
}

// nextID numbers the requests of call; clients call from several
// goroutines at once.
var nextID atomic.Int64

// call calls a tool and returns its result, which must not be a JSON-RPC
// error.
func (c *client) call(tool string, args any) callResult {
	c.t.Helper()
	r := c.request(100+nextID.Add(1), "tools/call", map[string]any{"name": tool, "arguments": args})
	return decodeCall(c.t, r)
}

func decodeCall(t *testing.T, r resp) callResult {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("tools/call error %+v", r.Error)
	}
	var cr callResult
	if err := json.Unmarshal(r.Result, &cr); err != nil {
		t.Fatalf("result %s: %v", r.Result, err)
	}
	if len(cr.Content) != 1 || cr.Content[0].Type != "text" {
		t.Fatalf("content = %+v", cr.Content)
	}
	if !cr.IsError && cr.Content[0].Text != string(cr.StructuredContent) {
		t.Fatalf("text %q is not the structured content %s", cr.Content[0].Text, cr.StructuredContent)
	}
	return cr
}

// ok calls a tool that must succeed and decodes its structured result
// into v.
func (c *client) ok(tool string, args any, v any) {
	c.t.Helper()
	r := c.call(tool, args)
	if r.IsError {
		c.t.Fatalf("%s: isError: %s", tool, r.text())
	}
	if v != nil {
		if err := json.Unmarshal(r.StructuredContent, v); err != nil {
			c.t.Fatal(err)
		}
	}
}

// refused calls a tool that must fail with a message containing every
// part of want.
func (c *client) refused(tool string, args any, want ...string) callResult {
	c.t.Helper()
	r := c.call(tool, args)
	if !r.IsError {
		c.t.Fatalf("%s(%v) succeeded: %s", tool, args, r.text())
	}
	for _, w := range want {
		if !strings.Contains(r.text(), w) {
			c.t.Fatalf("%s(%v): message %q does not contain %q", tool, args, r.text(), w)
		}
	}
	return r
}

// testContext is the context of a spec-like stage.
func testContext() Context {
	return Context{
		RunID:        "run_01",
		Stage:        "review",
		Visit:        2,
		Attempt:      1,
		Intent:       "add a flag",
		Workspace:    "/w/run_01",
		Instructions: "Review the change.",
		Produces:     []string{"review"},
		Artifacts:    []Artifact{},
		Notes:        []Note{{ID: "n1", Stage: "spec", Text: "kept it small"}},
		Feedback:     "check go test failed: FAIL x",
		ResultSchema: map[string][]string{"verdict": {"approve", "changes_requested"}},
		Answers:      []Answer{},
	}
}

// newAttempt makes an attempt directory with c as its context (none if
// nil).
func newAttempt(t *testing.T, c *Context) string {
	t.Helper()
	att := filepath.Join(t.TempDir(), "review.2.a1")
	if err := os.Mkdir(att, 0o700); err != nil {
		t.Fatal(err)
	}
	if c != nil {
		if err := WriteContext(att, *c); err != nil {
			t.Fatal(err)
		}
	}
	return att
}

// placeArtifact writes an artifact's content where the daemon puts it and
// returns its listing.
func placeArtifact(t *testing.T, att, name, content string) Artifact {
	t.Helper()
	dir := filepath.Join(att, ArtifactsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Artifact{Name: name, SHA256: sum([]byte(content)), Bytes: int64(len(content))}
}

// spooled returns the requests in att's out/.
func spooled(t *testing.T, att string) []Request {
	t.Helper()
	reqs, err := readSpool(att)
	if err != nil {
		t.Fatal(err)
	}
	return reqs
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
