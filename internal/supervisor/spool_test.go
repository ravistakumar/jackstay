package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/mailbox"
	"github.com/ravistakumar/jackstay/mcp"
)

// checkTools checks that the ObsTool observations are out_seqs want, in
// order, each named for ref, and that nothing but exited follows the last.
func checkTools(t *testing.T, k *sink, want ...uint64) []engine.Observation {
	t.Helper()
	all := k.all()
	var got []uint64
	lastTool := -1
	for i, o := range all {
		if o.Kind == engine.ObsTool {
			if o.Ref != ref || o.Run != ref.Run {
				t.Fatalf("%+v names the wrong attempt", o)
			}
			got = append(got, o.OutSeq)
			lastTool = i
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tool observations %v, want %v (all: %v)", got, want, k.kinds())
	}
	if end := all[len(all)-1]; end.Kind != engine.ObsExited || lastTool > len(all)-2 {
		t.Fatalf("the end is not after the last tool observation: %v", k.kinds())
	}
	return k.tools()
}

// A child that spools three calls and exits: they are reported in order,
// with what the requests say, before the exit. A Reattach from OutSeq 2
// reports only the third.
func TestSpoolReportedInOrder(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	var k sink
	before := time.Now().UTC()
	err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(),
		spoolCmd(att, 1, "jackstay_note"), spoolCmd(att, 2, "jackstay_note"), spoolCmd(att, 3, "jackstay_artifact_write")), &k)
	if err != nil {
		t.Fatal(err)
	}
	obs := checkTools(t, &k, 1, 2, 3)
	for i, o := range obs {
		if o.Args == nil || string(o.Args) != fmt.Sprintf(`{"text":"note %d"}`, i+1) || o.ArgsBlob != nil ||
			o.CallID != fmt.Sprintf("toolu_%d", i+1) || o.At.Before(before.Add(-time.Second)) || o.Reason != "" {
			t.Fatalf("observation %d = %+v", i, o)
		}
	}
	if obs[0].Tool != "jackstay_note" || obs[2].Tool != "jackstay_artifact_write" {
		t.Fatalf("tools %q %q", obs[0].Tool, obs[2].Tool)
	}
	var k2 sink
	if err := s.Reattach(context.Background(), ref, engine.AttemptSpec{Kind: engine.AttemptKindCommand}, engine.Cursor{OutSeq: 2}, &k2); err != nil {
		t.Fatal(err)
	}
	checkTools(t, &k2, 3)
	// Nothing in out/ was removed or renamed.
	names, _ := filepath.Glob(filepath.Join(att, mcp.OutDir, "*.json"))
	if len(names) != 3 {
		t.Fatalf("out/ holds %v", names)
	}
}

// 1 and 3 are spooled: 1 is reported, and 3 waits for 2; once 2 appears,
// both follow, in order.
func TestSpoolGapWaits(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	gate := filepath.Join(t.TempDir(), "go")
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(),
			spoolCmd(att, 1, "jackstay_note"), spoolCmd(att, 3, "jackstay_note"), waitFile(gate)), &k)
	})
	k.waitTools(t, 1, 10*time.Second)
	waitFor(t, 10*time.Second, "out/3", func() bool {
		_, err := os.Stat(filepath.Join(att, mcp.OutDir, mcp.SpoolName(3)))
		return err == nil
	})
	time.Sleep(10 * s.opt.Poll)
	if got := k.tools(); len(got) != 1 {
		t.Fatalf("reported past the gap: %+v", got)
	}
	if err := publishCall(att, 2, "jackstay_note"); err != nil {
		t.Fatal(err)
	}
	k.waitTools(t, 3, 10*time.Second)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	checkTools(t, &k, 1, 2, 3)
}

// A file still being published (staged, or linked with its staged name
// still there) is not reported until the publish completes.
func TestSpoolStagedFileNotReportedEarly(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	gate := filepath.Join(t.TempDir(), "go")
	started := filepath.Join(t.TempDir(), "started")
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "touch "+started, waitFile(gate)), &k)
	})
	waitFor(t, 10*time.Second, "the child", func() bool { _, err := os.Stat(started); return err == nil })
	b, _ := json.Marshal(mcp.Request{V: mcp.SpoolVersion, Seq: 1, Tool: "jackstay_note", Args: json.RawMessage(`{"text":"x"}`)})
	stage := filepath.Join(att, mcp.OutDir, ".tmp")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, mcp.SpoolName(1)+".tmp-0123456789abcdef")
	if err := os.WriteFile(staged, b, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * s.opt.Poll)
	if got := k.tools(); len(got) != 0 {
		t.Fatalf("a staged file was reported: %+v", got)
	}
	if err := os.Link(staged, filepath.Join(att, mcp.OutDir, mcp.SpoolName(1))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * s.opt.Poll)
	if got := k.tools(); len(got) != 0 {
		t.Fatalf("a file with two links was reported: %+v", got)
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	k.waitTools(t, 1, 10*time.Second)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	checkTools(t, &k, 1)
}

