package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/runner"
)

// resumeSpec turns spec into the resume of session in attempt ref: its
// prompt is the stored "interrupted" text.
func resumeSpec(t *testing.T, s *Supervisor, spec engine.AttemptSpec, ref engine.AttemptRef, session string) engine.AttemptSpec {
	t.Helper()
	text := engine.ResumeText(engine.ResumeInterrupted, ref.Run, ref.Stage, ref.Visit)
	r, err := s.opt.Blobs.PutBytes([]byte(text), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	spec.Resume, spec.Session, spec.ResumePrompt = true, session, r.SHA256
	return spec
}

const completeScript = `[{"tool": {"name": "jackstay_artifact_write", "args": {"name": "code-notes", "content": "n\n"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "resumed", "result": {"verdict": "ok"}}}}]`

// A resumed attempt runs the fake agent with --resume and the session the
// earlier attempt bound, which the agent binds again; its prompt.md is the
// resume text alone, and context.json still has the stage's instructions.
// A fresh start has --session and no --resume.
func TestAgentResumeLaunch(t *testing.T) {
	t.Run("resume", func(t *testing.T) {
		s, home := newSupervisor(t)
		ref := agentRef
		ref.N = 2
		const session = "99999999-2222-8333-8444-555555555555"
		spec := resumeSpec(t, s, agentSpec(t, s, home, t.TempDir(), completeScript), ref, session)
		var k sink
		if err := await(t, result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) }), 20*time.Second); err != nil {
			t.Fatal(err)
		}
		dir := AttemptDir(home, ref)
		var l shim.Launch
		if err := shim.ReadJSON(filepath.Join(dir, shim.LaunchFile), &l); err != nil {
			t.Fatal(err)
		}
		i := slices.Index(l.Argv, "--resume")
		if i < 0 || i+1 >= len(l.Argv) || l.Argv[i+1] != session || slices.Contains(l.Argv, "--session") {
			t.Fatalf("argv %q", l.Argv)
		}
		if got, want := readFile(t, filepath.Join(dir, PromptFile)), engine.ResumeText(engine.ResumeInterrupted, ref.Run, ref.Stage, ref.Visit); got != want {
			t.Fatalf("prompt.md = %q, want %q", got, want)
		}
		if got := readFile(t, filepath.Join(dir, "context.json")); !strings.Contains(got, "Implement the spec.") {
			t.Fatalf("context.json lacks the instructions: %s", got)
		}
		var bound []string
		for _, o := range k.all() {
			if o.Kind == engine.ObsSessionBound {
				bound = append(bound, o.Session)
			}
		}
		if !slices.Equal(bound, []string{session}) {
			t.Fatalf("sessions bound %v", bound)
		}
		if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 0 || len(k.tools()) != 2 {
			t.Fatalf("end %+v tools %+v", end, k.tools())
		}
	})
	t.Run("fresh", func(t *testing.T) {
		s, home := newSupervisor(t)
		ref := agentRef
		ref.N = 2
		spec := agentSpec(t, s, home, t.TempDir(), completeScript)
		spec.Session = engine.FreshSessionID(ref.Run, ref.Stage, ref.Visit, 2)
		var k sink
		if err := await(t, result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) }), 20*time.Second); err != nil {
			t.Fatal(err)
		}
		var l shim.Launch
		if err := shim.ReadJSON(filepath.Join(AttemptDir(home, ref), shim.LaunchFile), &l); err != nil {
			t.Fatal(err)
		}
		if i := slices.Index(l.Argv, "--session"); i < 0 || l.Argv[i+1] != spec.Session || slices.Contains(l.Argv, "--resume") {
			t.Fatalf("argv %q", l.Argv)
		}
	})
	t.Run("resume prompt missing", func(t *testing.T) {
		s, home := newSupervisor(t)
		ref := agentRef
		ref.N = 2
		spec := resumeSpec(t, s, agentSpec(t, s, home, t.TempDir(), completeScript), ref, "s")
		spec.ResumePrompt = strings.Repeat("ab", 32)
		var k sink
		if err := await(t, result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) }), 10*time.Second); err != nil {
			t.Fatal(err)
		}
		if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart || !strings.Contains(o.Reason, "resume prompt") {
			t.Fatalf("observations %+v", k.all())
		}
	})
}

// An agent that cannot start is reported lost with CannotStart, so the
// engine does not retry it.
func TestAgentCannotStartIsMarked(t *testing.T) {
	s, home := newSupervisor(t)
	spec := agentSpec(t, s, home, t.TempDir(), `[]`)
	spec.Runner = "claude"
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if o := k.last(t); o.Kind != engine.ObsLost || !o.CannotStart {
		t.Fatalf("observations %+v", k.all())
	}
}

// An agent attempt after the first of its visit does not start while the
// previous attempt's child.lock is held (a straggler of the attempt it
// follows still runs in the worktree); it starts once the lock is free.
func TestAgentResumeWaitsForChildLock(t *testing.T) {
	s, home := newSupervisor(t)
	prev := agentRef
	prevDir := AttemptDir(home, prev)
	if err := os.MkdirAll(prevDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(prevDir, shim.ChildLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ref := agentRef
	ref.N = 2
	spec := resumeSpec(t, s, agentSpec(t, s, home, t.TempDir(), completeScript), ref, "sess-1")
	var k sink
	done := result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) })
	time.Sleep(500 * time.Millisecond) // 25 polls
	if len(k.all()) != 0 || exists(filepath.Join(AttemptDir(home, ref), shim.LaunchFile)) {
		t.Fatalf("started while child.lock is held: %+v", k.all())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := await(t, done, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if end := k.last(t); end.Kind != engine.ObsExited || end.Code != 0 {
		t.Fatalf("end %+v", k.all())
	}
}

// The reset time of a usage limit is reported with the exit.
func TestAgentLimitResetReported(t *testing.T) {
	s, home := newSupervisor(t)
	spec := agentSpec(t, s, home, t.TempDir(), `[
	  {"emit": {"kind": "turn_ended", "reason": "limit", "reset_at": "2030-01-02T03:04:05Z"}},
	  {"exit": 1}
	]`)
	var k sink
	if err := await(t, result(func() error { return s.StartAttempt(context.Background(), agentRef, spec, &k) }), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	end := k.last(t)
	want := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	if end.Kind != engine.ObsExited || end.TurnEnded != runner.ReasonLimit || end.ResetAt == nil || !end.ResetAt.Equal(want) {
		t.Fatalf("end %+v", end)
	}
}
