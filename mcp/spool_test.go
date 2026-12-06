package mcp

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/mailbox"
)

// Each state-changing call is one durable file in out/, numbered from 1 in
// order, in the appendix I shape; reads are not spooled.
func TestSpoolFiles(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.request(1, "tools/list", nil)
	c.ok("jackstay_context", nil, nil)
	if _, err := os.Stat(filepath.Join(att, OutDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("out/ after reads only: %v", err)
	}
	before := time.Now().UTC().Add(-time.Second)
	c.ok("jackstay_note", map[string]any{"text": "a <note> & more"}, nil)
	c.ok("jackstay_artifact_write", map[string]any{"name": "review", "content": "R"}, nil)
	c.ok("jackstay_artifact_read", map[string]any{"name": "review"}, nil)
	c.ok("jackstay_complete", map[string]any{"status": "failed", "summary": "no"}, nil)

	entries, err := os.ReadDir(filepath.Join(att, OutDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{".tmp", "0000000001.json", "0000000002.json", "0000000003.json"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("out/ = %v, want %v", names, want)
	}
	if staged, _ := os.ReadDir(filepath.Join(att, OutDir, ".tmp")); len(staged) != 0 {
		t.Fatalf("staged files left: %v", staged)
	}
	tools := []string{"jackstay_note", "jackstay_artifact_write", "jackstay_complete"}
	for i, name := range names[1:] {
		b, err := os.ReadFile(filepath.Join(att, OutDir, name))
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		json.Unmarshal(b, &raw)
		for _, k := range []string{"v", "seq", "tool", "at", "args"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("%s has no %q: %s", name, k, b)
			}
		}
		var r Request
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		if r.V != 1 || r.Seq != int64(i+1) || r.Tool != tools[i] || r.At.Before(before) || r.At.After(time.Now()) || r.Deadline != nil || r.CallID != "" {
			t.Errorf("%s = %s", name, b)
		}
		// Args are in json.Marshal's fixed-point form.
		again, _ := json.Marshal(r.Args)
		if string(again) != string(r.Args) {
			t.Errorf("%s args %s are not in json.Marshal form", name, r.Args)
		}
		fi, _ := os.Stat(filepath.Join(att, OutDir, name))
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", name, fi.Mode())
		}
	}
}

// A second server on the same attempt continues the numbering.
func TestSpoolContinues(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	c.ok("jackstay_note", map[string]any{"text": "one"}, nil)
	c.ok("jackstay_note", map[string]any{"text": "two"}, nil)
	c.close()
	c2 := startServer(t, att)
	var n struct{ ID string }
	c2.ok("jackstay_note", map[string]any{"text": "three"}, &n)
	if n.ID != "note-3" {
		t.Fatalf("id %q", n.ID)
	}
	// Two servers at once never take the same number.
	c3 := startServer(t, att)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 10 {
			c3.ok("jackstay_note", map[string]any{"text": "c3"}, nil)
		}
	}()
	for range 10 {
		c2.ok("jackstay_note", map[string]any{"text": "c2"}, nil)
	}
	<-done
	reqs := spooled(t, att)
	if len(reqs) != 23 {
		t.Fatalf("%d spooled, want 23", len(reqs))
	}
	for i, r := range reqs {
		if r.Seq != int64(i+1) {
			t.Fatalf("request %d has seq %d", i, r.Seq)
		}
	}
}

// Claude Code's tool-use ID is recorded as call_id.
func TestSpoolCallID(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c := startServer(t, att)
	r := c.request(1, "tools/call", map[string]any{
		"name": "jackstay_note", "arguments": map[string]any{"text": "x"},
		"_meta": map[string]any{"claudecode/toolUseId": "toolu_014H8f", "progressToken": 2},
	})
	if cr := decodeCall(t, r); cr.IsError {
		t.Fatal(cr.text())
	}
	if got := spooled(t, att)[0].CallID; got != "toolu_014H8f" {
		t.Fatalf("call_id %q", got)
	}
}

// When out/ cannot be written, a spooled call fails at once with the
// reason, and nothing is half written.
func TestSpoolUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	ctx := testContext()
	// An earlier visit wrote the review, so the completion's only problem
	// is the spool (the artifact write below fails too).
	ctx.Artifacts = []Artifact{{Name: "review", SHA256: "ab", Bytes: 2}}
	att := newAttempt(t, &ctx)
	out := filepath.Join(att, OutDir)
	if err := os.Mkdir(out, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(out, 0o700) })
	c := startServer(t, att)
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"jackstay_note", map[string]any{"text": "x"}},
		{"jackstay_artifact_write", map[string]any{"name": "review", "content": "x"}},
		{"jackstay_ask_human", map[string]any{"question": "x?", "wait_seconds": 600}},
		{"jackstay_complete", map[string]any{"status": "done", "summary": "x", "result": map[string]any{"verdict": "approve"}}},
	} {
		start := time.Now()
		c.refused(call.tool, call.args, "the call could not be recorded", "permission denied")
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%s took %v to fail", call.tool, d)
		}
	}
	// The completion was not taken: once out/ is writable it goes through.
	os.Chmod(out, 0o700)
	c.ok("jackstay_complete", map[string]any{"status": "done", "summary": "x", "result": map[string]any{"verdict": "approve"}}, nil)
}