// Files that are not valid requests are each reported once, with an empty
// tool and a reason, and the files after them are still reported.
func TestSpoolBadFilesReportedOnce(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	gate := filepath.Join(t.TempDir(), "go")
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(),
			spoolCmd(att, 1, "!bad"), spoolCmd(att, 2, "jackstay_note"), waitFile(gate)), &k)
	})
	k.waitTools(t, 2, 10*time.Second)
	out := filepath.Join(att, mcp.OutDir)
	put := func(n int64, r mcp.Request) {
		t.Helper()
		b, _ := json.Marshal(r)
		if err := mailbox.PublishFlat(out, mcp.SpoolName(n), b); err != nil {
			t.Fatal(err)
		}
	}
	put(3, mcp.Request{V: 1, Seq: 9, Tool: "jackstay_note", Args: json.RawMessage(`{}`)}) // seq is not its name
	if err := os.Symlink(filepath.Join(out, mcp.SpoolName(2)), filepath.Join(out, mcp.SpoolName(4))); err != nil {
		t.Fatal(err)
	}
	put(5, mcp.Request{V: 1, Seq: 5, Tool: "jackstay_note", Args: json.RawMessage(`[1]`)})           // args not an object
	put(6, mcp.Request{V: 2, Seq: 6, Tool: "jackstay_note", Args: json.RawMessage(`{}`)})            // unknown version
	put(7, mcp.Request{V: 1, Seq: 7, Tool: "jackstay_note", Args: json.RawMessage(`{"a": "<b>" }`)}) // good
	k.waitTools(t, 7, 10*time.Second)
	time.Sleep(10 * s.opt.Poll)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	obs := checkTools(t, &k, 1, 2, 3, 4, 5, 6, 7)
	for _, i := range []int{0, 2, 3, 4, 5} {
		if obs[i].Tool != "" || obs[i].Reason == "" || obs[i].Args != nil {
			t.Fatalf("bad file %d reported as %+v", obs[i].OutSeq, obs[i])
		}
	}
	if !strings.Contains(obs[2].Reason, "9") || !strings.Contains(obs[3].Reason, "symbolic link") {
		t.Fatalf("reasons %q, %q", obs[2].Reason, obs[3].Reason)
	}
	if obs[1].Tool != "jackstay_note" || obs[6].Tool != "jackstay_note" {
		t.Fatalf("good files reported as %+v and %+v", obs[1], obs[6])
	}
	// Arguments come in json.Marshal's fixed-point form.
	if want := "{\"a\":\"\\u003cb\\u003e\"}"; string(obs[6].Args) != want {
		t.Fatalf("args %s, want %s", obs[6].Args, want)
	}
}

// Arguments longer than engine.MaxInlineArgs are put in the blob store.
func TestSpoolLongArgsGoToABlob(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	// (An artifact write's content goes to a blob of its own: see
	// TestAgentAttemptRuns.)
	args, _ := json.Marshal(map[string]string{"text": strings.Repeat("<", engine.MaxInlineArgs/6+10)})
	b, _ := json.Marshal(mcp.Request{V: 1, Seq: 1, Tool: "jackstay_note", Args: args})
	if err := mailbox.PublishFlat(filepath.Join(att, mcp.OutDir), mcp.SpoolName(1), b); err != nil {
		t.Fatal(err)
	}
	var k sink
	if err := s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "true"), &k); err != nil {
		t.Fatal(err)
	}
	o := checkTools(t, &k, 1)[0]
	if o.Args != nil || o.ArgsBlob == nil || o.ArgsBlob.Size != int64(len(args)) || o.ArgsBlob.Type != "application/json" {
		t.Fatalf("observation %+v", o)
	}
	f, err := s.opt.Blobs.Open(o.ArgsBlob.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if string(got) != string(args) {
		t.Fatal("the blob does not hold the arguments")
	}
}

