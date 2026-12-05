package workflow

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// FuzzParse checks that Parse never panics, that every failure is an *Error
// with at least one positioned problem, and that every workflow it accepts
// survives being written out and read again.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		fullExample,
		``,
		`{}`,
		`[]`,
		`{"version": 1}`,
		`{"version": 1, "stages": []}`,
		`{"version": 1, "stages": [{"id": "a", "type": "command"}]}`,
		`{"version": 1, "stages": [{"id": "a", "type": "command", "on_fial": 1}]}`,
		`{"version": 1, "version": 1}`,
		`{"version": 1, "stages": [{"id": "a", "type": "agent"}]}`,
		`{"version": 1, "stages": [{"id": "g", "type": "gate", "show": ["diff", "x"], "on_reject": "g"}]}`,
		`{"version": 1, "defaults": {"timeout": "1h"}, "stages": [{"id": "a", "type": "command", "timeout": "-1s"}]}`,
		`{"version": 1, "workspace": {"root": "sibling", "setup": []}, "env": {"pass": ["A"], "secret": ["B"]}, "stages": [{"id": "a", "type": "command", "run": []}]}`,
		"{\"version\": 1,\n\t\"stages\": [{\"id\": \"é\", \"type\": 5}]}",
		`{"version": 1.5e3, "stages": [null, 1, "x", [], {}]}`,
		`{"a":`, `{"a" 1}`, `{"a":1,}`, "\xef\xbb\xbf{}", "\x00", `"\ud800"`, `[[[[[[[[[[[[`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		wf, err := Parse("fuzz.json", data)
		if err != nil {
			if wf != nil {
				t.Fatalf("Parse returned a workflow and an error: %v", err)
			}
			var perr *Error
			if !errors.As(err, &perr) || len(perr.Problems) == 0 {
				t.Fatalf("error is not an *Error with problems: %T %v", err, err)
			}
			for _, p := range perr.Problems {
				if p.File != "fuzz.json" || p.Line < 1 || p.Col < 1 || p.Msg == "" {
					t.Fatalf("bad problem %+v", p)
				}
			}
			_ = err.Error()
			return
		}
		out, err := json.Marshal(wf)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var viaJSON Workflow
		if err := json.Unmarshal(out, &viaJSON); err != nil {
			t.Fatalf("Unmarshal(%s): %v", out, err)
		}
		if !reflect.DeepEqual(&viaJSON, wf) {
			t.Fatalf("json round trip of %s changed the workflow:\n%+v\n%+v", out, &viaJSON, wf)
		}
		again, err := Parse("again.json", out)
		if err != nil {
			t.Fatalf("Parse(Marshal(w)) = %v\n%s", err, out)
		}
		if !reflect.DeepEqual(again, wf) {
			t.Fatalf("Parse(Marshal(w)) changed the workflow:\n%+v\n%+v", again, wf)
		}
	})
}
