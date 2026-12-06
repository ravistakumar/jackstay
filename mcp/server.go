package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
)

// Version is the server version that initialize reports. The jackstay
// command sets it to its own.
var Version = "dev"

// Protocol versions of the initialize handshake that the server echoes;
// any other gets defaultProtocol.
var protocolVersions = []string{"2025-03-26", "2025-06-18", "2025-11-25"}

const defaultProtocol = "2025-11-25"

// Main runs `jackstay mcp --attempt-dir DIR`, the tool server an agent CLI
// starts, on stdin and stdout until stdin ends, and returns its exit code:
// 0, or 2 for a bad command line or an attempt directory that is missing,
// not a directory, or a symbolic link.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("jackstay mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("attempt-dir", "", "the attempt directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch {
	case fs.NArg() > 0:
		fmt.Fprintf(stderr, "jackstay mcp: unexpected argument %q\n", fs.Arg(0))
		return 2
	case *dir == "":
		fmt.Fprintln(stderr, "jackstay mcp: --attempt-dir is required")
		return 2
	}
	fi, err := os.Lstat(*dir)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "jackstay mcp: attempt directory: %v\n", err)
		return 2
	case fi.Mode()&os.ModeSymlink != 0:
		fmt.Fprintf(stderr, "jackstay mcp: attempt directory %s is a symbolic link\n", *dir)
		return 2
	case !fi.IsDir():
		fmt.Fprintf(stderr, "jackstay mcp: attempt directory %s is not a directory\n", *dir)
		return 2
	}
	// A client that has gone away must not kill the server with SIGPIPE:
	// the write fails instead, and stdin ends.
	signal.Ignore(syscall.SIGPIPE)
	if err := Serve(context.Background(), stdin, stdout, stderr, *dir); err != nil {
		fmt.Fprintf(stderr, "jackstay mcp: %v\n", err)
	}
	return 0
}

// Serve is the MCP tool server for the attempt directory attemptDir:
// newline-delimited JSON-RPC 2.0 requests from in, responses to out, a
// line of log per problem to log (which may be nil). It never sends
// requests of its own. tools/call requests are handled concurrently, so
// their responses may go out of order; the other requests are answered
// in order. Serve returns nil when in ends, after cancelling every wait
// for an answer and finishing the calls in progress; cancelling ctx ends
// the waits too, and Serve then returns ctx.Err() without waiting for in.
func Serve(ctx context.Context, in io.Reader, out io.Writer, log io.Writer, attemptDir string) error {
	if log == nil {
		log = io.Discard
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &server{att: attemptDir, out: out, log: log, calls: map[string][]*call{}}
	defer s.wg.Wait()

	type read struct {
		line    []byte
		tooLong bool
		err     error
	}
	lines := make(chan read)
	done := make(chan struct{})
	defer close(done)
	go func() {
		lr := newLineReader(in, MaxLine)
		for {
			line, tooLong, err := lr.next()
			select {
			case lines <- read{line, tooLong, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			cancel()
			return ctx.Err()
		case r := <-lines:
			switch {
			case r.err != nil:
				if !errors.Is(r.err, io.EOF) {
					s.logf("reading: %v", r.err)
				}
				cancel()
				return nil
			case r.tooLong:
				s.send(response{ID: nullID, Error: &rpcError{codeParseError, fmt.Sprintf("parse error: line longer than %d bytes", MaxLine)}})
			case len(bytes.TrimSpace(r.line)) == 0:
			default:
				s.handle(ctx, r.line)
			}
		}
	}
}

// server is one Serve's state.
type server struct {
	att string
	log io.Writer

	wmu sync.Mutex // guards out
	out io.Writer

	mu    sync.Mutex
	calls map[string][]*call // tools/call requests in progress, by ID

	completeMu sync.Mutex // serialises jackstay_complete
	completed  bool

	wg sync.WaitGroup
}

// call is a tools/call in progress.
type call struct {
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

func (s *server) logf(format string, args ...any) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	fmt.Fprintf(s.log, "jackstay mcp: "+format+"\n", args...)
}

// send writes one response line.
func (s *server) send(r response) {
	r.JSONRPC = "2.0"
	b, err := json.Marshal(r)
	if err != nil {
		s.logf("encoding a response: %v", err)
		b, _ = json.Marshal(response{JSONRPC: "2.0", ID: r.ID, Error: &rpcError{-32603, "internal error"}})
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := s.out.Write(append(b, '\n')); err != nil {
		fmt.Fprintf(s.log, "jackstay mcp: writing a response: %v\n", err)
	}
}

func (s *server) reply(id json.RawMessage, result any) { s.send(response{ID: id, Result: result}) }

func (s *server) fail(id json.RawMessage, code int, msg string) {
	s.send(response{ID: id, Error: &rpcError{code, msg}})
}

// handle dispatches one line.
func (s *server) handle(ctx context.Context, line []byte) {
	m, id, perr := parseMessage(line)
	if perr != nil {
		s.fail(id, perr.Code, perr.Message)
		return
	}
	method := *m.Method
	if m.ID == nil {
		s.notification(method, m.Params)
		return
	}
	switch method {
	case "initialize":
		s.reply(m.ID, initializeResult(m.Params))
	case "ping":
		s.reply(m.ID, struct{}{})
	case "tools/list":
		s.reply(m.ID, map[string]any{"tools": tools})
	case "tools/call":
		s.startCall(ctx, m.ID, m.Params)
	default:
		s.fail(m.ID, codeMethodNotFound, "method not found: "+method)
	}
}

func initializeResult(params json.RawMessage) any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	json.Unmarshal(params, &p) // a bad or missing version gets the default
	v := defaultProtocol
	if slices.Contains(protocolVersions, p.ProtocolVersion) {
		v = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": v,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "jackstay", "version": Version},
	}
}

// notification handles a message without an ID: notifications/cancelled
// stops the request it names, and everything else is ignored.
func (s *server) notification(method string, params json.RawMessage) {
	if method != "notifications/cancelled" {
		return
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == nil {
		return
	}
	key := compactID(p.RequestID)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls[key] {
		c.cancelled.Store(true)
		c.cancel()
	}
}

// compactID is the key of a request ID in server.calls: its compact form,
// as parseMessage leaves it.
func compactID(id json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, id) != nil {
		return ""
	}
	return b.String()
}

// startCall runs a tools/call in its own goroutine.
func (s *server) startCall(ctx context.Context, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Name      *string         `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      map[string]any  `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil || p.Name == nil {
		s.fail(id, codeInvalidParams, "invalid params: tools/call needs a tool name")
		return
	}
	if _, ok := findTool(*p.Name); !ok {
		s.fail(id, codeInvalidParams, "unknown tool: "+*p.Name)
		return
	}
	callID, _ := p.Meta["claudecode/toolUseId"].(string)

	cctx, cancel := context.WithCancel(ctx)
	c := &call{cancel: cancel}
	key := compactID(id)
	s.mu.Lock()
	s.calls[key] = append(s.calls[key], c)
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			cancel()
			s.mu.Lock()
			s.calls[key] = slices.DeleteFunc(s.calls[key], func(x *call) bool { return x == c })
			if len(s.calls[key]) == 0 {
				delete(s.calls, key)
			}
			s.mu.Unlock()
		}()
		o := s.callTool(cctx, *p.Name, callID, p.Arguments)
		if o.silent || c.cancelled.Load() {
			return
		}
		s.reply(id, o.render())
	}()
}