func TestWriteReply(t *testing.T) {
	att := newAttempt(t, nil)
	r := Reply{Seq: 3, OK: true, Result: json.RawMessage(`{"answer":"a"}`)}
	if err := WriteReply(att, r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(att, InDir, "0000000003.json"))
	if err != nil || string(b) != `{"v":1,"seq":3,"ok":true,"result":{"answer":"a"}}` {
		t.Fatalf("%s, %v", b, err)
	}
	if err := WriteReply(att, r); !errors.Is(err, mailbox.ErrExists) {
		t.Fatalf("second reply: %v", err)
	}
	if err := WriteReply(att, Reply{Seq: 0}); err == nil {
		t.Fatal("seq 0 accepted")
	}
	if err := WriteReply(att, Reply{Seq: 4, Error: &ReplyError{Code: "c", Message: "m"}}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readReply(att, 4)
	if err != nil || !ok || got.OK || got.Error.Message != "m" {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
}

func TestSpoolName(t *testing.T) {
	if got := SpoolName(7); got != "0000000007.json" {
		t.Fatal(got)
	}
	for name, want := range map[string]int64{"0000000007.json": 7, "0000000000.json": 0, "000000007.json": 0, "00000000a7.json": 0, "0000000007.jsonx": 0, ".tmp": 0} {
		if n, ok := parseSpoolName(name); n != want || ok != (want > 0) {
			t.Errorf("parseSpoolName(%q) = %d, %v", name, n, ok)
		}
	}
}

func TestContextFile(t *testing.T) {
	att := newAttempt(t, nil)
	if _, err := ReadContext(att); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	c := testContext()
	c.V = 9 // WriteContext sets it
	if err := WriteContext(att, c); err != nil {
		t.Fatal(err)
	}
	got, err := ReadContext(att)
	c.V = 1
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, c)
	}
	b, _ := os.ReadFile(filepath.Join(att, ContextFile))
	for _, k := range []string{`"v":1`, `"run_id"`, `"visit":2`, `"attempt":1`, `"produces"`, `"feedback"`, `"result_schema"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("context.json lacks %s: %s", k, b)
		}
	}
	os.WriteFile(filepath.Join(att, ContextFile), []byte(`{"v":2}`), 0o600)
	if _, err := ReadContext(att); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("v2: %v", err)
	}
	os.Remove(filepath.Join(att, ContextFile))
	os.Symlink(filepath.Join(t.TempDir(), "x"), filepath.Join(att, ContextFile))
	if _, err := ReadContext(att); err == nil {
		t.Fatal("read through a symlink")
	}
}

// Two clients may call from two goroutines at once (the test helper's
// request IDs included).
func TestConcurrentClients(t *testing.T) {
	ctx := testContext()
	att := newAttempt(t, &ctx)
	c1, c2 := startServer(t, att), startServer(t, att)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			c1.ok("jackstay_context", nil, nil)
		}
	}()
	for range 20 {
		c2.ok("jackstay_context", nil, nil)
	}
	<-done
}

// A stuck holder of out.lock does not hang a spooled call: after
// spoolLockWait it fails, naming the lock, and spools nothing.
func TestSpoolLockTimeout(t *testing.T) {
	old := spoolLockWait
	spoolLockWait = time.Second
	t.Cleanup(func() { spoolLockWait = old })
	ctx := testContext()
	att := newAttempt(t, &ctx)
	f, err := os.OpenFile(filepath.Join(att, OutLockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	c := startServer(t, att)
	type result struct {
		r callResult
		d time.Duration
	}
	got := make(chan result, 1)
	go func() {
		start := time.Now()
		c.sendRequest(1, "tools/call", map[string]any{"name": "jackstay_note", "arguments": map[string]any{"text": "x"}})
		select {
		case r := <-c.resps:
			var cr callResult
			json.Unmarshal(r.Result, &cr)
			got <- result{cr, time.Since(start)}
		case <-time.After(spoolLockWait + 10*time.Second):
			got <- result{d: -1}
		}
	}()
	r := <-got
	if r.d < 0 {
		t.Fatalf("the call did not return within %v", spoolLockWait+10*time.Second)
	}
	if !r.r.IsError || !strings.Contains(r.r.text(), "out.lock") || r.d < spoolLockWait {
		t.Fatalf("after %v: %+v", r.d, r.r)
	}
	if n := len(spooled(t, att)); n != 0 {
		t.Fatalf("%d spooled", n)
	}
	// Once the lock is free, calls go through.
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	c.ok("jackstay_note", map[string]any{"text": "x"}, nil)
}
