package supervisor

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/internal/scrub"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

// TestSecretsScrubbed: a value named in env.secret that a step prints to
// stdout and stderr, and that a tool call carries, reaches no blob and no
// observation; the placeholder does, and the exit counts the replacements.
func TestSecretsScrubbed(t *testing.T) {
	const secret = "hunter2-very-secret"
	s, home := newSupervisor(t)
	work := t.TempDir()
	env := filepath.Join(home, "runs", ref.Run, "env.json")
	if err := os.MkdirAll(filepath.Dir(env), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte(`{"PATH":"/usr/bin:/bin","TOKEN":"`+secret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "go")
	spec := cmdSpec(work, `echo "out $TOKEN"`, `echo "err $TOKEN" >&2`, waitFile(gate))
	spec.Secret = []string{"TOKEN"}
	var k sink
	done := result(func() error { return s.StartAttempt(context.Background(), ref, spec, &k) })
	dir := AttemptDir(home, ref)
	waitFor(t, 10*time.Second, "the attempt directory", func() bool {
		_, err := os.Stat(dir)
		return err == nil
	})
	// A command has no tool server; the test spools as one would.
	if err := os.MkdirAll(filepath.Join(dir, mcp.OutDir), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(mcp.Request{V: mcp.SpoolVersion, Seq: 1, Tool: mcp.ToolNote, At: time.Now().UTC(),
		CallID: "toolu_" + secret, Args: json.RawMessage(`{"text":"the token is ` + secret + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := mailbox.PublishFlat(filepath.Join(dir, mcp.OutDir), mcp.SpoolName(1), b); err != nil {
		t.Fatal(err)
	}
	k.waitTools(t, 1, 10*time.Second)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, o := range k.all() {
		if j, _ := json.Marshal(o); strings.Contains(string(j), secret) {
			t.Fatalf("observation holds the secret: %s", j)
		}
	}
	tool := k.tools()[0]
	if !strings.Contains(string(tool.Args), "[env.secret TOKEN]") || tool.CallID != "toolu_[env.secret TOKEN]" {
		t.Fatalf("tool = %+v", tool)
	}
	end := k.last(t)
	if end.Kind != engine.ObsExited || end.Stdout == nil || end.Stderr == nil {
		t.Fatalf("end = %+v", end)
	}
	if raw := readFile(t, filepath.Join(dir, shim.StdoutFile)); end.Offset != int64(len(raw)) {
		t.Fatalf("offset %d, want the raw size %d", end.Offset, len(raw))
	}
	for name, r := range map[string]*blob.Ref{"stdout": end.Stdout, "stderr": end.Stderr} {
		got := blobText(t, s, *r)
		if strings.Contains(got, secret) || !strings.Contains(got, "[env.secret TOKEN]") {
			t.Fatalf("%s blob = %q", name, got)
		}
	}
	if end.Scrubbed["TOKEN"] != 4 { // stdout, stderr, and the call's arguments and ID
		t.Fatalf("scrubbed = %v", end.Scrubbed)
	}
}

// TestNoSecretsNoScrubbedField: with no env.secret the exit reports no
// counts, and stderr is still stored.
func TestNoSecretsNoScrubbedField(t *testing.T) {
	s, _ := newSupervisor(t)
	var k sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), `echo oops >&2`), &k); err != nil {
		t.Fatal(err)
	}
	end := k.last(t)
	if end.Scrubbed != nil || end.Stderr == nil || blobText(t, s, *end.Stderr) != "oops\n" {
		t.Fatalf("end = %+v", end)
	}
}

func blobText(t *testing.T, s *Supervisor, r blob.Ref) string {
	t.Helper()
	f, err := s.opt.Blobs.Open(r.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestStderrTailMasksAStraddlingSecret: the agent's stderr tail is cut
// from the end of stderr.log; a secret the cut runs through is masked
// whole, never left as its last bytes.
func TestStderrTailMasksAStraddlingSecret(t *testing.T) {
	const secret = "hunter2-very-secret"
	sc, _ := scrub.New(map[string]string{"TOKEN": secret}, []string{"TOKEN"})
	dir := t.TempDir()
	for cut := 1; cut < len(secret); cut++ {
		// The tail starts cut bytes into the secret.
		body := strings.Repeat("a", 100) + secret + strings.Repeat("b", runner.MaxExitStderr-(len(secret)-cut))
		if err := os.WriteFile(filepath.Join(dir, shim.StderrFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := stderrTail(dir, sc)
		if !strings.HasPrefix(got, "[env.secret TOKEN]") || strings.Contains(got, secret[cut:]+"b") {
			t.Fatalf("cut %d: tail starts %q", cut, got[:min(40, len(got))])
		}
	}
}
