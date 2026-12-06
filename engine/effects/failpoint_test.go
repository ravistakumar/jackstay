package effects_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/failpoint"
)

// fpHelperEnv marks the re-executed test binary of TestEffectFailpoints; its
// value is a directory the helper reports the repository and branch in.
const fpHelperEnv = "JACKSTAY_EFFECTS_FP_HELPER"

// The executor declares effect.before_do and effect.after_do.
func TestEffectFailpointsAreDeclared(t *testing.T) {
	names := failpoint.Names()
	for _, n := range []string{"effect.before_do", "effect.after_do"} {
		if !slices.Contains(names, n) {
			t.Errorf("failpoint %s is not declared (have %v)", n, names)
		}
	}
}

// effectHelper performs a worktree, a commit and a gate_material effect, in
// that order, in a test binary run with JACKSTAY_FAILPOINT set by the
// parent. Before the commit it writes the repository and branch to the
// directory named by fpHelperEnv, so the parent can look at git after the
// helper is killed.
func effectHelper(t *testing.T, out string) {
	f := newFixture(t)
	if err := os.WriteFile(filepath.Join(out, "where"), []byte(f.repo+"\n"+f.branch+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.makeWorktree(t)
	writeFile(t, f.wt, "built.txt", "artefact\n")
	id, spec := f.commitSpec(hash(1))
	head := wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, id, spec)).Result.SHA
	wantSucceeded(t, f.x.Do(context.Background(), testRun, f.s, "material", materialSpec(f.base, head, "diff")))
}

// Each effect hits effect.before_do before its git work and effect.after_do
// once that work succeeded, before the outcome is returned: a kill at
// before_do of the commit leaves no commit, a kill at after_do leaves
// exactly one.
func TestEffectFailpoints(t *testing.T) {
	if out := os.Getenv(fpHelperEnv); out != "" {
		effectHelper(t, out)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, spec string) (hits []string, killed bool, repo, branch string) {
		t.Helper()
		out := t.TempDir()
		log := filepath.Join(out, "fp.log")
		cmd := exec.Command(exe, "-test.run=^TestEffectFailpoints$", "-test.count=1")
		cmd.Env = append(os.Environ(), fpHelperEnv+"="+out, "JACKSTAY_FAILPOINT="+spec, "JACKSTAY_FAILPOINT_LOG="+log,
			// The helper's temporary directories, left behind when it is
			// killed, go where this test removes them.
			"TMPDIR="+out)
		b, err := cmd.CombinedOutput()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
			killed = true
		} else if err != nil {
			t.Fatalf("helper: %v\n%s", err, b)
		}
		lb, _ := os.ReadFile(log)
		where, _ := os.ReadFile(filepath.Join(out, "where"))
		w := strings.Split(strings.TrimSpace(string(where)), "\n")
		if len(w) != 2 {
			t.Fatalf("helper did not say where it worked: %q\n%s", where, b)
		}
		return strings.Fields(string(lb)), killed, w[0], w[1]
	}
	commitID := engine.CommitEffectID("build", 1)

	t.Run("log only", func(t *testing.T) {
		hits, killed, _, _ := run(t, "")
		want := []string{"effect.before_do", "effect.after_do", "effect.before_do", "effect.after_do", "effect.before_do", "effect.after_do"}
		if killed || !slices.Equal(hits, want) {
			t.Fatalf("hits %v (killed %v), want %v", hits, killed, want)
		}
	})
	t.Run("kill before the commit", func(t *testing.T) {
		hits, killed, repo, branch := run(t, "effect.before_do@2")
		if !killed || len(hits) != 3 || hits[2] != "effect.before_do" {
			t.Fatalf("hits %v (killed %v), want a kill at the second effect.before_do", hits, killed)
		}
		if n := len(commitsWithEffect(t, repo, branch, commitID)); n != 0 {
			t.Fatalf("%d commits carry the effect, want none", n)
		}
	})
	t.Run("kill after the commit", func(t *testing.T) {
		hits, killed, repo, branch := run(t, "effect.after_do@2")
		if !killed || len(hits) != 4 || hits[3] != "effect.after_do" {
			t.Fatalf("hits %v (killed %v), want a kill at the second effect.after_do", hits, killed)
		}
		if n := len(commitsWithEffect(t, repo, branch, commitID)); n != 1 {
			t.Fatalf("%d commits carry the effect, want 1", n)
		}
	})
}
