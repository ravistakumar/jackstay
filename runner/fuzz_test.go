package runner

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// FuzzFakeDecoder feeds the fake decoder arbitrary streams, line by line.
// It must not panic; every event's offset ends a whole line of the input,
// never goes down and stays within it; a raw event keeps at most
// MaxRawBytes; every event survives a JSON round trip; and Replay followed
// by Finish agrees with decoding the same lines.
func FuzzFakeDecoder(f *testing.F) {
	for _, s := range []string{
		"",
		"\n",
		"{\"kind\":\"message\",\"text\":\"hi\"}\n",
		"{\"kind\":\"session_bound\",\"session\":\"s\"}\n{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"2026-12-06T10:00:00+02:00\"}\n",
		"{\"kind\":\"tool_call\",\"tool\":\"t\",\"input\":{ \"a\" : [1, 2] }}\npartial",
		"{\"kind\":\"usage\",\"usage\":{\"in\":1,\"cost_usd\":1e308}}\n\xff\xfe\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"ok\",\"reset_at\":\"0001-01-01T00:00:00Z\"}\n",
		"{\"kind\":\"tool_call\",\"tool\":\"t\",\"input\":{\"a\":\"<b>&\u2028\u2029\"}}\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"9999-12-31T23:00:00-02:00\"}\n",
		"{\"kind\":\"turn_ended\",\"reason\":\"limit\",\"reset_at\":\"0000-01-01T00:30:00+01:00\"}\n",
		strings.Repeat("a\xff", MaxRawBytes) + "\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d := NewFake("jackstay", nil).NewDecoder()
		events := decodeAll(d, data)
		end := d.Finish(Exit{Code: 1})
		var last int64
		for _, e := range append(events, end...) {
			if e.Offset < last || e.Offset < 0 || e.Offset > int64(len(data)) {
				t.Fatalf("offset %d after %d in %d bytes", e.Offset, last, len(data))
			}
			if e.Offset > 0 && data[e.Offset-1] != '\n' {
				t.Fatalf("offset %d does not end a line", e.Offset)
			}
			last = e.Offset
			if e.Kind == KindRaw && len(e.Raw) > MaxRawBytes+len("�") {
				t.Fatalf("raw event keeps %d bytes", len(e.Raw))
			}
			b, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshal %+v: %v", e, err)
			}
			var back Event
			if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, e) {
				t.Fatalf("round trip of %s: %+v, %v", b, back, err)
			}
		}
		// Finish ends the turn exactly when the stream did not.
		ended := false
		for _, e := range events {
			ended = ended || e.Kind == KindTurnEnded
		}
		if ended != (len(end) == 0) {
			t.Fatalf("turn ended in the stream: %v; Finish returned %+v", ended, end)
		}
		r := NewFake("jackstay", nil).NewDecoder()
		Replay(r, data, int64(len(data)))
		if again := r.Finish(Exit{Code: 1}); !reflect.DeepEqual(again, end) {
			t.Fatalf("Finish after Replay = %+v, after decoding = %+v", again, end)
		}
	})
}
