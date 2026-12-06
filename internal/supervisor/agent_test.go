package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

var agentRef = engine.AttemptRef{Run: "run_01AGENT", Stage: "implement", Visit: 2, N: 1}

const agentPrompt = "Implement the spec.\n"

// agentSpec stores the blobs of an agent attempt that follows script (the
// fake agent's steps, as JSON) and returns its spec, with the context the
// engine adds. The run's env.json lets the shim's child re-exec the test
// binary.
func agentSpec(t *testing.T, s *Supervisor, home, work, script string) engine.AttemptSpec {
	t.Helper()
	put := func(b, typ string) blob.Ref {
		r, err := s.opt.Blobs.PutBytes([]byte(b), typ)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	env := filepath.Join(home, "runs", agentRef.Run, "env.json")
	if err := os.MkdirAll(filepath.Dir(env), 0o700); err != nil {
		t.Fatal(err)
	}
	vars, _ := json.Marshal(map[string]string{"PATH": "/usr/bin:/bin", envTestMain: "1"})
	if err := os.WriteFile(env, vars, 0o600); err != nil {
		t.Fatal(err)
	}
	intent := "add the frobnicator"
	return engine.AttemptSpec{
		Kind: engine.AttemptKindAgent, Workdir: work, Timeout: 600e9,
		Agent: "bot", Runner: "fake", Session: "11111111-2222-8333-8444-555555555555",
		Policy:    &engine.AgentPolicy{Access: "write", Network: "off"},
		Prompt:    put(agentPrompt, "text/plain").SHA256,
		Preamble:  engine.PreambleDigest(agentRef.Run, agentRef.Stage, agentRef.Visit, intent),
		Script:    put(script, "application/json").SHA256,
		Produces:  []string{"code-notes"},
		Artifacts: map[string]blob.Ref{"spec": put("# The spec\n", "text/plain")},
		Result:    map[string][]string{"verdict": {"ok", "meh"}},
		Context: &engine.AgentContext{Intent: intent, Notes: []engine.Note{
			{ID: "spec.1.a1/note-1", Stage: "spec", Text: "chose B"}}},
	}
}

// An agent attempt starts through its runner with prompt.md (the preamble,
// then the prompt), context.json and the artifacts it may read in its
// directory; its stream is decoded into the session it bound and, with the
// exit, its usage and why its turn ended; an artifact write's content is
// stored as a blob and taken out of the call's arguments.
func TestAgentAttemptRuns(t *testing.T) {
	s, home := newSupervisor(t)
	work := t.TempDir()
	spec := agentSpec(t, s, home, work, `[
	  {"emit": {"kind": "usage", "usage": {"in": 10, "out": 5, "cache_read": 2, "cache_write": 0, "cost_usd": 0.5, "cumulative": true}}},
	  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "code-notes", "content": "kept <as> is\n"}}},
	  {"tool": {"name": "jackstay_note", "args": {"text": "done soon"}}},
	  {"write_file": {"path": "frob.go", "content": "package frob\n"}},
	  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "frobbed", "result": {"verdict": "ok"}}}}
	]`)
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	dir := AttemptDir(home, agentRef)

	preamble := engine.Preamble(agentRef.Run, agentRef.Stage, agentRef.Visit, "add the frobnicator")
	if got := readFile(t, filepath.Join(dir, PromptFile)); got != preamble+agentPrompt {
		t.Fatalf("prompt.md = %q", got)
	}
	c, err := mcp.ReadContext(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := mcp.Context{V: mcp.ContextVersion, RunID: agentRef.Run, Stage: "implement", Visit: 2, Attempt: 1,
		Intent: "add the frobnicator", Workspace: work, Instructions: agentPrompt, Produces: []string{"code-notes"},
		Artifacts:    []mcp.Artifact{{Name: "spec", SHA256: spec.Artifacts["spec"].SHA256, Bytes: 11}},
		Notes:        []mcp.Note{{ID: "spec.1.a1/note-1", Stage: "spec", Text: "chose B"}},
		ResultSchema: map[string][]string{"verdict": {"ok", "meh"}}, Answers: []mcp.Answer{}}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("context.json\n got %+v\nwant %+v", c, want)
	}
	if got := readFile(t, filepath.Join(dir, mcp.ArtifactsDir, "spec")); got != "# The spec\n" {
		t.Fatalf("artifacts/spec = %q", got)
	}
	var l shim.Launch
	if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
		t.Fatal(err)
	}
	if l.Stdin != PromptFile || l.Cwd != work || l.Interrupt != "INT" || !slices.Contains(l.Argv, "fake-agent") ||
		!slices.Contains(l.Argv, spec.Session) || l.EnvFile == "" || l.EnvSet["JACKSTAY_RUN"] != agentRef.Run {
		t.Fatalf("launch.json %+v", l)
	}
	if got := readFile(t, filepath.Join(dir, runner.FakeScriptFile)); !strings.Contains(got, "jackstay_complete") {
		t.Fatalf("fake-script.json = %q", got)
	}
	if got := readFile(t, filepath.Join(work, "frob.go")); got != "package frob\n" {
		t.Fatalf("the agent's file: %q", got)
	}

	kinds := k.kinds()
	if kinds[0] != engine.ObsStarted || kinds[1] != engine.ObsSessionBound || kinds[len(kinds)-1] != engine.ObsExited {
		t.Fatalf("observations %v", kinds)
	}
	if o := k.all()[1]; o.Session != spec.Session {
		t.Fatalf("session %+v", o)
	}
	tools := k.tools()
	if len(tools) != 3 || tools[0].Tool != mcp.ToolArtifactWrite || string(tools[0].Args) != `{"name":"code-notes"}` ||
		tools[0].ContentBlob == nil || tools[1].ContentBlob != nil {
		t.Fatalf("tool observations %+v", tools)
	}
	if b, err := s.opt.Blobs.ReadChecked(*tools[0].ContentBlob, 0); err != nil || string(b) != "kept <as> is\n" {
		t.Fatalf("artifact content %q, %v", b, err)
	}
	end := k.last(t)
	if end.Code != 0 || end.TurnEnded != runner.ReasonOK ||
		end.Usage != (engine.Usage{InputTokens: 12, OutputTokens: 5, CostUSD: 0.5}) {
		t.Fatalf("exit %+v", end)
	}
	if n := strings.Count(strings.Join(kinds, " "), engine.ObsSessionBound); n != 1 {
		t.Fatalf("%d session observations", n)
	}
}

