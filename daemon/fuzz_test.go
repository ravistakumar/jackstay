package daemon

import (
	"slices"
	"strings"
	"testing"
)

// FuzzParseCommand feeds parseCommand inbox files as anyone who can write to
// inbox/new could make them. It must never panic, and it may accept a file
// only if the file is named for the command's own ID and the command is of
// a known type and version.
func FuzzParseCommand(f *testing.F) {
	const name = "cmd_01kf3x0000000000000000000a.json"
	f.Add(name, []byte(`{"v":1,"id":"cmd_01kf3x0000000000000000000a","type":"gate.decide","args":{"gate":"approve.1","choice":"approve","seen":"x"}}`))
	f.Add(name, []byte(`{"v":1,"id":"cmd_01kf3x0000000000000000000a","type":"run.create","args":{}}`))
	f.Add("../cmd_01kf3x0000000000000000000a.json", []byte(`{"v":1,"id":"../cmd_01kf3x0000000000000000000a","type":"run.cancel"}`))
	f.Add(name, []byte(`{"v":1,"id":"cmd_01kf3x0000000000000000000a","type":"run.cancel","via":"`+strings.Repeat("x", 300)+`"}`))
	f.Add(name, []byte("\x00\xff{"))
	f.Add(name, []byte(`[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[`))
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		c, reason := parseCommand(name, data)
		if reason != "" {
			return
		}
		if c.ID+".json" != name {
			t.Fatalf("accepted %q for file %q", c.ID, name)
		}
		if strings.ContainsAny(name, "/\\\x00") {
			t.Fatalf("accepted a file name with a path separator or NUL: %q", name)
		}
		if !slices.Contains(commandTypes, c.Type) {
			t.Fatalf("accepted unknown type %q", c.Type)
		}
		if len(c.Via) > maxVia {
			t.Fatalf("accepted via of %d bytes", len(c.Via))
		}
	})
}