// AnswerTool writes the reply durably where the tool server reads it; the
// same answer again is success; a different one is an error and leaves the
// file as it was.
func TestAnswerTool(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	ctx := context.Background()
	if err := s.AnswerTool(ctx, ref, 1, json.RawMessage(`{"ok":true}`)); err == nil {
		t.Fatal("answered into an attempt directory that does not exist")
	}
	if _, err := os.Stat(att); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the attempt directory was created: %v", err)
	}
	if err := os.MkdirAll(att, 0o700); err != nil {
		t.Fatal(err)
	}
	answer := json.RawMessage(`{"ok":true,"result":{"answer":"yes"}}`)
	if err := s.AnswerTool(ctx, ref, 3, answer); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(att, mcp.InDir, mcp.SpoolName(3))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"v":1,"seq":3,"ok":true,"result":{"answer":"yes"}}` {
		t.Fatalf("in/3 = %s", b)
	}
	if err := s.AnswerTool(ctx, ref, 3, json.RawMessage(`{"result":{"answer":"yes"},"ok":true}`)); err != nil {
		t.Fatalf("the same answer again: %v", err)
	}
	if err := s.AnswerTool(ctx, ref, 3, json.RawMessage(`{"ok":true,"result":{"answer":"no"}}`)); err == nil {
		t.Fatal("a different answer was accepted")
	}
	if b2, _ := os.ReadFile(path); string(b2) != string(b) {
		t.Fatalf("in/3 changed to %s", b2)
	}
	for _, bad := range []string{``, `null`, `[]`, `{"ok":true,"result":`, `{"ok":false}`, `{"ok":true,"error":{"code":"x","message":"y"}}`} {
		if err := s.AnswerTool(ctx, ref, 4, json.RawMessage(bad)); err == nil {
			t.Errorf("answer %q was accepted", bad)
		}
	}
	if err := s.AnswerTool(ctx, ref, 0, answer); err == nil {
		t.Fatal("out_seq 0 was accepted")
	}
	refused := json.RawMessage(`{"ok":false,"error":{"code":"cancelled","message":"the run was cancelled"}}`)
	if err := s.AnswerTool(ctx, ref, 4, refused); err != nil {
		t.Fatal(err)
	}
}

// The two halves of the file contract: the tool server, waiting in
// jackstay_ask_human, gets the answer AnswerTool writes.
func TestAnswerToolReachesTheToolServer(t *testing.T) {
	s, home := newSupervisor(t)
	att := AttemptDir(home, ref)
	if err := os.MkdirAll(att, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mcp.WriteContext(att, mcp.Context{RunID: ref.Run, Stage: ref.Stage, Visit: 1, Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	served := make(chan error, 1)
	go func() {
		err := mcp.Serve(context.Background(), inR, outW, io.Discard, att)
		outW.Close()
		served <- err
	}()
	defer func() {
		inW.Close()
		select {
		case <-served:
		case <-time.After(20 * time.Second):
			t.Error("the tool server did not stop")
		}
	}()
	lines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"jackstay_ask_human","arguments":{"question":"Ship it?","wait_seconds":60}}}` + "\n"
	if _, err := io.WriteString(inW, call); err != nil {
		t.Fatal(err)
	}
	var k sink
	var spool spoolTail
	spool.dir, spool.next = filepath.Join(att, mcp.OutDir), 1
	waitFor(t, 20*time.Second, "the question in out/", func() bool {
		if err := s.drainSpool(ref, &spool, &k, false); err != nil {
			t.Fatal(err)
		}
		return len(k.tools()) == 1
	})
	q := k.tools()[0]
	if q.Tool != "jackstay_ask_human" || q.OutSeq != 1 {
		t.Fatalf("spooled %+v", q)
	}
	if err := s.AnswerTool(context.Background(), ref, q.OutSeq, json.RawMessage(`{"ok":true,"result":{"answer":"yes, ship it"}}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-lines:
		var r struct {
			Result struct {
				StructuredContent json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if got := string(r.Result.StructuredContent); got != `{"status":"answered","answer":"yes, ship it","question_id":"q-build.1.a1-1"}` {
			t.Fatalf("the tool server answered %s", line)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the tool server did not answer")
	}
}

// stageCall writes call n, as a tool server would, into out/.tmp with mode
// perm and modification time at, and returns its path.
func stageCall(t *testing.T, att string, n int64, perm os.FileMode, at time.Time) string {
	t.Helper()
	b, _ := json.Marshal(mcp.Request{V: mcp.SpoolVersion, Seq: n, Tool: "jackstay_note", Args: json.RawMessage(`{"text":"staged"}`)})
	stage := filepath.Join(att, mcp.OutDir, ".tmp")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(stage, mcp.SpoolName(n)+".tmp-00000000000000ab")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	return p
}

// outNames lists the published names in out/.
func outNames(t *testing.T, att string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(att, mcp.OutDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range names {
		names[i] = filepath.Base(names[i])
	}
	return names
}

// fastSweep makes the spool sweeper run every poll with a half-published
// age of a second.
func fastSweep(s *Supervisor) {
	s.sweepEvery, s.sweepAge = s.opt.Poll, time.Second
}

// A tool server that died between link and unlink leaves out/1 with two
// links. Once its staged name is older than the half-published age, the
// sweep completes the publish (appendix I), and 1 and the calls after it
// are reported in order; until then they wait. Nothing in out/ is deleted.
func TestSpoolSweepCompletesAStuckPublish(t *testing.T) {
	s, home := newSupervisor(t)
	fastSweep(s)
	att := AttemptDir(home, ref)
	gate := filepath.Join(t.TempDir(), "go")
	started := filepath.Join(t.TempDir(), "started")
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "touch "+started, waitFile(gate)), &k)
	})
	waitFor(t, 10*time.Second, "the child", func() bool { _, err := os.Stat(started); return err == nil })
	staged := stageCall(t, att, 1, 0o600, time.Now())
	if err := os.Link(staged, filepath.Join(att, mcp.OutDir, mcp.SpoolName(1))); err != nil {
		t.Fatal(err)
	}
	// A restarted tool server numbers on after the highest name.
	for _, n := range []int64{2, 3} {
		if err := publishCall(att, n, "jackstay_note"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * s.opt.Poll)
	if got := k.tools(); len(got) != 0 {
		t.Fatalf("reported before the staged name was old enough: %+v", got)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(staged, old, old); err != nil {
		t.Fatal(err)
	}
	k.waitTools(t, 3, 10*time.Second)
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the staged name is still there: %v", err)
	}
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	obs := checkTools(t, &k, 1, 2, 3)
	if obs[0].Tool != "jackstay_note" || string(obs[0].Args) != `{"text":"staged"}` {
		t.Fatalf("out/1 reported as %+v", obs[0])
	}
	if got := fmt.Sprint(outNames(t, att)); got != "[0000000001.json 0000000002.json 0000000003.json]" {
		t.Fatalf("out/ holds %s", got)
	}
}

// A staged file still mode 0200 was torn (its writer died before the
// fsync): the sweep discards it and its message is never reported; the
// gap it leaves waits as any gap does, and nothing in out/ is deleted.
func TestSpoolSweepDiscardsATornStage(t *testing.T) {
	s, home := newSupervisor(t)
	fastSweep(s)
	att := AttemptDir(home, ref)
	gate := filepath.Join(t.TempDir(), "go")
	started := filepath.Join(t.TempDir(), "started")
	var k sink
	done := result(func() error {
		return s.StartAttempt(context.Background(), ref, cmdSpec(t.TempDir(), "touch "+started, waitFile(gate)), &k)
	})
	waitFor(t, 10*time.Second, "the child", func() bool { _, err := os.Stat(started); return err == nil })
	torn := stageCall(t, att, 1, 0o200, time.Now().Add(-time.Minute))
	if err := publishCall(att, 2, "jackstay_note"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the torn file to be discarded", func() bool {
		_, err := os.Lstat(torn)
		return errors.Is(err, os.ErrNotExist)
	})
	time.Sleep(10 * s.opt.Poll)
	if got := k.tools(); len(got) != 0 {
		t.Fatalf("reported across the gap: %+v", got)
	}
	if got := fmt.Sprint(outNames(t, att)); got != "[0000000002.json]" {
		t.Fatalf("out/ holds %s", got)
	}
	// The gap is filled (as only a test can): 1 and 2 follow in order.
	if err := publishCall(att, 1, "jackstay_note"); err != nil {
		t.Fatal(err)
	}
	k.waitTools(t, 2, 10*time.Second)
	open(t, gate)
	if err := await(t, done, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	checkTools(t, &k, 1, 2)
	if got := fmt.Sprint(outNames(t, att)); got != "[0000000001.json 0000000002.json]" {
		t.Fatalf("out/ holds %s", got)
	}
}
