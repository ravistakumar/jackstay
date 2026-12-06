package mailbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/internal/failpoint"
	"github.com/ravistakumar/jackstay/internal/id"
)

// put places a file in dir/new the way a stranger with no regard for the
// protocol would, for the states Publish never makes.
func put(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "new"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "new", name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestListSortsAndSkips(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if names, err := q.List(); err != nil || len(names) != 0 {
		t.Fatalf("List of a queue that was never written = %v, %v; want empty", names, err)
	}
	for _, n := range []string{"c.json", "a.json", "b.json"} {
		if err := Publish(dir, n, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	put(t, dir, ".hidden", []byte("x"))
	put(t, dir, "d.json.tmp-0123", []byte("x"))
	// A link, a directory and a bad name are listed: Read refuses them, and
	// a reader that cannot see them could not quarantine them.
	if err := os.Symlink("a.json", filepath.Join(dir, "new", "link.json")); err != nil {
		t.Fatal(err)
	}
	names, err := q.List()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.json", "b.json", "c.json", "link.json"}; !slices.Equal(names, want) {
		t.Fatalf("List = %v, want %v", names, want)
	}
}

func TestReadReturnsDataAndOwner(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "m.json", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	m, err := q.Read("m.json")
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "m.json" || string(m.Data) != "payload" || m.Path != filepath.Join(dir, "new", "m.json") {
		t.Fatalf("Read = %+v", m)
	}
	if m.UID != uint32(os.Getuid()) {
		t.Fatalf("UID = %d, want the owner, %d", m.UID, os.Getuid())
	}
}

func TestReadMissing(t *testing.T) {
	q := Queue{Dir: t.TempDir()}
	if _, err := q.Read("nope.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Read of a missing file = %v, want fs.ErrNotExist", err)
	}
}

func TestReadRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "new", "x.json")); err != nil {
		t.Fatal(err)
	}
	m, err := q.Read("x.json")
	if err == nil || !errors.Is(err, ErrNotRegular) {
		t.Fatalf("Read through a symlink = %q, %v; want ErrNotRegular", m.Data, err)
	}
	if len(m.Data) != 0 {
		t.Fatalf("Read returned data %q through a symlink", m.Data)
	}
}

func TestReadRefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := os.MkdirAll(filepath.Join(dir, "new", "d.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Read("d.json"); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("Read of a directory = %v, want ErrNotRegular", err)
	}
}

// Opening a FIFO for reading blocks until someone opens the other end; Read
// must not hang on one.
func TestReadRefusesFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := os.MkdirAll(filepath.Join(dir, "new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "new", "pipe.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := q.Read("pipe.json")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) {
			t.Fatalf("Read of a FIFO = %v, want ErrNotRegular", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Read of a FIFO blocked")
	}
}

func TestReadTwoLinksIsNotReady(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "m.json", []byte("x")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "tmp", "m.json.tmp-aa")
	if err := os.Link(filepath.Join(dir, "new", "m.json"), other); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Read("m.json"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Read with two links = %v, want ErrNotReady", err)
	}
	os.Remove(other)
	if _, err := q.Read("m.json"); err != nil {
		t.Fatalf("Read once the second link is gone: %v", err)
	}
}

func TestReadSizeCap(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	put(t, dir, "ok.json", bytes.Repeat([]byte("a"), MaxMessageSize))
	put(t, dir, "big.json", bytes.Repeat([]byte("a"), MaxMessageSize+1))
	if m, err := q.Read("ok.json"); err != nil || len(m.Data) != MaxMessageSize {
		t.Fatalf("Read of exactly the cap: %d bytes, %v", len(m.Data), err)
	}
	m, err := q.Read("big.json")
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Read of cap+1 = %v, want ErrTooLarge", err)
	}
	if len(m.Data) != 0 {
		t.Fatalf("Read returned %d bytes of an oversize message", len(m.Data))
	}
}

