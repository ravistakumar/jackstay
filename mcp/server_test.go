package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

type initResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

func decodeInit(t *testing.T, r resp) initResult {
	t.Helper()
	var ir initResult
	if r.Error != nil || json.Unmarshal(r.Result, &ir) != nil {
		t.Fatalf("initialize: %s", r.line)
	}
	return ir
}

// The order Claude Code 2.1.326 used in the spike (c1.mcp.log): discover,
// which fails, then initialize at 2025-11-25, initialized, tools/list. No
// context.json is needed for any of it.
func TestClaudeHandshake(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	c.send(`{"jsonrpc":"2.0","id":"server-discover-probe-1","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`)
	r := c.next()
	if string(r.ID) != `"server-discover-probe-1"` || r.Error == nil || r.Error.Code != -32601 {
		t.Fatalf("server/discover: %s", r.line)
	}
	c.send(`{"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"roots":{"listChanged":true}},"clientInfo":{"name":"claude-code","version":"2.1.326"}},"jsonrpc":"2.0","id":0}`)
	r = c.next()
	if string(r.ID) != "0" {
		t.Fatalf("initialize: %s", r.line)
	}
	ir := decodeInit(t, r)
	if ir.ProtocolVersion != "2025-11-25" || ir.ServerInfo.Name != "jackstay" || ir.ServerInfo.Version == "" {
		t.Fatalf("initialize: %s", r.line)
	}
	if tools, ok := ir.Capabilities["tools"].(map[string]any); !ok || len(tools) != 0 || len(ir.Capabilities) != 1 {
		t.Fatalf("capabilities: %s", r.line)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"method":"tools/list","jsonrpc":"2.0","id":1}`)
	checkToolList(t, c.next())
}

// The order Codex 0.167.0 used (x1.mcp.log): initialize at 2025-06-18,
// initialized, tools/list with a _meta.
func TestCodexHandshake(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	c.send(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{"form":{}}},"clientInfo":{"name":"codex-mcp-client","version":"0.167.0"}}}`)
	if ir := decodeInit(t, c.next()); ir.ProtocolVersion != "2025-06-18" {
		t.Fatalf("protocolVersion = %q", ir.ProtocolVersion)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"progressToken":0}}}`)
	r := c.next()
	if string(r.ID) != "1" {
		t.Fatalf("tools/list: %s", r.line)
	}
	checkToolList(t, r)
}

func checkToolList(t *testing.T, r resp) {
	t.Helper()
	var res struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                     `json:"type"`
				Properties           map[string]json.RawMessage `json:"properties"`
				Required             []string                   `json:"required"`
				AdditionalProperties *bool                      `json:"additionalProperties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if r.Error != nil || json.Unmarshal(r.Result, &res) != nil {
		t.Fatalf("tools/list: %s", r.line)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
		s := tl.InputSchema
		if len(tl.Description) < 40 || s.Type != "object" || s.Properties == nil || s.Required == nil ||
			s.AdditionalProperties == nil || *s.AdditionalProperties {
			t.Errorf("tool %s: description %q, schema %+v", tl.Name, tl.Description, s)
		}
		for _, req := range s.Required {
			if _, ok := s.Properties[req]; !ok {
				t.Errorf("tool %s requires %q, which is not a property", tl.Name, req)
			}
		}
	}
	want := []string{"jackstay_context", "jackstay_artifact_read", "jackstay_artifact_write", "jackstay_note", "jackstay_ask_human", "jackstay_complete"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
	if !strings.Contains(r.line, `"required":[]`) {
		t.Errorf("jackstay_context's required is not an empty list: %s", r.line)
	}
}

func TestInitializeVersions(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	for _, tc := range []struct{ params, want string }{
		{`{"protocolVersion":"2025-03-26"}`, "2025-03-26"},
		{`{"protocolVersion":"2025-11-25"}`, "2025-11-25"},
		{`{"protocolVersion":"2099-01-01"}`, "2025-11-25"},
		{`{"protocolVersion":7}`, "2025-11-25"},
		{`{}`, "2025-11-25"},
		{`null`, "2025-11-25"},
	} {
		c.send(`{"jsonrpc":"2.0","id":3,"method":"initialize","params":` + tc.params + `}`)
		if ir := decodeInit(t, c.next()); ir.ProtocolVersion != tc.want {
			t.Errorf("params %s: protocolVersion %q, want %q", tc.params, ir.ProtocolVersion, tc.want)
		}
	}
	c.send(`{"jsonrpc":"2.0","id":4,"method":"initialize"}`)
	if ir := decodeInit(t, c.next()); ir.ProtocolVersion != "2025-11-25" {
		t.Errorf("no params: %q", ir.ProtocolVersion)
	}
}

// ping answers {}; unknown methods with an ID get -32601, and unknown
// notifications nothing; requests are served before initialize.
func TestPingAndUnknown(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	if r := c.request(1, "ping", nil); r.Error != nil || string(r.Result) != "{}" {
		t.Fatalf("ping: %s", r.line)
	}
	if r := c.request("x", "resources/list", nil); r.Error == nil || r.Error.Code != -32601 || !strings.Contains(r.Error.Message, "resources/list") {
		t.Fatalf("unknown method: %s", r.line)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/whatever","params":{}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":999}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":"garbage"}`)
	c.send(``)
	c.send(`   `)
	if r := c.request(2, "ping", nil); r.Error != nil {
		t.Fatalf("ping: %s", r.line)
	}
	if r := c.request(2.5, "tools/call", map[string]any{"name": "nope"}); r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("unknown tool: %s", r.line)
	}
	if r := c.request(3, "tools/call", "not an object"); r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("bad params: %s", r.line)
	}
}

