package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/ravistakumar/jackstay/workflow"
)

// RunnerFake is the fake runner's name, as workflow files write it.
const RunnerFake = workflow.RunnerFake

// FakeScriptFile is the name of the fake agent's script in the attempt
// directory.
const FakeScriptFile = "fake-script.json"

// Fake is the Runner of the scripted fake agent: `jackstay fake-agent`
// following a script (see FakeMain). Its stream is its own NDJSON, one
// Event as JSON per line without the offset, which its decoder maps 1:1 to
// events.
type Fake struct {
	exe    string
	script []byte
}

// NewFake returns the fake runner. exe is the jackstay executable that runs
// the fake agent; script is the JSON script it follows, placed in the
// attempt directory by every Launch.
func NewFake(exe string, script []byte) *Fake {
	return &Fake{exe: exe, script: bytes.Clone(script)}
}

// Name returns RunnerFake.
func (f *Fake) Name() string { return RunnerFake }

// Capabilities returns the fake's: it takes a preset session ID and can
// resume; nothing else.
func (f *Fake) Capabilities() Capabilities {
	return Capabilities{PresetSessionID: true, Resume: true}
}

// Probe reports the fake installed, since it is the jackstay binary itself:
// Path is that executable, Version "fake" and Auth "none".
func (f *Fake) Probe(ctx context.Context) (Probe, error) {
	return Probe{Path: f.exe, Version: "fake", Auth: "none", Installed: true}, nil
}

// Launch returns `<exe> fake-agent --script <AttemptDir>/fake-script.json
// --attempt-dir <AttemptDir>` with the script as a file to place, and
// SIGINT as the interrupt. The attempt directory is where the agent's tool
// steps start `jackstay mcp`. A turn
// with a session adds `--session <id>`, or with Resume `--resume <id>`;
// the agent reports either ID as its session. Launch is pure, and each call
// returns values the caller may change.
func (f *Fake) Launch(t Turn) (Launch, error) {
	switch {
	case t.AttemptDir == "":
		return Launch{}, errors.New("runner: fake: the turn has no attempt directory")
	case !filepath.IsAbs(t.AttemptDir):
		return Launch{}, fmt.Errorf("runner: fake: attempt directory %q is not absolute", t.AttemptDir)
	case t.Resume && t.Session == "":
		return Launch{}, errors.New("runner: fake: resume needs a session")
	}
	argv := []string{f.exe, "fake-agent", "--script", filepath.Join(t.AttemptDir, FakeScriptFile), "--attempt-dir", t.AttemptDir}
	switch {
	case t.Resume:
		argv = append(argv, "--resume", t.Session)
	case t.Session != "":
		argv = append(argv, "--session", t.Session)
	}
	return Launch{
		Argv:      argv,
		Files:     map[string][]byte{FakeScriptFile: bytes.Clone(f.script)},
		Interrupt: syscall.SIGINT,
	}, nil
}

// NewDecoder returns a decoder for the fake agent's stream.
func (f *Fake) NewDecoder() Decoder { return &fakeDecoder{} }

// fakeDecoder decodes the fake agent's stream. It remembers the end of the
// last line and whether the turn ended, for Finish.
type fakeDecoder struct {
	off   int64
	ended bool
}

// Decode maps a line holding one event as JSON to that event, keeping only
// the fields of its kind. Anything else is a raw event: a line that is not
// exactly one JSON object of the right types, a kind other than the
// decodable ones (raw included), or an event missing what its kind needs
// (a session ID, a tool name, usage figures, a known reason). A tool call's
// input is kept in the form json.Marshal produces, and a reset time is made
// UTC and dropped if its year falls outside 0 to 9999, so that every event
// returned marshals and reads back unchanged.
func (d *fakeDecoder) Decode(line []byte, off int64) []Event {
	d.off = off
	e, ok := decodeFake(line)
	if !ok {
		return []Event{RawEvent(line, off)}
	}
	e.Offset = off
	if e.Kind == KindTurnEnded {
		d.ended = true
	}
	return []Event{e}
}

// decodeFake parses line as one fake-stream event.
func decodeFake(line []byte) (Event, bool) {
	// Unmarshal, unlike a Decoder, refuses anything after the value.
	var in Event
	if json.Unmarshal(line, &in) != nil {
		return Event{}, false
	}
	out := Event{Kind: in.Kind}
	switch in.Kind {
	case KindSessionBound:
		if in.Session == "" {
			return Event{}, false
		}
		out.Session, out.Model, out.Version = in.Session, in.Model, in.Version
	case KindMessage, KindWarning:
		out.Text = in.Text
	case KindToolCall:
		if in.Tool == "" {
			return Event{}, false
		}
		out.ToolID, out.Tool = in.ToolID, in.Tool
		if len(in.Input) > 0 {
			// The form json.Marshal gives a RawMessage (compact, with <, >,
			// &, U+2028 and U+2029 escaped) is its fixed point, so the
			// event marshals back to the same bytes.
			b, err := json.Marshal(in.Input)
			if err != nil {
				return Event{}, false
			}
			out.Input = b
		}
	case KindToolResult:
		out.ToolID, out.Output, out.IsError = in.ToolID, in.Output, in.IsError
	case KindUsage:
		if in.Usage == nil {
			return Event{}, false
		}
		out.Usage = in.Usage
	case KindTurnEnded:
		if !slices.Contains(Reasons, in.Reason) {
			return Event{}, false
		}
		out.Reason, out.Text = in.Reason, in.Text
		// A reset time outside years 0 to 9999 in UTC cannot be marshalled,
		// so it is dropped: the turn still ends, as if the agent had not
		// said when the window opens again.
		if in.ResetAt != nil {
			if utc := in.ResetAt.UTC(); utc.Year() >= 0 && utc.Year() <= 9999 {
				out.ResetAt = &utc
			}
		}
	default:
		return Event{}, false
	}
	return out, true
}

// Finish ends a turn the stream did not end: ok for a clean exit, error
// otherwise, at the end of the last line decoded.
func (d *fakeDecoder) Finish(exit Exit) []Event {
	if d.ended {
		return nil
	}
	d.ended = true
	e := Event{Kind: KindTurnEnded, Offset: d.off, Reason: ReasonOK}
	switch {
	case exit.Error != "":
		e.Reason, e.Text = ReasonError, "the fake agent could not start: "+exit.Error
	case exit.Signal != "":
		e.Reason, e.Text = ReasonError, "the fake agent was killed by SIG"+exit.Signal
	case exit.Code != 0:
		e.Reason, e.Text = ReasonError, fmt.Sprintf("the fake agent exited with code %d", exit.Code)
	}
	return []Event{e}
}