func TestReadBadNames(t *testing.T) {
	q := Queue{Dir: t.TempDir()}
	for _, name := range []string{"", ".", "..", "../x", "a/b"} {
		if _, err := q.Read(name); !errors.Is(err, ErrBadName) {
			t.Errorf("Read(%q) = %v, want ErrBadName", name, err)
		}
		if err := q.Remove(name); !errors.Is(err, ErrBadName) {
			t.Errorf("Remove(%q) = %v, want ErrBadName", name, err)
		}
		if err := q.Quarantine(name, "r"); !errors.Is(err, ErrBadName) {
			t.Errorf("Quarantine(%q) = %v, want ErrBadName", name, err)
		}
	}
	if _, err := (Queue{}).List(); err == nil {
		t.Error("List of a Queue with no Dir succeeded")
	}
}

func TestRemove(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "m.json", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := q.Remove("m.json"); err != nil {
		t.Fatal(err)
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("List after Remove = %v", names)
	}
	if err := q.Remove("m.json"); err != nil {
		t.Fatalf("Remove of a missing message = %v, want nil", err)
	}
	// A queue that never existed is as good as an empty one.
	if err := (Queue{Dir: filepath.Join(dir, "never")}).Remove("m.json"); err != nil {
		t.Fatalf("Remove in a missing queue = %v, want nil", err)
	}
}

func TestRemoveSyncsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "m.json", []byte("x")); err != nil {
		t.Fatal(err)
	}
	var synced []string
	old := syncFn
	t.Cleanup(func() { syncFn = old })
	syncFn = func(f *os.File) error {
		_, err := os.Lstat(filepath.Join(dir, "new", "m.json"))
		synced = append(synced, filepath.Base(f.Name())+" gone="+map[bool]string{true: "yes", false: "no"}[errors.Is(err, fs.ErrNotExist)])
		return nil
	}
	if err := q.Remove("m.json"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(synced, ",") != "new gone=yes" {
		t.Fatalf("syncs = %v, want new/ synced after the unlink", synced)
	}
}

func TestQuarantine(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "cmd_1.json", []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	if err := q.Quarantine("cmd_1.json", "invalid JSON: unexpected end"); err != nil {
		t.Fatal(err)
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("new/ still lists %v", names)
	}
	got, err := os.ReadFile(filepath.Join(dir, "bad", "cmd_1.json"))
	if err != nil || string(got) != "{not json" {
		t.Fatalf("bad/cmd_1.json = %q, %v: the message must be kept", got, err)
	}
	why, err := os.ReadFile(filepath.Join(dir, "bad", "cmd_1.json.reason"))
	if err != nil || !strings.Contains(string(why), "invalid JSON: unexpected end") {
		t.Fatalf("bad/cmd_1.json.reason = %q, %v", why, err)
	}

	// The same name again (a redelivery that is also bad) does not overwrite
	// what is already in bad/.
	if err := Publish(dir, "cmd_1.json", []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := q.Quarantine("cmd_1.json", "again"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "bad", "cmd_1.json")); string(got) != "{not json" {
		t.Fatalf("the first quarantined message was overwritten: %q", got)
	}
	bad := entries(t, filepath.Join(dir, "bad"))
	if len(bad) != 4 {
		t.Fatalf("bad/ holds %v, want two messages and their reasons", bad)
	}
}

func TestQuarantineSymlinkDirectoryAndOversize(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	put(t, dir, "big.json", bytes.Repeat([]byte("a"), MaxMessageSize+1))
	if err := os.Symlink("/nonexistent", filepath.Join(dir, "new", "link.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "new", "dir.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"big.json", "link.json", "dir.json"} {
		if err := q.Quarantine(n, "refused"); err != nil {
			t.Fatalf("Quarantine(%s): %v", n, err)
		}
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("new/ still lists %v", names)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "bad", "link.json")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("the symlink itself should be in bad/ (not its target): %v, %v", fi, err)
	}
}

func TestQuarantineMissing(t *testing.T) {
	q := Queue{Dir: t.TempDir()}
	if err := q.Quarantine("nope.json", "r"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Quarantine of a missing message = %v, want fs.ErrNotExist", err)
	}
	if got := entries(t, filepath.Join(q.Dir, "bad")); len(got) != 0 {
		t.Fatalf("bad/ holds %v after quarantining nothing", got)
	}
}

