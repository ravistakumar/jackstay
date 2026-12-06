package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// Arbitrary input never panics the server; every output line is one
// JSON-RPC 2.0 response; there are no more responses than lines, and no
// more responses for an ID than requests that carried it.
func FuzzServe(f *testing.F) {
	for _, seed := range []string{
		`{"jsonrpc":"2.0","id":"server-discover-probe-1","method":"server/discover","params":{}}`,
		`{"method":"initialize","params":{"protocolVersion":"2025-11-25"},"jsonrpc":"2.0","id":0}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + `{"method":"tools/list","jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"jackstay_note","arguments":{"text":"hi"},"_meta":{"claudecode/toolUseId":"t"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"jackstay_ask_human","arguments":{"question":"q"}}}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
		`{"id":1,"id":2,"method":"ping"}` + "\r\n" + `{"id":1,"method":"ping"}`,
		"\x00\xff{\n\n",
		`{"jsonrpc":"2.0","id":-1.5e3,"method":"ping"}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var out bytes.Buffer
		if err := Serve(context.Background(), bytes.NewReader(data), &out, nil, t.TempDir()); err != nil {
			t.Fatalf("Serve = %v", err)
		}
		lines := bytes.Split(data, []byte("\n"))
		if len(lines[len(lines)-1]) == 0 {
			lines = lines[:len(lines)-1]
		}
		requests := map[string]int{}
		for _, l := range lines {
			var m map[string]json.RawMessage
			if json.Unmarshal(l, &m) == nil && m["id"] != nil {
				var b bytes.Buffer
				json.Compact(&b, m["id"])
				requests[b.String()]++
			}
		}
		responses := map[string]int{}
		n := 0
		for _, l := range bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte("\n")) {
			if len(l) == 0 && out.Len() == 0 {
				break
			}
			n++
			var r struct {
				JSONRPC string           `json:"jsonrpc"`
				ID      json.RawMessage  `json:"id"`
				Result  *json.RawMessage `json:"result"`
				Error   *rpcError        `json:"error"`
			}
			if err := json.Unmarshal(l, &r); err != nil || r.JSONRPC != "2.0" || r.ID == nil || (r.Result == nil) == (r.Error == nil) {
				t.Fatalf("bad response line %q", l)
			}
			if id := string(r.ID); id != "null" {
				responses[id]++
				if responses[id] > requests[id] {
					t.Fatalf("%d responses for id %s, from %d requests", responses[id], id, requests[id])
				}
			}
		}
		if n > len(lines) {
			t.Fatalf("%d responses to %d lines", n, len(lines))
		}
	})
}
