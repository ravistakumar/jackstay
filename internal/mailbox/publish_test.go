package mailbox

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// noSync makes the fsyncs of Publish free, for tests that are about visibility
// rather than durability. It restores the real ones when the test ends.
func noSync(t *testing.T) {
	t.Helper()
	old := syncFn
	syncFn = func(*os.File) error { return nil }
	t.Cleanup(func() { syncFn = old })
}

// entries lists the names in dir, or none if it does not exist.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

// nlink is the link count of path.
func nlink(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(fi.Sys().(*syscall.Stat_t).Nlink)
}

func TestPublishWritesTheFile(t *testing.T) {
	dir := t.TempDir()
	if err := Publish(dir, "cmd_1.json", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "new", "cmd_1.json"))
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("new/cmd_1.json = %q, %v", got, err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("tmp/ still holds %v", left)
	}
	fi, _ := os.Stat(filepath.Join(dir, "new", "cmd_1.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600: commands can carry an environment", fi.Mode().Perm())
	}
	if n := nlink(t, filepath.Join(dir, "new", "cmd_1.json")); n != 1 {
		t.Fatalf("nlink = %d, want 1", n)
	}
	for _, d := range []string{"tmp", "new"} {
		if fi, err := os.Stat(filepath.Join(dir, d)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s/: %v, %v; want a 0700 directory", d, fi, err)
		}
	}
}

func TestPublishEmptyData(t *testing.T) {
	dir := t.TempDir()
	if err := Publish(dir, "empty", nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "new", "empty")); err != nil || fi.Size() != 0 {
		t.Fatalf("empty message: %v, %v", fi, err)
	}
}

// The protocol is: write and fsync the tmp file, link it into new/, unlink
// the tmp name, then fsync new/. This stops the writer at each fsync and
// looks at the order, and at what a reader polling the queue would see: no
// message until the file is complete, and the whole message afterwards.
func TestPublishSyncOrder(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	var steps []string
	old := syncFn
	t.Cleanup(func() { syncFn = old })
	syncFn = func(f *os.File) error {
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		listed, _ := q.List()
		if fi.IsDir() {
			// The directory is synced once the file is in new/ and the
			// tmp name is gone.
			m, err := q.Read("m")
			steps = append(steps, fmt.Sprintf("sync dir %s (reader sees %v, data %q, err %v; tmp left %d)",
				filepath.Base(f.Name()), listed, m.Data, err, len(entries(t, filepath.Join(dir, "tmp")))))
			return nil
		}
		steps = append(steps, fmt.Sprintf("sync file (reader sees %v, size %d)", listed, fi.Size()))
		return nil
	}
	if err := Publish(dir, "m", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"sync file (reader sees [], size 5)",
		`sync dir new (reader sees [m], data "hello", err <nil>; tmp left 0)`,
	}
	if strings.Join(steps, "\n") != strings.Join(want, "\n") {
		t.Fatalf("fsync steps:\n%s\nwant:\n%s", strings.Join(steps, "\n"), strings.Join(want, "\n"))
	}
}

func TestPublishErrExistsKeepsTheOriginal(t *testing.T) {
	dir := t.TempDir()
	noSync(t)
	if err := Publish(dir, "m.json", []byte("first")); err != nil {
		t.Fatal(err)
	}
	err := Publish(dir, "m.json", []byte("second"))
	if !errors.Is(err, ErrExists) {
		t.Fatalf("second Publish = %v, want ErrExists", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "new", "m.json"))
	if string(got) != "first" {
		t.Fatalf("new/m.json = %q: a duplicate overwrote the original", got)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("a refused publish left %v in tmp/", left)
	}
}

func TestPublishBadNames(t *testing.T) {
	dir := t.TempDir()
	noSync(t)
	for _, name := range []string{
		"", ".hidden", ".", "..", "../x", "a/b", "a b", "tab\t", "na\x00me",
		"é.json", strings.Repeat("a", 129), "x.tmp-1",
	} {
		if err := Publish(dir, name, []byte("x")); !errors.Is(err, ErrBadName) {
			t.Errorf("Publish(%q) = %v, want ErrBadName", name, err)
		}
		if err := PublishFlat(dir, name, []byte("x")); !errors.Is(err, ErrBadName) {
			t.Errorf("PublishFlat(%q) = %v, want ErrBadName", name, err)
		}
	}
	for _, name := range []string{"a", "A-b_c.d", "cmd_01kf3x7q9p2m4n6r8s0t1v3w5y.json", strings.Repeat("a", 128), "x.tmp"} {
		if err := Publish(dir, name, []byte("x")); err != nil {
			t.Errorf("Publish(%q) = %v, want success", name, err)
		}
	}
	// Nothing outside new/ and tmp/ was touched by the refused names.
	if got := entries(t, dir); strings.Join(got, ",") != "new,tmp" {
		t.Fatalf("directory holds %v, want only new and tmp", got)
	}
}