// stage puts a file in dir/tmp the way Publish does before link(): committed
// is the state after the fsync, !committed a write that did not finish.
func stage(t *testing.T, dir, name string, data []byte, committed bool) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "tmp", name+".tmp-0123456789abcdef")
	mode := os.FileMode(0o200)
	if committed {
		mode = 0o600
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Chmod(mode); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestSweepCompletesAPublishThatNeverLinked(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	stage(t, dir, "cmd_1.json", []byte("whole"), true)
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	m, err := q.Read("cmd_1.json")
	if err != nil || string(m.Data) != "whole" {
		t.Fatalf("Read after Sweep = %q, %v", m.Data, err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("tmp/ holds %v", left)
	}
}

func TestSweepRemovesTheLeftoverLink(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "cmd_1.json", []byte("whole")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "new", "cmd_1.json"), filepath.Join(dir, "tmp", "cmd_1.json.tmp-0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Read("cmd_1.json"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Read = %v, want ErrNotReady", err)
	}
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	if m, err := q.Read("cmd_1.json"); err != nil || string(m.Data) != "whole" {
		t.Fatalf("Read after Sweep = %q, %v", m.Data, err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("tmp/ holds %v", left)
	}
}

// If new/ already holds that name as a different file (a duplicate whose
// writer died before it could clean up), the sweeper drops the tmp copy and
// never overwrites.
func TestSweepNeverOverwrites(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := Publish(dir, "cmd_1.json", []byte("first")); err != nil {
		t.Fatal(err)
	}
	stage(t, dir, "cmd_1.json", []byte("second"), true)
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	if m, _ := q.Read("cmd_1.json"); string(m.Data) != "first" {
		t.Fatalf("new/cmd_1.json = %q: the sweeper overwrote a published message", m.Data)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("tmp/ holds %v", left)
	}
}

// A writer that died while writing leaves a short file. It was never
// acknowledged to anyone, and publishing it would show a reader half a
// message, so the sweeper discards it.
func TestSweepDiscardsAnUnfinishedWrite(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	stage(t, dir, "cmd_1.json", []byte(`{"v":1,"id":"cm`), false)
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("a torn write was published: %v", names)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("tmp/ holds %v", left)
	}
}

func TestSweepHonoursAge(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	fresh := stage(t, dir, "fresh.json", []byte("a"), true)
	old := stage(t, dir, "old.json", []byte("b"), true)
	back := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(old, back, back); err != nil {
		t.Fatal(err)
	}
	if err := q.Sweep(time.Minute); err != nil {
		t.Fatal(err)
	}
	names, _ := q.List()
	if !slices.Equal(names, []string{"old.json"}) {
		t.Fatalf("after Sweep(1m) new/ holds %v, want only old.json", names)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatalf("a fresh tmp file (a live Publish) was touched: %v", err)
	}
}

