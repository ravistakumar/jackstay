package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/mcp"
)

// spoolMain publishes tool call seq (a decimal), a jackstay_note, in the
// attempt directory att, as the tool server would.
func spoolMain(att, seq string) int {
	n, err := strconv.ParseInt(seq, 10, 64)
	if err != nil {
		return 5
	}
	b, err := json.Marshal(mcp.Request{V: mcp.SpoolVersion, Seq: n, Tool: "jackstay_note", At: time.Now().UTC(),
		CallID: fmt.Sprintf("toolu_%d", n), Args: json.RawMessage(fmt.Sprintf(`{"text":"note %d"}`, n))})
	if err != nil {
		return 6
	}
	if err := mailbox.PublishFlat(filepath.Join(att, mcp.OutDir), mcp.SpoolName(n), b); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 7
	}
	return 0
}

// A command stage whose child spools two tool calls, with the daemon
// SIGKILLed after the first is journaled and the second spooled while no
// daemon runs: once a new daemon finishes the run, each call is journaled
// exactly once, both before attempt.exited, and verify passes.
func TestToolCallsJournaledOnceAcrossADaemonKill(t *testing.T) {
	home := newHome(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gateDir := t.TempDir()
	gate := filepath.Join(gateDir, "go")
	att := filepath.Join(home, "runs", "$JACKSTAY_RUN", "attempts", "work.1.1")
	spool := func(n int) string { return fmt.Sprintf(`%s=1 '%s' spool "%s" %d`, envTestMain, exe, att, n) }
	cmd := spool(1) + "; while [ ! -e '" + gate + "' ] && [ -d '" + gateDir + "' ]; do sleep 0.02; done; " + spool(2)
	b, _ := json.Marshal(cmd)
	repo := initRepo(t, `{"version": 1, "stages": [{"id": "work", "type": "command", "run": [`+string(b)+`], "timeout": "10m"}]}`)
	env, _, _ := testEnv(t, home, repo)

	r := cliRun(t, env, "run", "--detach", "Spool two calls")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	run := strings.Fields(r.out)[0]
	toolRecords := func() []journal.Record {
		v, err := loadRun(home, run)
		if err != nil {
			return nil
		}
		var out []journal.Record
		for _, rec := range v.Records {
			if rec.Type == engine.EventAttemptToolRequested {
				out = append(out, rec)
			}
		}
		return out
	}
	eventually(t, 30*time.Second, "the first tool call in the journal", func() bool { return len(toolRecords()) == 1 })

	// Kill the daemon; the `stopped` marker keeps the shim from starting
	// another one by itself.
	if err := os.WriteFile(filepath.Join(home, "stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held, info, _ := journal.ProbeLock(home)
	if !held || info.PID <= 1 || info.PID == os.Getpid() {
		t.Fatalf("no daemon process holds the lock: %v %+v", held, info)
	}
	if err := syscall.Kill(info.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the lock to be free", func() bool { held, _, _ := journal.ProbeLock(home); return !held })

	// The child spools the second call and ends while no daemon runs.
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	attDir := filepath.Join(home, "runs", run, "attempts", "work.1.1")
	eventually(t, 20*time.Second, "the attempt to end", func() bool {
		_, err := os.Stat(filepath.Join(attDir, "exit.json"))
		return err == nil
	})
	if len(toolRecords()) != 1 {
		t.Fatal("a tool call was journaled with no daemon running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if started, err := daemon.Ensure(ctx, exe, home); err != nil || !started {
		t.Fatalf("Ensure = %v, %v", started, err)
	}
	waitStatus(t, home, run, engine.StatusCompleted)

	v, err := loadRun(home, run)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []string
	exited, recovered := -1, false
	for i, rec := range v.Records {
		switch rec.Type {
		case engine.EventAttemptToolRequested:
			if exited >= 0 {
				t.Fatalf("tool_requested after attempt.exited: seq %d", rec.Seq)
			}
			var d engine.AttemptToolRequested
			if err := json.Unmarshal(rec.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Tool != "jackstay_note" || string(d.Args) != fmt.Sprintf(`{"text":"note %d"}`, d.OutSeq) || d.CallID != fmt.Sprintf("toolu_%d", d.OutSeq) {
				t.Fatalf("record %s", rec.Data)
			}
			if want := fmt.Sprintf("out:work.1.a1/%d", d.OutSeq); rec.Cause != want {
				t.Fatalf("cause %q, want %q", rec.Cause, want)
			}
			seqs = append(seqs, strconv.FormatUint(d.OutSeq, 10))
		case engine.EventAttemptExited:
			exited = i
		case engine.EventRunRecovered:
			recovered = true
		}
	}
	if strings.Join(seqs, ",") != "1,2" || exited < 0 || !recovered {
		t.Fatalf("tool calls %v, exited at %d, recovered %v", seqs, exited, recovered)
	}
	if r := cliRun(t, env, "verify"); r.code != 0 || !strings.Contains(r.out, run+" ok") {
		t.Fatalf("verify: %+v", r)
	}
}
