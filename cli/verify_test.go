package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/engine/enginetest"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/id"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/workflow"
)

// A clean run verifies, alone or with everything in the ledger.
func TestVerifyClean(t *testing.T) {
	f := newFixture(t, true)
	for _, args := range [][]string{{"verify", f.run}, {"verify"}} {
		r := cliRun(t, f.env, args...)
		if r.code != 0 || !strings.Contains(r.out, f.run+" ok") || strings.Contains(r.out, "missing") {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	r := cliRun(t, f.env, "verify", f.run)
	if !strings.Contains(r.out, "1 commit") {
		t.Fatalf("verify did not check the commit:\n%s", r.out)
	}
}

// One flipped byte in events.log is named by its seq.
func TestVerifyFlippedByte(t *testing.T) {
	f := newFixture(t, true)
	flipByte(t, f.home, f.run, 5)
	r := cliRun(t, f.env, "verify", f.run)
	if r.code != 1 || !strings.Contains(r.out, "seq 5") {
		t.Fatalf("%+v", r)
	}
}

// flipByte changes one byte inside the JSON of record seq of run's journal.
func flipByte(t *testing.T, home, run string, seq int) {
	t.Helper()
	p := filepath.Join(home, "runs", run, "events.log")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	line := lines[seq-1]
	i := strings.Index(line, `"type":"`) + len(`"type":"`)
	lines[seq-1] = line[:i] + "X" + line[i+1:]
	os.Chmod(p, 0o644)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "")), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A deleted blob is reported as missing, not as tampering: verify still
// passes. A blob whose bytes changed fails, naming the record that cites it.
func TestVerifyBlobs(t *testing.T) {
	f := newFixture(t, true)
	s := state(t, f.home, f.run)
	out := s.Attempts["build.1.a1"].Stdout
	os.Remove(blob.New(f.home).Path(out.SHA256))
	r := cliRun(t, f.env, "verify", f.run)
	if r.code != 0 || !strings.Contains(r.out, "missing") || !strings.Contains(r.out, out.SHA256) || strings.Contains(r.out, "FAIL") {
		t.Fatalf("%+v", r)
	}

	wf := blob.New(f.home).Path(s.Created.WorkflowBlob.SHA256)
	os.Chmod(wf, 0o644)
	if err := os.WriteFile(wf, []byte(`{"version": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r = cliRun(t, f.env, "verify", f.run)
	if r.code != 1 || !strings.Contains(r.out, "seq 1") || !strings.Contains(r.out, s.Created.WorkflowBlob.SHA256) {
		t.Fatalf("%+v", r)
	}
}

// Every blob a real run stores is cited by a field of blobFields or
// manifestFields: a changed byte in any of them fails verify, naming it.
func TestVerifyEveryBlobField(t *testing.T) {
	f := newFixture(t, true)
	var paths []string
	filepath.WalkDir(filepath.Join(f.home, "blobs", "sha256"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	})
	// The workflow, the environment, the build's output and its (empty)
	// stderr, the manifest and its patch.
	if len(paths) != 6 {
		t.Fatalf("%d blobs: %q", len(paths), paths)
	}
	for _, p := range paths {
		orig, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		bad := slices.Clone(orig)
		if len(bad) == 0 {
			bad = []byte("x") // an empty blob (a step that wrote no stderr)
		} else {
			bad[len(bad)-1] ^= 1
		}
		os.Chmod(p, 0o644)
		os.WriteFile(p, bad, 0o644)
		r := cliRun(t, f.env, "verify", f.run)
		if r.code != 1 || !strings.Contains(r.out, "FAIL") || !strings.Contains(r.out, filepath.Base(p)) {
			t.Errorf("blob %s changed: %+v", filepath.Base(p), r)
		}
		os.WriteFile(p, orig, 0o644)
	}
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 || !strings.Contains(r.out, "6 blobs") {
		t.Fatalf("restored: %+v", r)
	}
}

// engineRun is a run made with the real engine over a real data directory,
// with a pretend supervisor (commands exit 0 at once) and the real effects,
// except for commits when commit is set.
type engineRun struct {
	home, repo, run string
	dir             *journal.Dir
	eng             *engine.Engine
	sup             *enginetest.FakeSupervisor
}

type commitFunc func(run string, s engine.RunState, id string, spec engine.EffectSpec) string

type someEffects struct {
	real   engine.Effects
	commit commitFunc
}

func (x someEffects) Do(ctx context.Context, run string, s engine.RunState, id string, spec engine.EffectSpec) journal.Draft {
	if spec.Kind != engine.EffectCommit || x.commit == nil {
		return x.real.Do(ctx, run, s, id, spec)
	}
	sha := x.commit(run, s, id, spec)
	// Move the branch, as the real commit does: the approval's gate check
	// requires the branch tip to be the head the gate showed.
	cmd := exec.Command("git", "update-ref", "refs/heads/"+s.Created.Branch, sha)
	cmd.Dir = s.Created.Repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return journal.Draft{Type: engine.EventEffectFailed, Actor: journal.SystemActor,
			Data: engine.EffectFailed{Error: fmt.Sprintf("update-ref: %v: %s", err, out)}}
	}
	return journal.Draft{Type: engine.EventEffectSucceeded, Actor: journal.SystemActor,
		Data: engine.EffectSucceeded{Result: engine.EffectResult{SHA: sha}}}
}

// newEngineRun creates a run of wfBuildGate and waits for its gate.
func newEngineRun(t *testing.T, commit commitFunc) *engineRun {
	t.Helper()
	return newEngineRunEnv(t, commit, "")
}

// newEngineRunEnv is newEngineRun with the run.created env_digest given.
func newEngineRunEnv(t *testing.T, commit commitFunc, envDigest string) *engineRun {
	t.Helper()
	x := &engineRun{home: newHome(t), repo: initRepo(t, wfBuildGate)}
	x.open(t, commit)
	x.create(t, envDigest)
	eventually(t, 30*time.Second, "the gate", func() bool {
		s, _ := x.eng.State(x.run)
		return len(s.OpenGates()) == 1
	})
	return x
}

// create submits a run.create for wfBuildGate with the run.created
// env_digest given, and sets x.run. The engine must be open.
func (x *engineRun) create(t *testing.T, envDigest string) {
	t.Helper()
	blobs := blob.New(x.home)
	src := []byte(wfBuildGate)
	wf, err := workflow.Parse("wf", src)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobs.PutBytes(src, "application/json")
	if err != nil {
		t.Fatal(err)
	}
	cmdID := id.New("cmd")
	x.run, _ = engine.RunIDFor(cmdID)
	args, _ := json.Marshal(engine.RunCreated{
		Workflow: wf, WorkflowDigest: workflow.Digest(src), WorkflowBlob: ref,
		Repo: x.repo, BaseCommit: gitT(t, x.repo, "rev-parse", "HEAD"), Branch: "jackstay/test-" + x.run[len(x.run)-4:],
		Worktree: filepath.Join(x.home, "worktrees", x.run), Intent: "engine run", EnvDigest: envDigest,
	})
	reply, err := x.eng.Submit(context.Background(), engine.Command{ID: cmdID, Type: engine.CmdRunCreate, Args: args,
		Actor: journal.Actor{Kind: "human", Principal: "uid:1"}})
	if err != nil || !reply.OK {
		t.Fatalf("create: %+v %v", reply, err)
	}
}

// open opens the data directory and an engine over it.
func (x *engineRun) open(t *testing.T, commit commitFunc) {
	t.Helper()
	dir, err := journal.OpenDir(x.home, journal.DirOptions{Version: "test", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	x.dir = dir
	x.sup = enginetest.NewFakeSupervisor()
	blobs := blob.New(x.home)
	fx := someEffects{real: effects.New(effects.Options{Blobs: blobs, GitTemp: filepath.Join(t.TempDir(), "git"), Logf: t.Logf}), commit: commit}
	eng, err := engine.Open(context.Background(), engine.Options{
		Store: engine.NewDirStore(dir, x.home), Supervisor: x.sup, Effects: fx, Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	x.eng = eng
	t.Cleanup(x.close)
}

// close stops the engine and closes the data directory.
func (x *engineRun) close() {
	if x.eng != nil {
		x.eng.Close()
		x.sup.Close()
		x.dir.Close(true)
		x.eng = nil
	}
}

// A gate decided with a seen that is not the gate's digest is an illegal
// record: verify names it.
func TestVerifyWrongSeen(t *testing.T) {
	x := newEngineRun(t, nil)
	x.close()
	dir, err := journal.OpenDir(x.home, journal.DirOptions{Version: "test", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	f, ok := dir.Run(x.run)
	if !ok {
		t.Fatal("run not open")
	}
	recs, err := f.Append(f.Head().Seq, journal.Draft{
		Type: engine.EventGateDecided, Actor: journal.Actor{Kind: "human", Principal: "uid:1"}, Cause: "cmd:" + id.New("cmd"),
		Stage: "approve", Visit: 1, Data: engine.GateDecided{Gate: "approve.1", Choice: "approve", Seen: strings.Repeat("0", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir.Close(true)
	env, _, _ := testEnv(t, x.home, x.repo)
	r := cliRun(t, env, "verify", x.run)
	if r.code != 1 || !strings.Contains(r.out, fmt.Sprintf("seq %d", recs[0].Seq)) || !strings.Contains(r.out, "gate.decided") {
		t.Fatalf("%+v", r)
	}
}

// env_digest is bare lowercase hex, as every digest is: verify checks the
// blob it names, and fails the "sha256:"-prefixed form.
func TestVerifyEnvDigest(t *testing.T) {
	ref, err := blob.New(t.TempDir()).PutBytes([]byte(`{"A":"1"}`), "application/json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		digest string
		ok     bool
	}{
		{ref.SHA256, true},
		{"sha256:" + ref.SHA256, false},
	} {
		x := newEngineRunEnv(t, nil, tc.digest)
		if _, err := blob.New(x.home).PutBytes([]byte(`{"A":"1"}`), "application/json"); err != nil {
			t.Fatal(err)
		}
		x.close()
		env, _, _ := testEnv(t, x.home, x.repo)
		r := cliRun(t, env, "verify", x.run)
		if tc.ok && (r.code != 0 || !strings.Contains(r.out, x.run+" ok")) {
			t.Fatalf("%s: %+v", tc.digest, r)
		}
		if !tc.ok && (r.code != 1 || !strings.Contains(r.out, "env_digest is "+tc.digest+", not a SHA-256 digest")) {
			t.Fatalf("%s: %+v", tc.digest, r)
		}
	}
}

// A look-alike blob reference in data the schema does not define as one
// (here extra fields of a note, as an agent's free-form structured output
// could carry) is not checked: a wrong size or a bad env_digest there is
// not tampering.
func TestVerifyLookAlikeRefs(t *testing.T) {
	x := newEngineRun(t, nil)
	s, _ := x.eng.State(x.run)
	sha := s.Created.WorkflowBlob.SHA256
	x.close()
	dir, err := journal.OpenDir(x.home, journal.DirOptions{Version: "test", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	f, ok := dir.Run(x.run)
	if !ok {
		t.Fatal("run not open")
	}
	lookAlike := map[string]any{"sha256": sha, "size": 1}
	if _, err := f.Append(f.Head().Seq, journal.Draft{
		Type: engine.EventNoteAdded, Actor: journal.Actor{Kind: "system"}, Cause: "cmd:" + id.New("cmd"),
		Data: map[string]any{
			"text":       "a note",
			"structured": map[string]any{"ref": lookAlike, "manifest": lookAlike, "env_digest": "sha256:nothex"},
			"stdout":     lookAlike,
			"env_digest": "sha256:nothex",
		},
	}); err != nil {
		t.Fatal(err)
	}
	dir.Close(true)
	env, _, _ := testEnv(t, x.home, x.repo)
	if r := cliRun(t, env, "verify", x.run); r.code != 0 || !strings.Contains(r.out, x.run+" ok") {
		t.Fatalf("%+v", r)
	}
}

// A harness commit whose Jackstay-Journal trailer does not name its
// effect.requested record fails verify, which names the commit.
func TestVerifyCommitTrailer(t *testing.T) {
	var bad string
	x := newEngineRun(t, func(run string, s engine.RunState, eid string, spec engine.EffectSpec) string {
		in := spec.Params.InputCommit
		msg := "work\n\nJackstay-Run: " + run + "\nJackstay-Stage: build\nJackstay-Effect: " + eid +
			"\nJackstay-Journal: " + strings.Repeat("ab", 32) + "\n"
		repo := s.Created.Repo
		tree := gitT(t, repo, "rev-parse", in+"^{tree}")
		bad = commitTreeAs(t, repo, "jackstay", tree, in, msg)
		return bad
	})
	s, _ := x.eng.State(x.run)
	g := s.Gates["approve.1"]
	reply, err := x.eng.Submit(context.Background(), engine.Command{ID: id.New("cmd"), Type: engine.CmdGateDecide, Run: x.run,
		Args:  json.RawMessage(`{"gate":"approve.1","choice":"approve","seen":"` + g.Subject.Digest + `"}`),
		Actor: journal.Actor{Kind: "human", Principal: "uid:1"}})
	if err != nil || !reply.OK {
		t.Fatalf("approve: %+v %v", reply, err)
	}
	eventually(t, 10*time.Second, "completion", func() bool {
		s, _ := x.eng.State(x.run)
		return s.Status == engine.StatusCompleted
	})
	x.close()
	env, _, _ := testEnv(t, x.home, x.repo)
	r := cliRun(t, env, "verify", x.run)
	if r.code != 1 || !strings.Contains(r.out, bad) || !strings.Contains(r.out, "Jackstay-Journal") {
		t.Fatalf("%+v", r)
	}
	// Without the repository at hand the commit is not checked.
	os.RemoveAll(x.repo)
	r = cliRun(t, env, "verify", x.run)
	if r.code != 0 || !strings.Contains(r.out, "not checked") {
		t.Fatalf("%+v", r)
	}
}

// verify item 6 checks a harness commit as the commit reconcile does: the
// committer is jackstay, and the Run, Stage, Effect and Journal trailers
// name the run, the effect's stage, the effect and one of its requests.
func TestVerifyCommitIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, stage, committer, want string
	}{
		{"right", "build", "jackstay", ""},
		{"wrong stage", "ship", "jackstay", "Jackstay-Stage"},
		{"wrong committer", "build", "Mallory", "committer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var made string
			x := newEngineRun(t, func(run string, s engine.RunState, eid string, spec engine.EffectSpec) string {
				in := spec.Params.InputCommit
				hs := s.Effects[eid].RequestedHashes
				msg := "work\n\nJackstay-Run: " + run + "\nJackstay-Stage: " + tc.stage + "\nJackstay-Effect: " + eid +
					"\nJackstay-Journal: " + hs[len(hs)-1] + "\n"
				repo := s.Created.Repo
				tree := gitT(t, repo, "rev-parse", in+"^{tree}")
				made = commitTreeAs(t, repo, tc.committer, tree, in, msg)
				return made
			})
			s, _ := x.eng.State(x.run)
			g := s.Gates["approve.1"]
			reply, err := x.eng.Submit(context.Background(), engine.Command{ID: id.New("cmd"), Type: engine.CmdGateDecide, Run: x.run,
				Args:  json.RawMessage(`{"gate":"approve.1","choice":"approve","seen":"` + g.Subject.Digest + `"}`),
				Actor: journal.Actor{Kind: "human", Principal: "uid:1"}})
			if err != nil || !reply.OK {
				t.Fatalf("approve: %+v %v", reply, err)
			}
			eventually(t, 10*time.Second, "completion", func() bool {
				s, _ := x.eng.State(x.run)
				return s.Status == engine.StatusCompleted
			})
			x.close()
			env, _, _ := testEnv(t, x.home, x.repo)
			r := cliRun(t, env, "verify", x.run)
			if tc.want == "" {
				if r.code != 0 || !strings.Contains(r.out, x.run+" ok") {
					t.Fatalf("%+v", r)
				}
				return
			}
			if r.code != 1 || !strings.Contains(r.out, made) || !strings.Contains(r.out, tc.want) {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// commitTreeAs makes a commit of tree on parent with message msg, committed
// as committer, and returns its SHA. It is safe to call off the test's
// goroutine.
func commitTreeAs(t *testing.T, repo, committer, tree, parent, msg string) string {
	cmd := exec.Command("git", "commit-tree", tree, "-p", parent, "-m", msg)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_NAME="+committer, "GIT_COMMITTER_EMAIL=c@example.invalid")
	out, err := cmd.Output()
	if err != nil {
		t.Errorf("commit-tree: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// unknownRun makes a run whose journal has a hash-correct record of a type
// this version does not know (run.from_the_future) in the middle, as a
// later version might write. After it comes a gate.decided approving the
// gate if decide, or else a note, leaving the gate open. It returns the
// run, an Env for it and the unknown record's seq.
func unknownRun(t *testing.T, decide bool) (*engineRun, Env, uint64) {
	t.Helper()
	x := newEngineRun(t, nil)
	s, _ := x.eng.State(x.run)
	digest := s.Gates["approve.1"].Subject.Digest
	x.close()
	dir, err := journal.OpenDir(x.home, journal.DirOptions{Version: "test", NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	f, ok := dir.Run(x.run)
	if !ok {
		t.Fatal("run not open")
	}
	recs, err := f.Append(f.Head().Seq, journal.Draft{
		Type: "run.from_the_future", Actor: journal.SystemActor, Data: map[string]any{"x": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	next := journal.Draft{Type: engine.EventNoteAdded, Actor: journal.SystemActor, Data: engine.NoteAdded{Text: "after"}}
	if decide {
		next = journal.Draft{
			Type: engine.EventGateDecided, Actor: journal.Actor{Kind: "human", Principal: "uid:1"}, Cause: "cmd:" + id.New("cmd"),
			Stage: "approve", Visit: 1, Data: engine.GateDecided{Gate: "approve.1", Choice: "approve", Seen: digest},
		}
	}
	if _, err := f.Append(f.Head().Seq, next); err != nil {
		t.Fatal(err)
	}
	dir.Close(true)
	env, _, _ := testEnv(t, x.home, x.repo)
	return x, env, recs[0].Seq
}

// The readers skip an unknown record and fold on after it; verify notes
// it and exits 0, and log lists it.
func TestReadersSkipUnknownType(t *testing.T) {
	x, env, unknown := unknownRun(t, true)
	r := cliRun(t, env, "verify", x.run)
	if r.code != 0 || !strings.Contains(r.out, x.run+" ok") ||
		!strings.Contains(r.out, fmt.Sprintf("%s note unknown type run.from_the_future at seq %d, skipped", x.run, unknown)) {
		t.Fatalf("verify: %+v", r)
	}
	if r := cliRun(t, env, "log", x.run); r.code != 0 || !strings.Contains(r.out, "run.from_the_future") {
		t.Fatalf("log: %+v", r)
	}
}

// status notes a skipped record, in text and as "skipped" in --json, and
// folds past it (the gate after it is decided).
func TestStatusNotesSkippedRecord(t *testing.T) {
	x, env, unknown := unknownRun(t, true)
	note := fmt.Sprintf("unknown type run.from_the_future at seq %d, skipped", unknown)
	r := cliRun(t, env, "status", "--json", x.run)
	var got statusJSON
	decodeJSON(t, r.out, &got)
	if r.code != 0 || got.Error != "" || got.Status != "running" || len(got.OpenGates) != 0 ||
		len(got.Skipped) != 1 || got.Skipped[0] != (skippedJSON{Seq: unknown, Type: "run.from_the_future"}) {
		t.Fatalf("status --json: %+v", r)
	}
	if r := cliRun(t, env, "status", x.run); r.code != 0 || !strings.Contains(r.out, "note "+note) {
		t.Fatalf("status: %+v", r)
	}
	if r := cliRun(t, env, "status"); r.code != 0 || !strings.Contains(r.out, x.run+" note "+note) {
		t.Fatalf("status (all runs): %+v", r)
	}
	var list []statusJSON
	r = cliRun(t, env, "status", "--json")
	decodeJSON(t, r.out, &list)
	if r.code != 0 || len(list) != 1 || len(list[0].Skipped) != 1 {
		t.Fatalf("status --json (all runs): %+v", r)
	}
}

// show notes a skipped record, in text and as "skipped" in --json.
func TestShowNotesSkippedRecord(t *testing.T) {
	x, env, unknown := unknownRun(t, true)
	if r := cliRun(t, env, "show", x.run); r.code != 0 ||
		!strings.Contains(r.out, fmt.Sprintf("note unknown type run.from_the_future at seq %d, skipped", unknown)) {
		t.Fatalf("show: %+v", r)
	}
	r := cliRun(t, env, "show", "--json", x.run)
	var got showJSON
	decodeJSON(t, r.out, &got)
	if r.code != 0 || len(got.Skipped) != 1 || got.Skipped[0] != (skippedJSON{Seq: unknown, Type: "run.from_the_future"}) {
		t.Fatalf("show --json: %+v", r)
	}
}

// attach prints a skipped record in its place among the transitions, and
// goes on to the record after it.
func TestAttachNotesSkippedRecord(t *testing.T) {
	x, env, unknown := unknownRun(t, false)
	r := cliRun(t, env, "attach", x.run)
	note := fmt.Sprintf("note unknown type run.from_the_future at seq %d, skipped", unknown)
	if r.code != 0 || !strings.Contains(r.out, note) || !strings.Contains(r.out, "gate approve.1 open: jackstay approve approve.1") ||
		strings.Index(r.out, "gate approve.1 opened") > strings.Index(r.out, note) {
		t.Fatalf("attach: %+v", r)
	}
}

// verify walks the run's branch from its base: a commit there that claims
// the run (Jackstay-Run) but whose Jackstay-Journal trailer names no
// effect.requested record of the journal shows that the journal and the
// branch disagree, which is how a rewritten journal is caught once a commit
// it made has left the machine.
func TestVerifyBranchCommitNotInJournal(t *testing.T) {
	f := newFixture(t, true)
	branch := gitT(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/heads/jackstay/")
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 {
		t.Fatalf("verify before: %+v", r)
	}
	tip := gitT(t, f.repo, "rev-parse", branch)
	tree := gitT(t, f.repo, "rev-parse", tip+"^{tree}")
	msg := "rewritten\n\nJackstay-Run: " + f.run + "\nJackstay-Stage: build\nJackstay-Effect: build.1.commit\nJackstay-Journal: " + strings.Repeat("ab", 32) + "\n"
	forged := commitTreeAs(t, f.repo, "jackstay", tree, tip, msg)
	gitT(t, f.repo, "update-ref", branch, forged, tip)
	r := cliRun(t, f.env, "verify", f.run)
	if r.code != 1 || !strings.Contains(r.out, forged) || !strings.Contains(r.out, "not in the journal") {
		t.Fatalf("verify with a foreign commit on the branch: %+v", r)
	}
}

// --ref names another ref to hold against the journal, such as the pushed
// branch; a commit there that claims the run must be in the journal too.
func TestVerifyRef(t *testing.T) {
	f := newFixture(t, true)
	branch := gitT(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/heads/jackstay/")
	tip := gitT(t, f.repo, "rev-parse", branch)
	tree := gitT(t, f.repo, "rev-parse", tip+"^{tree}")
	msg := "pushed\n\nJackstay-Run: " + f.run + "\nJackstay-Journal: " + strings.Repeat("cd", 32) + "\n"
	pushed := commitTreeAs(t, f.repo, "jackstay", tree, tip, msg)
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/pushed", pushed)
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 {
		t.Fatalf("verify without --ref: %+v", r)
	}
	r := cliRun(t, f.env, "verify", "--ref", "origin/pushed", f.run)
	if r.code != 1 || !strings.Contains(r.out, pushed) {
		t.Fatalf("verify --ref origin/pushed: %+v", r)
	}
	if r := cliRun(t, f.env, "verify", "--ref", "origin/nope", f.run); r.code != 1 || !strings.Contains(r.out, "origin/nope") {
		t.Fatalf("verify --ref to a missing ref: %+v", r)
	}
}

// --repo names the repository to check commits in, instead of the path the
// journal records (which whoever rewrote the journal could have changed).
func TestVerifyRepo(t *testing.T) {
	f := newFixture(t, true)
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(f.repo, moved); err != nil {
		t.Fatal(err)
	}
	gitT(t, moved, "worktree", "repair")
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 || !strings.Contains(r.out, "not checked") {
		t.Fatalf("verify with the repository gone: %+v", r)
	}
	r := cliRun(t, f.env, "verify", "--repo", moved, f.run)
	if r.code != 0 || strings.Contains(r.out, "not checked") || !strings.Contains(r.out, "1 commit") {
		t.Fatalf("verify --repo: %+v", r)
	}
	if r := cliRun(t, f.env, "verify", "--repo", t.TempDir(), f.run); r.code != 1 {
		t.Fatalf("verify --repo with no repository there: %+v", r)
	}
}

// A run's branch counts as gone only when git says the ref does not exist
// (rev-parse --verify --quiet exits 1); any other failure is an error, not
// leave to skip the run's missing commits.
func TestBranchGoneOnlyOnExit1(t *testing.T) {
	repo := initRepo(t, wfBuildGate)
	_, err := gitRead(t.Context(), repo, "rev-parse", "--verify", "--quiet", "refs/heads/nope^{commit}")
	if gone, gerr := branchGone(err); !gone || gerr != nil {
		t.Fatalf("missing branch: gone=%v err=%v", gone, gerr)
	}
	_, err = gitRead(t.Context(), t.TempDir(), "rev-parse", "--verify", "--quiet", "refs/heads/main^{commit}")
	if gone, gerr := branchGone(err); gone || gerr == nil {
		t.Fatalf("outside a repository: gone=%v err=%v", gone, gerr)
	}
	if gone, gerr := branchGone(nil); gone || gerr != nil {
		t.Fatalf("present: gone=%v err=%v", gone, gerr)
	}
}

// wfAgentBlobs is a run with agent stages that stores what an agent run
// stores: the prompts and scripts, preambles, an artifact, a note, a
// command's failing output fed back to the agent (feedback), a resume
// prompt (a nudge after a stage that stopped without completing) and each
// attempt's output. It ends failed (the idle stage is nudged once, then
// fails), which verify checks like any other run.
const wfAgentBlobs = `{"version": 1,
  "env": {"pass": ["JACKSTAY_CLI_TEST_MAIN"]},
  "agents": {"bot": {"runner": "fake", "scripts": "fake"}},
  "stages": [
    {"id": "spec", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:spec", "produces": ["spec"]},
    {"id": "implement", "type": "agent", "agent": "bot", "access": "write", "prompt": "builtin:implement"},
    {"id": "verify", "type": "command", "run": ["test -f .passed || { touch .passed; echo not yet; exit 1; }"], "on_fail": "implement", "max_loops": 2},
    {"id": "idle", "type": "agent", "agent": "bot", "access": "read", "prompt": "builtin:review"}
]}`

var agentBlobScripts = map[string]string{
	"spec.json": `[
  {"tool": {"name": "jackstay_artifact_write", "args": {"name": "spec", "content": "the plan\n"}}},
  {"tool": {"name": "jackstay_note", "args": {"text": "remember this"}}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "wrote the spec"}}}
]`,
	"implement.json": `[
  {"write_file": {"path": "impl.txt", "content": "done\n"}},
  {"tool": {"name": "jackstay_complete", "args": {"status": "done", "summary": "implemented"}}}
]`,
	"idle.json": `[]`,
}

// Every blob an agent run stores is cited by a record verify checks: a
// changed byte in any of them fails verify, naming the blob. (The
// command-only run of TestVerifyEveryBlobField stores none of the agent
// stages' blobs.)
func TestVerifyEveryBlobOfAnAgentRun(t *testing.T) {
	f := &fixture{home: newHome(t), repo: initRepo(t, wfAgentBlobs)}
	if err := os.MkdirAll(filepath.Join(f.repo, ".jackstay", "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, s := range agentBlobScripts {
		if err := os.WriteFile(filepath.Join(f.repo, ".jackstay", "fake", name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, f.repo, "add", "-A")
	gitT(t, f.repo, "commit", "-q", "-m", "scripts")
	f.env, _, _ = testEnv(t, f.home, f.repo)
	environ := f.env.Environ
	f.env.Environ = func() []string { return append(environ(), envTestMain+"=1") }
	// Resumes after the first are not waited for.
	f.d = startDaemon(t, f.home, func(o *daemon.Options) {
		o.Retry = engine.RetryPolicy{Backoff: []time.Duration{10 * time.Millisecond}, LimitWait: 10 * time.Millisecond, LimitMax: 10 * time.Millisecond}
	})
	r := cliRun(t, f.env, "run", "--detach", "Build it")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	f.run = strings.Fields(r.out)[0]
	eventually(t, 60*time.Second, "the run to fail", func() bool {
		v, err := loadRun(f.home, f.run)
		return err == nil && v.State.Status == engine.StatusFailed
	})
	f.d.stop(t)
	journal := string(fileBytes(runPath(f.home, f.run)))
	for _, want := range []string{`"feedback":"`, `"resume_prompt":"`, `"preamble":"`, `"type":"artifact.recorded"`} {
		if !strings.Contains(journal, want) {
			t.Fatalf("the run stored no %s:\n%s", want, journal)
		}
	}
	var paths []string
	filepath.WalkDir(filepath.Join(f.home, "blobs", "sha256"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	})
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 {
		t.Fatalf("verify: %+v", r)
	}
	for _, p := range paths {
		orig, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		bad := slices.Clone(orig)
		if len(bad) == 0 {
			bad = []byte("x") // an empty blob (a step that wrote no stderr)
		} else {
			bad[len(bad)-1] ^= 1
		}
		os.Chmod(p, 0o644)
		os.WriteFile(p, bad, 0o644)
		r := cliRun(t, f.env, "verify", f.run)
		if r.code != 1 || !strings.Contains(r.out, "FAIL") || !strings.Contains(r.out, filepath.Base(p)) {
			t.Errorf("blob %s changed, but verify does not say so: %+v", filepath.Base(p), r)
		}
		os.WriteFile(p, orig, 0o644)
	}
	if r := cliRun(t, f.env, "verify", f.run); r.code != 0 || !strings.Contains(r.out, fmt.Sprintf("%d blobs", len(paths))) {
		t.Fatalf("restored (%d blobs): %+v", len(paths), r)
	}
}