func TestSweepIgnoresWhatIsNotItsOwn(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	if err := os.MkdirAll(filepath.Join(dir, "tmp", "sub.tmp-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "tmp", "README")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	if got := entries(t, filepath.Join(dir, "tmp")); !slices.Equal(got, []string{"README", "sub.tmp-1"}) {
		t.Fatalf("tmp/ holds %v: Sweep touched entries it did not create", got)
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("new/ holds %v", names)
	}
	// And a queue with no tmp/ at all is fine.
	if err := (Queue{Dir: filepath.Join(dir, "none")}).Sweep(0); err != nil {
		t.Fatal(err)
	}
}

func TestSweepFlat(t *testing.T) {
	noSync(t)
	dir := filepath.Join(t.TempDir(), "in")
	if err := PublishFlat(dir, "000001.json", []byte("one")); err != nil {
		t.Fatal(err)
	}
	// Interrupted before link: only the staged copy exists.
	staged := filepath.Join(dir, ".tmp", "000002.json.tmp-0123456789abcdef")
	if err := os.WriteFile(staged, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Interrupted after link.
	if err := PublishFlat(dir, "000003.json", []byte("three")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "000003.json"), filepath.Join(dir, ".tmp", "000003.json.tmp-0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	if err := SweepFlat(dir, 0); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"000001.json": "one", "000002.json": "two", "000003.json": "three"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
		if n := nlink(t, filepath.Join(dir, name)); n != 1 {
			t.Errorf("%s has %d links", name, n)
		}
	}
	if left := entries(t, filepath.Join(dir, ".tmp")); len(left) != 0 {
		t.Fatalf(".tmp/ holds %v", left)
	}
}

// ---- commands and replies

func TestNewCommand(t *testing.T) {
	before := time.Now().UTC()
	c, err := NewCommand("gate.decide", "run_01abc", map[string]string{"gate": "approve-spec.1", "choice": "approve"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if c.V != 1 || c.Type != "gate.decide" || c.Run != "run_01abc" || c.Via != "cli" {
		t.Fatalf("command = %+v", c)
	}
	if !strings.HasPrefix(c.ID, "cmd_") || len(c.ID) != len("cmd_")+26 {
		t.Fatalf("ID = %q, want a cmd_ ULID", c.ID)
	}
	if c.At.Location() != time.UTC || c.At.Before(before) || time.Since(c.At) > time.Minute {
		t.Fatalf("At = %v, want now in UTC", c.At)
	}
	if !c.NotAfter.Equal(c.At.Add(time.Hour)) {
		t.Fatalf("NotAfter = %v, want At+1h (%v)", c.NotAfter, c.At.Add(time.Hour))
	}
	if string(c.Args) != `{"choice":"approve","gate":"approve-spec.1"}` {
		t.Fatalf("Args = %s", c.Args)
	}
}

func TestNewCommandArgsAndErrors(t *testing.T) {
	for _, args := range []any{nil, (*struct{})(nil), json.RawMessage(nil)} {
		c, err := NewCommand("daemon.stop", "", args, time.Minute)
		if err != nil || string(c.Args) != `{}` {
			t.Errorf("NewCommand(args=%#v): Args = %s, %v; want {}", args, c.Args, err)
		}
	}
	if _, err := NewCommand("x", "", func() {}, time.Minute); err == nil {
		t.Error("NewCommand with args that cannot be marshaled succeeded")
	}
	if _, err := NewCommand("", "", nil, time.Minute); err == nil {
		t.Error("NewCommand with no type succeeded")
	}
	// A negative ttl is an already expired command, which is how tests of
	// expiry get one.
	c, err := NewCommand("run.cancel", "r", nil, -time.Hour)
	if err != nil || !c.NotAfter.Before(c.At) {
		t.Fatalf("NewCommand(ttl<0) = %+v, %v", c, err)
	}
}

func TestSendPublishesIntoTheInbox(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	c, err := NewCommand("run.cancel", "run_01abc", map[string]string{"reason": "user"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := Send(home, c); err != nil {
		t.Fatal(err)
	}
	q := Inbox(home)
	if q.Dir != filepath.Join(home, "inbox") {
		t.Fatalf("Inbox dir = %s", q.Dir)
	}
	names, err := q.List()
	if err != nil || !slices.Equal(names, []string{c.ID + ".json"}) {
		t.Fatalf("inbox = %v, %v", names, err)
	}
	m, err := q.Read(names[0])
	if err != nil {
		t.Fatal(err)
	}
	if m.UID != uint32(os.Getuid()) {
		t.Fatalf("UID = %d", m.UID)
	}
	var got Command
	if err := json.Unmarshal(m.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != c.ID || got.Type != c.Type || got.Run != c.Run || got.V != 1 || got.Via != "cli" ||
		!got.At.Equal(c.At) || !got.NotAfter.Equal(c.NotAfter) || string(got.Args) != string(c.Args) {
		t.Fatalf("decoded %+v, sent %+v", got, c)
	}
	// The wire shape is the one appendix I shows.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(m.Data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"v", "id", "type", "at", "not_after", "via", "run", "args"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("command JSON has no %q: %s", k, m.Data)
		}
	}
	// Sending the same command again must not replace it.
	if err := Send(home, c); !errors.Is(err, ErrExists) {
		t.Fatalf("second Send = %v, want ErrExists", err)
	}
}

func TestSendOmitsEmptyRunAndFillsDefaults(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	c := Command{ID: "cmd_manual", Type: "daemon.stop"}
	if err := Send(home, c); err != nil {
		t.Fatal(err)
	}
	m, err := Inbox(home).Read("cmd_manual.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(m.Data), `"run"`) || !strings.Contains(string(m.Data), `"v":1`) || !strings.Contains(string(m.Data), `"args":{}`) {
		t.Fatalf("command JSON = %s", m.Data)
	}
}

func TestSendRefusesBadCommands(t *testing.T) {
	home := t.TempDir()
	if err := Send(home, Command{Type: "x"}); err == nil {
		t.Error("Send of a command with no ID succeeded")
	}
	if err := Send(home, Command{ID: "../x", Type: "x"}); !errors.Is(err, ErrBadName) {
		t.Errorf("Send with ID ../x = %v, want ErrBadName", err)
	}
	huge, _ := json.Marshal(strings.Repeat("a", MaxMessageSize))
	if err := Send(home, Command{ID: "cmd_huge", Type: "x", Args: huge}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Send of a command over the cap = %v, want ErrTooLarge", err)
	}
	if got := entries(t, filepath.Join(home, "inbox", "new")); len(got) != 0 {
		t.Errorf("refused commands reached the inbox: %v", got)
	}
}

// ULIDs put the time first, so a directory listing is the order commands were
// made in.
func TestCommandNamesSortInCreationOrder(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	var want []string
	for range 60 {
		c, err := NewCommand("run.cancel", "r", nil, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := Send(home, c); err != nil {
			t.Fatal(err)
		}
		want = append(want, c.ID+".json")
	}
	got, err := Inbox(home).List()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("List order differs from creation order:\n got %v\nwant %v", got, want)
	}
}

func TestSendThenWaitReplyRoundTrip(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	c, err := NewCommand("gate.decide", "run_01abc", map[string]string{"choice": "approve"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := Send(home, c); err != nil {
		t.Fatal(err)
	}

	// The "daemon": takes the command from the inbox, answers it, removes it.
	daemon := make(chan struct{})
	defer func() { <-daemon }()
	go func() {
		defer close(daemon)
		q := Inbox(home)
		for range 400 {
			names, _ := q.List()
			for _, n := range names {
				m, err := q.Read(n)
				if err != nil {
					continue
				}
				var cmd Command
				if err := json.Unmarshal(m.Data, &cmd); err != nil {
					t.Errorf("daemon: %v", err)
					return
				}
				if err := WriteReply(home, Reply{ID: cmd.ID, OK: true, Result: json.RawMessage(`{"decided":true}`)}); err != nil {
					t.Errorf("daemon: WriteReply: %v", err)
				}
				q.Remove(n)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := WaitReply(ctx, home, c.ID, 5*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.V != 1 || r.ID != c.ID || !r.OK || string(r.Result) != `{"decided":true}` || r.Error != nil {
		t.Fatalf("reply = %+v", r)
	}
}

func TestWaitReplyHonoursTheContext(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := WaitReply(ctx, home, "cmd_never", 5*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitReply = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("WaitReply took %v to notice the deadline", d)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := WaitReply(cctx, home, "cmd_never", time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitReply with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestWaitReplyReturnsAReplyThatIsAlreadyThere(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	if err := WriteReply(home, Reply{ID: "cmd_1", OK: false, Error: &ReplyError{Code: "stale", Message: "gate moved on"}}); err != nil {
		t.Fatal(err)
	}
	// Even with a context that is already done, a reply that exists is
	// returned: the answer is there to be had.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, err := WaitReply(ctx, home, "cmd_1", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.OK || r.Error == nil || r.Error.Code != "stale" || r.Error.Message != "gate moved on" {
		t.Fatalf("reply = %+v", r)
	}
	raw, _ := os.ReadFile(filepath.Join(RepliesDir(home), "cmd_1.json"))
	if !strings.Contains(string(raw), `"error":{"code":"stale","message":"gate moved on"}`) || strings.Contains(string(raw), `"result"`) {
		t.Fatalf("reply JSON = %s", raw)
	}
}

func TestWaitReplyWaitsOutAHalfPublishedReply(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	if err := WriteReply(home, Reply{ID: "cmd_1", OK: true}); err != nil {
		t.Fatal(err)
	}
	// Second link, as if the writer were between link and unlink.
	extra := filepath.Join(RepliesDir(home), ".tmp", "cmd_1.json.tmp-0123456789abcdef")
	if err := os.Link(filepath.Join(RepliesDir(home), "cmd_1.json"), extra); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		os.Remove(extra)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := WaitReply(ctx, home, "cmd_1", 5*time.Millisecond)
	if err != nil || !r.OK {
		t.Fatalf("WaitReply = %+v, %v", r, err)
	}
}

func TestWaitReplyRefusesWrongOrBrokenReplies(t *testing.T) {
	home := t.TempDir()
	dir := RepliesDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	os.WriteFile(filepath.Join(dir, "cmd_a.json"), []byte(`{"v":1,"id":"cmd_other","ok":true}`), 0o600)
	if _, err := WaitReply(ctx, home, "cmd_a", time.Millisecond); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a reply for another command: %v, want an error right away", err)
	}
	os.WriteFile(filepath.Join(dir, "cmd_b.json"), []byte(`{broken`), 0o600)
	if _, err := WaitReply(ctx, home, "cmd_b", time.Millisecond); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an invalid reply: %v, want an error right away", err)
	}
	os.Symlink("/etc/passwd", filepath.Join(dir, "cmd_c.json"))
	if _, err := WaitReply(ctx, home, "cmd_c", time.Millisecond); !errors.Is(err, ErrNotRegular) {
		t.Errorf("a symlink reply: %v, want ErrNotRegular", err)
	}
	if _, err := WaitReply(ctx, home, "../cmd_d", time.Millisecond); !errors.Is(err, ErrBadName) {
		t.Errorf("a path as a command ID: %v, want ErrBadName", err)
	}
}

func TestWriteReplyReplacesAtomically(t *testing.T) {
	noSync(t)
	home := t.TempDir()
	if err := WriteReply(home, Reply{ID: "cmd_1", OK: true, Result: json.RawMessage(`{"n":0}`)}); err != nil {
		t.Fatal(err)
	}
	// A reader that keeps reading while the reply is rewritten sees an old
	// or a new reply, always whole.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			m, err := readFile(filepath.Join(RepliesDir(home), "cmd_1.json"))
			if errors.Is(err, ErrNotReady) {
				continue
			}
			if err != nil {
				t.Errorf("read during replacement: %v", err)
				return
			}
			var r Reply
			if err := json.Unmarshal(m.Data, &r); err != nil || r.ID != "cmd_1" || !r.OK {
				t.Errorf("a partial or invalid reply was visible: %q, %v", m.Data, err)
				return
			}
		}
	}()
	for i := 1; i <= 100; i++ {
		res, _ := json.Marshal(map[string]any{"n": i, "pad": strings.Repeat("x", 32<<10)})
		if err := WriteReply(home, Reply{ID: "cmd_1", OK: true, Result: res}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()

	m, err := readFile(filepath.Join(RepliesDir(home), "cmd_1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r Reply
	json.Unmarshal(m.Data, &r)
	if !strings.HasPrefix(string(r.Result), `{"n":100,`) {
		t.Fatalf("the last reply did not win: %.40s", r.Result)
	}
	if left := entries(t, filepath.Join(RepliesDir(home), ".tmp")); len(left) != 0 {
		t.Fatalf("replies/.tmp holds %v", left)
	}
}

func TestWriteReplyRefusesBadReplies(t *testing.T) {
	home := t.TempDir()
	if err := WriteReply(home, Reply{OK: true}); err == nil {
		t.Error("WriteReply with no ID succeeded")
	}
	if err := WriteReply(home, Reply{ID: "a/b"}); !errors.Is(err, ErrBadName) {
		t.Errorf("WriteReply with ID a/b = %v, want ErrBadName", err)
	}
	huge, _ := json.Marshal(strings.Repeat("a", MaxMessageSize))
	if err := WriteReply(home, Reply{ID: "cmd_huge", OK: true, Result: huge}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("WriteReply over the cap = %v, want ErrTooLarge", err)
	}
}

// The daemon hits these two; this package only declares them.
func TestInboxFailpointsAreDeclared(t *testing.T) {
	names := failpoint.Names()
	for _, p := range []failpoint.Point{InboxAfterAppend, InboxAfterReply} {
		if !slices.Contains(names, p.Name()) {
			t.Errorf("failpoint %s is not registered", p.Name())
		}
	}
	if InboxAfterAppend.Name() != "inbox.after_append" || InboxAfterReply.Name() != "inbox.after_reply" {
		t.Errorf("names = %q, %q", InboxAfterAppend.Name(), InboxAfterReply.Name())
	}
}

// Command IDs come from internal/id: a prefix and a lowercase ULID, which is
// also a valid mailbox name once ".json" is added.
func TestCommandIDsMakeValidNames(t *testing.T) {
	if err := checkName(id.New("cmd") + ".json"); err != nil {
		t.Fatal(err)
	}
}