// stressPayload is message i of the stress test: JSON, 256 KiB, different for
// each i, so a short or mixed-up read cannot match it.
func stressPayload(i int) []byte {
	return fmt.Appendf(nil, `{"i":%d,"pad":%q}`, i, strings.Repeat(string(rune('a'+i%26)), 256<<10))
}

// Readers that poll List and Read while messages are being published see each
// message whole or not yet, never short and never invalid.
func TestPublishNeverExposesAPartialFile(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	q := Queue{Dir: dir}
	const n, readers = 200, 3

	var (
		pub        sync.WaitGroup
		rd         sync.WaitGroup
		stop       = make(chan struct{})
		midPubMu   sync.Mutex
		midPublish int
	)
	for r := range readers {
		rd.Add(1)
		go func() {
			defer rd.Done()
			done := map[string]bool{} // verified, whole
			var deadline time.Time
			for len(done) < n {
				select {
				case <-stop:
					// The writers are finished: nothing is mid-publish now,
					// so whatever is still missing is a failure, soon.
					if deadline.IsZero() {
						deadline = time.Now().Add(10 * time.Second)
					} else if time.Now().After(deadline) {
						t.Errorf("reader %d saw only %d of %d messages", r, len(done), n)
						return
					}
				default:
				}
				names, err := q.List()
				if err != nil {
					t.Errorf("List: %v", err)
					return
				}
				for _, name := range names {
					if done[name] {
						continue
					}
					m, err := q.Read(name)
					if errors.Is(err, ErrNotReady) {
						midPubMu.Lock()
						midPublish++
						midPubMu.Unlock()
						continue
					}
					if err != nil {
						t.Errorf("Read(%s): %v", name, err)
						return
					}
					var i int
					if _, err := fmt.Sscanf(name, "m%d.json", &i); err != nil {
						t.Errorf("unexpected message %q", name)
						return
					}
					if !bytes.Equal(m.Data, stressPayload(i)) {
						t.Errorf("Read(%s) returned %d bytes that are not the message published (%d bytes): a partial file was visible", name, len(m.Data), len(stressPayload(i)))
						return
					}
					done[name] = true
				}
			}
		}()
	}

	names := make(chan int)
	for range 4 {
		pub.Add(1)
		go func() {
			defer pub.Done()
			for i := range names {
				if err := Publish(dir, fmt.Sprintf("m%03d.json", i), stressPayload(i)); err != nil {
					t.Errorf("Publish(%d): %v", i, err)
				}
			}
		}()
	}
	for i := range n {
		names <- i
	}
	close(names)
	pub.Wait()
	close(stop)
	rd.Wait()
	t.Logf("readers met %d files mid-publish (two links) and left them for the next poll", midPublish)
}

func TestPublishFlat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	noSync(t)
	if err := PublishFlat(dir, "000007.json", []byte(`{"seq":7}`)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "000007.json"))
	if err != nil || string(got) != `{"seq":7}` {
		t.Fatalf("out/000007.json = %q, %v", got, err)
	}
	if left := entries(t, filepath.Join(dir, ".tmp")); len(left) != 0 {
		t.Fatalf(".tmp/ still holds %v", left)
	}
	if n := nlink(t, filepath.Join(dir, "000007.json")); n != 1 {
		t.Fatalf("nlink = %d, want 1", n)
	}
	if err := PublishFlat(dir, "000007.json", []byte("other")); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate PublishFlat = %v, want ErrExists", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "000007.json")); string(got) != `{"seq":7}` {
		t.Fatalf("a duplicate overwrote the file: %q", got)
	}
	if left := entries(t, filepath.Join(dir, ".tmp")); len(left) != 0 {
		t.Fatalf("a refused publish left %v in .tmp/", left)
	}
}

// The crash tests run this test binary again as a child (TestHelperChild),
// with JACKSTAY_FAILPOINT set, and look at what the child left behind.

const childEnv = "JACKSTAY_TEST_CHILD"

