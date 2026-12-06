package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/internal/claudestandin"
	"github.com/ravistakumar/jackstay/internal/codexstandin"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/standin"
)

// jackstay doctor through the real binary, in the default pipeline's
// repository, with this test binary linked as claude and codex: the probe
// runs them with an environment of its own (no envE2E), and they answer
// --version by their name instead of running the tests. The built-in
// workflow's agents both run; doctor starts no daemon.
func TestEndToEndDoctor(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, repo, bin := filepath.Join(tmp, "home"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "bin")
	os.MkdirAll(repo, 0o755)
	os.MkdirAll(bin, 0o755)
	gitT(t, repo, "init", "-q", "-b", "main", "--template=")
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/x\n"), 0o644)
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "initial")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex"} {
		if err := os.Symlink(exe, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errOut := jackstay(t, home, repo, []string{"PATH=" + bin + string(os.PathListSeparator) + standin.PathWithoutAgents()}, "doctor")
	if code != 0 {
		t.Fatalf("doctor: exit %d\n%s%s", code, out, errOut)
	}
	for _, want := range []string{
		filepath.Join(bin, "claude") + " " + claudestandin.Version + ", in the tested range",
		filepath.Join(bin, "codex") + " " + codexstandin.Version + ", in the tested range",
		"none: the built-in default, with the checks detected (go)",
		"agent builder      runs claude",
		"agent reviewer     runs codex",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	if held, _, _ := journal.ProbeLock(home); held {
		t.Fatal("doctor started the daemon")
	}
}