// Faults in a message get their JSON-RPC error, and the next line works.
func TestMalformed(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	for _, tc := range []struct {
		line string
		code int
		id   string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"ping"`, -32700, "null"},
		{`not json`, -32700, "null"},
		{"\xff\xfe", -32700, "null"},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600, "null"},
		{`[]`, -32600, "null"},
		{`5`, -32600, "null"},
		{`"ping"`, -32600, "null"},
		{`{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, -32600, "null"},
		{`{"jsonrpc":"2.0","id":true,"method":"ping"}`, -32600, "null"},
		{`{"jsonrpc":"2.0","id":7}`, -32600, "7"},
		{`{"jsonrpc":"2.0","id":7,"method":5}`, -32600, "null"},
		{`{"jsonrpc":"2.0"}`, -32600, "null"},
	} {
		c.send(tc.line)
		r := c.next()
		if r.Error == nil || r.Error.Code != tc.code || string(r.ID) != tc.id {
			t.Errorf("%q: got %s, want code %d id %s", tc.line, r.line, tc.code, tc.id)
		}
		if r := c.request(1, "ping", nil); r.Error != nil {
			t.Fatalf("ping after %q: %s", tc.line, r.line)
		}
	}
}

// A line over MaxLine is a parse error, and the line after it works; a
// line of exactly MaxLine is read.
func TestOverlongLine(t *testing.T) {
	c := startServer(t, newAttempt(t, nil))
	go func() {
		io.WriteString(c.w, strings.Repeat("x", MaxLine+1)+"\n")
		io.WriteString(c.w, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
	}()
	r := c.next()
	if r.Error == nil || r.Error.Code != -32700 || string(r.ID) != "null" {
		t.Fatalf("overlong line: %s", r.line)
	}
	if r := c.next(); string(r.ID) != "2" || r.Error != nil {
		t.Fatalf("ping after the overlong line: %s", r.line)
	}
	head := `{"jsonrpc":"2.0","id":3,"method":"ping","params":{"pad":"`
	tail := `"}}`
	exact := head + strings.Repeat("y", MaxLine-len(head)-len(tail)) + tail
	go io.WriteString(c.w, exact+"\r\n")
	if r := c.next(); string(r.ID) != "3" || r.Error != nil {
		t.Fatalf("line of exactly MaxLine bytes: %.200s", r.line)
	}
}

// At the end of its input Serve returns nil, having answered everything,
// even a last line without a newline.
func TestEOFReturnsNil(t *testing.T) {
	in := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"jackstay_note","arguments":{"text":"x"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(in), &out, nil, newAttempt(t, nil)); err != nil {
		t.Fatalf("Serve = %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	var ids []string
	for _, l := range lines {
		var r resp
		json.Unmarshal([]byte(l), &r)
		ids = append(ids, string(r.ID))
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"1", "2", "3"}) {
		t.Fatalf("responses:\n%s", out.String())
	}
}

// A cancelled ctx ends Serve without waiting for its input.
func TestServeContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	defer inW.Close()
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, inR, io.Discard, nil, newAttempt(t, nil)) }()
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(timeout):
		t.Fatal("Serve did not return")
	}
}

// A question waiting for its answer does not hold up other requests, and
// is answered when the reply arrives.
func TestConcurrentAsk(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.sendRequest(5, "tools/call", map[string]any{"name": "jackstay_ask_human", "arguments": map[string]any{"question": "Which?", "wait_seconds": 120}})
	waitFor(t, "the question in out/", func() bool { return len(spooled(t, att)) == 1 })
	start := time.Now()
	r := c.request(6, "tools/list", nil)
	checkToolList(t, r)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("tools/list took %v behind a waiting question", d)
	}
	if err := WriteReply(att, Reply{Seq: 1, OK: true, Result: json.RawMessage(`{"answer":"the first"}`)}); err != nil {
		t.Fatal(err)
	}
	r = c.next()
	if string(r.ID) != "5" {
		t.Fatalf("got %s, want the answer to 5", r.line)
	}
	var a askResult
	cr := decodeCall(t, r)
	json.Unmarshal(cr.StructuredContent, &a)
	if cr.IsError || a != (askResult{Status: "answered", Answer: "the first", QuestionID: "q-review.2.a1-1"}) {
		t.Fatalf("answer: %s", r.line)
	}
}

// A cancelled question gets no response; the server goes on.
func TestCancelledAsk(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.sendRequest("q7", "tools/call", map[string]any{"name": "jackstay_ask_human", "arguments": map[string]any{"question": "Which?", "wait_seconds": 120}})
	waitFor(t, "the question in out/", func() bool { return len(spooled(t, att)) == 1 })
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"q7","reason":"interrupted"}}`)
	if r := c.request(8, "ping", nil); r.Error != nil {
		t.Fatalf("ping: %s", r.line)
	}
	// An answer arriving now changes nothing: the call is gone.
	WriteReply(att, Reply{Seq: 1, OK: true, Result: json.RawMessage(`{"answer":"late"}`)})
	c.noResponse(3 * askPoll)
	c.close()
	for r := range c.resps {
		t.Errorf("response after cancel: %s", r.line)
	}
}

// The end of stdin ends a waiting question: no response, and Serve
// returns at once rather than after wait_seconds.
func TestEOFEndsAsk(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.sendRequest(9, "tools/call", map[string]any{"name": "jackstay_ask_human", "arguments": map[string]any{"question": "Which?", "wait_seconds": 600}})
	waitFor(t, "the question in out/", func() bool { return len(spooled(t, att)) == 1 })
	start := time.Now()
	c.close()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Serve took %v to return", d)
	}
	for r := range c.resps {
		t.Errorf("response after EOF: %s", r.line)
	}
}