// TestHelperChild is the child process of the crash tests. It does nothing
// unless JACKSTAY_TEST_CHILD names what to do.
func TestHelperChild(t *testing.T) {
	mode := os.Getenv(childEnv)
	if mode == "" {
		t.Skip("run as a child by the crash tests")
	}
	dir := os.Getenv("JACKSTAY_TEST_DIR")
	var err error
	switch mode {
	case "publish":
		err = Publish(dir, "msg.json", []byte(crashPayload))
	case "publishflat":
		err = PublishFlat(dir, "msg.json", []byte(crashPayload))
	default:
		t.Fatalf("unknown child mode %q", mode)
	}
	// Reached only if the failpoint did not kill the child.
	t.Logf("child %s: publish returned %v", mode, err)
	os.Exit(4)
}

const crashPayload = `{"v":1,"id":"cmd_crash","type":"run.cancel","args":{}}`

// runChild runs the helper with failpoint spec, and returns what the failpoint
// log recorded. It fails the test unless the child died of SIGKILL.
func runChild(t *testing.T, mode, dir, spec string) []string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "failpoints.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperChild$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(),
		childEnv+"="+mode, "JACKSTAY_TEST_DIR="+dir,
		"JACKSTAY_FAILPOINT="+spec, "JACKSTAY_FAILPOINT_LOG="+log)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running the child: %v", err)
	}
	t.Logf("child output:\n%s", out)
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child ended with %v, want death by SIGKILL", cmd.ProcessState)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// A writer that dies between link() and unlink() leaves the message in new/
// with a second link in tmp/. A reader must leave it alone; the sweeper
// finishes the job.
func TestMailboxHalfPublished(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	hits := runChild(t, "publish", dir, "mailbox.publish.after_link")
	if got := hits[len(hits)-1]; got != "mailbox.publish.after_link" {
		t.Fatalf("child died at %q, want mailbox.publish.after_link (hits %v)", got, hits)
	}

	names, err := q.List()
	if err != nil || len(names) != 1 || names[0] != "msg.json" {
		t.Fatalf("List = %v, %v; the half-published file is in new/", names, err)
	}
	if _, err := q.Read("msg.json"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Read of a half-published message = %v, want ErrNotReady", err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 1 {
		t.Fatalf("tmp/ holds %v, want the one leftover link", left)
	}

	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("Sweep left %v in tmp/", left)
	}
	m, err := q.Read("msg.json")
	if err != nil || string(m.Data) != crashPayload {
		t.Fatalf("Read after Sweep = %q, %v", m.Data, err)
	}
}

// A writer that dies after the fsync but before link() leaves a complete file
// in tmp/ and nothing in new/: the sweeper completes the publish.
func TestMailboxDiedBeforeLink(t *testing.T) {
	dir := t.TempDir()
	q := Queue{Dir: dir}
	hits := runChild(t, "publish", dir, "mailbox.publish.before_link")
	if got := hits[len(hits)-1]; got != "mailbox.publish.before_link" {
		t.Fatalf("child died at %q, want mailbox.publish.before_link (hits %v)", got, hits)
	}
	if names, _ := q.List(); len(names) != 0 {
		t.Fatalf("new/ holds %v before the sweep", names)
	}
	if err := q.Sweep(0); err != nil {
		t.Fatal(err)
	}
	m, err := q.Read("msg.json")
	if err != nil || string(m.Data) != crashPayload {
		t.Fatalf("Read after Sweep = %q, %v", m.Data, err)
	}
	if left := entries(t, filepath.Join(dir, "tmp")); len(left) != 0 {
		t.Fatalf("Sweep left %v in tmp/", left)
	}
}

func TestMailboxFlatDiedAfterLink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "replies")
	hits := runChild(t, "publishflat", dir, "mailbox.publish.after_link")
	if got := hits[len(hits)-1]; got != "mailbox.publish.after_link" {
		t.Fatalf("child died at %q (hits %v)", got, hits)
	}
	if n := nlink(t, filepath.Join(dir, "msg.json")); n != 2 {
		t.Fatalf("nlink = %d, want 2 between link and unlink", n)
	}
	if err := SweepFlat(dir, 0); err != nil {
		t.Fatal(err)
	}
	if left := entries(t, filepath.Join(dir, ".tmp")); len(left) != 0 {
		t.Fatalf("SweepFlat left %v in .tmp/", left)
	}
	if n := nlink(t, filepath.Join(dir, "msg.json")); n != 1 {
		t.Fatalf("nlink = %d after the sweep, want 1", n)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "msg.json")); string(got) != crashPayload {
		t.Fatalf("msg.json = %q", got)
	}
}