// A reattach from the journaled offset feeds the decoder what came before
// again without reporting it: the session is not reported twice, and the
// usage before the offset still counts at the exit.
func TestAgentReattachReplays(t *testing.T) {
	s, home := newSupervisor(t)
	gate := filepath.Join(t.TempDir(), "go")
	spec := agentSpec(t, s, home, t.TempDir(), `[
	  {"emit": {"kind": "usage", "usage": {"in": 7, "out": 1, "cache_read": 0, "cache_write": 0, "cost_usd": 0, "cumulative": false}}},
	  {"wait_file": "`+gate+`"},
	  {"emit": {"kind": "usage", "usage": {"in": 3, "out": 1, "cache_read": 0, "cache_write": 0, "cost_usd": 0, "cumulative": false}}},
	  {"exit": 4}
	]`)
	ctx, cancel := context.WithCancel(context.Background())
	var k1 sink
	done := result(func() error { return s.StartAttempt(ctx, agentRef, spec, &k1) })
	k1.wait(t, engine.ObsSessionBound, 10*time.Second)
	var p engine.Observation
	waitFor(t, 10*time.Second, "progress past both lines", func() bool {
		for _, o := range k1.all() {
			if o.Kind == engine.ObsProgress && o.Usage.InputTokens == 7 {
				p = o
				return true
			}
		}
		return false
	})
	cancel()
	if err := await(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("StartAttempt after cancel = %v", err)
	}
	journaled := spec
	journaled.Context = nil // never journaled
	var k2 sink
	re := result(func() error {
		return s.Reattach(context.Background(), agentRef, journaled, engine.Cursor{Offset: p.Offset}, &k2)
	})
	k2.wait(t, engine.ObsStarted, 5*time.Second)
	open(t, gate)
	if err := await(t, re, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, o := range k2.all() {
		if o.Kind == engine.ObsSessionBound {
			t.Fatalf("the reattach reported the session again: %v", k2.kinds())
		}
	}
	end := k2.last(t)
	if end.Kind != engine.ObsExited || end.Code != 4 || end.TurnEnded != runner.ReasonError || end.Usage.InputTokens != 10 {
		t.Fatalf("end %+v", end)
	}
}

// An agent attempt that can never start is reported lost, and no shim is
// started for it.
func TestAgentCannotStart(t *testing.T) {
	for name, change := range map[string]func(*engine.AttemptSpec){
		"prompt missing":   func(s *engine.AttemptSpec) { s.Prompt = strings.Repeat("ab", 32) },
		"script missing":   func(s *engine.AttemptSpec) { s.Script = strings.Repeat("cd", 32) },
		"unknown runner":   func(s *engine.AttemptSpec) { s.Runner = "claude" },
		"preamble differs": func(s *engine.AttemptSpec) { s.Context.Intent = "something else" },
		"artifact missing": func(s *engine.AttemptSpec) {
			s.Artifacts = map[string]blob.Ref{"spec": {SHA256: strings.Repeat("ef", 32), Size: 1}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, home := newSupervisor(t)
			spec := agentSpec(t, s, home, t.TempDir(), `[]`)
			change(&spec)
			var k sink
			if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
				t.Fatal(err)
			}
			if o := k.last(t); o.Kind != engine.ObsLost || !strings.Contains(o.Reason, "cannot be started") || len(k.all()) != 1 {
				t.Fatalf("observations %+v", k.all())
			}
			if exists(filepath.Join(AttemptDir(home, agentRef), shim.LaunchFile)) {
				t.Fatal("launch.json was written")
			}
		})
	}
}
