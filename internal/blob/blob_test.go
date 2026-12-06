package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestPutStoresByContent(t *testing.T) {
	home := t.TempDir()
	s := New(home)
	data := []byte("the workflow file")
	ref, err := s.Put(bytes.NewReader(data), "text/yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := Ref{SHA256: sum(data), Size: int64(len(data)), Type: "text/yaml"}
	if ref != want {
		t.Fatalf("Put = %+v, want %+v", ref, want)
	}
	path := filepath.Join(home, "blobs", "sha256", want.SHA256[:2], want.SHA256)
	if s.Path(want.SHA256) != path {
		t.Errorf("Path = %s, want %s", s.Path(want.SHA256), path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Errorf("blob mode = %v, want 0444", info.Mode().Perm())
	}
	f, err := s.Open(want.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Errorf("Open read %q", got)
	}
	if err := s.Check(ref); err != nil {
		t.Errorf("Check: %v", err)
	}
	tmp, _ := os.ReadDir(filepath.Join(home, "blobs", "tmp"))
	if len(tmp) != 0 {
		t.Errorf("blobs/tmp holds %d files after Put", len(tmp))
	}
}

func TestPutIsIdempotent(t *testing.T) {
	s := New(t.TempDir())
	a, err := s.PutBytes([]byte("same"), "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.PutBytes([]byte("same"), "b")
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 != b.SHA256 || a.Size != b.Size || b.Type != "b" {
		t.Errorf("second Put = %+v, first %+v", b, a)
	}
	if err := s.Check(a); err != nil {
		t.Error(err)
	}
}

// A blob that was damaged in place is replaced by the next Put of its content.
func TestPutRepairsADamagedBlob(t *testing.T) {
	s := New(t.TempDir())
	ref, _ := s.PutBytes([]byte("content"), "")
	path := s.Path(ref.SHA256)
	os.Chmod(path, 0o644)
	os.WriteFile(path, []byte("CONTENT"), 0o644)
	if err := s.Check(ref); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Check of a damaged blob = %v, want ErrMismatch", err)
	}
	if _, err := s.PutBytes([]byte("content"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ref); err != nil {
		t.Errorf("Check after Put = %v", err)
	}
}

func TestCheck(t *testing.T) {
	s := New(t.TempDir())
	ref, _ := s.PutBytes([]byte("hello"), "")

	missing := Ref{SHA256: sum([]byte("never stored")), Size: 12}
	if err := s.Check(missing); !errors.Is(err, ErrMissing) {
		t.Errorf("Check of a missing blob = %v, want ErrMissing", err)
	}
	wrongSize := ref
	wrongSize.Size++
	if err := s.Check(wrongSize); !errors.Is(err, ErrMismatch) {
		t.Errorf("Check with the wrong size = %v, want ErrMismatch", err)
	}
	path := s.Path(ref.SHA256)
	os.Chmod(path, 0o644)
	os.WriteFile(path, []byte("hellp"), 0o644)
	if err := s.Check(ref); !errors.Is(err, ErrMismatch) {
		t.Errorf("Check of a flipped byte = %v, want ErrMismatch", err)
	}
}

func TestShaIsValidated(t *testing.T) {
	s := New(t.TempDir())
	for _, bad := range []string{"", "../../etc/passwd", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("g", 64)} {
		if _, err := s.Open(bad); err == nil || errors.Is(err, ErrMissing) {
			t.Errorf("Open(%q) = %v, want an invalid-digest error", bad, err)
		}
		if err := s.Check(Ref{SHA256: bad}); err == nil || errors.Is(err, ErrMissing) {
			t.Errorf("Check(%q) = %v, want an invalid-digest error", bad, err)
		}
	}
	if _, err := s.Open(sum([]byte("x"))); !errors.Is(err, ErrMissing) {
		t.Errorf("Open of a missing blob = %v, want ErrMissing", err)
	}
}

func TestConcurrentPutsOfTheSameContent(t *testing.T) {
	s := New(t.TempDir())
	data := bytes.Repeat([]byte("abc"), 10000)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			if _, err := s.PutBytes(data, ""); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := s.Check(Ref{SHA256: sum(data), Size: int64(len(data))}); err != nil {
		t.Error(err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestPutOfAFailingReaderLeavesNothing(t *testing.T) {
	home := t.TempDir()
	s := New(home)
	if _, err := s.Put(failingReader{}, ""); err == nil {
		t.Fatal("Put of a failing reader succeeded")
	}
	tmp, _ := os.ReadDir(filepath.Join(home, "blobs", "tmp"))
	if len(tmp) != 0 {
		t.Errorf("blobs/tmp holds %d files", len(tmp))
	}
}

// A Put that finds its blob already there still flushes the blob's
// directory before returning: the blob may have been renamed into place by a
// Put (or a process) that has not yet made the name durable.
func TestPutOfAnExistingBlobSyncsItsDirectory(t *testing.T) {
	s := New(t.TempDir())
	ref, err := s.PutBytes([]byte("already here"), "")
	if err != nil {
		t.Fatal(err)
	}
	var synced []string
	orig := syncDirFn
	syncDirFn = func(dir string) error {
		synced = append(synced, dir)
		return orig(dir)
	}
	t.Cleanup(func() { syncDirFn = orig })
	if _, err := s.PutBytes([]byte("already here"), ""); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.Path(ref.SHA256))
	if !slices.Contains(synced, dir) {
		t.Errorf("directories synced = %v, want %s", synced, dir)
	}
}

// ReadChecked returns what it hashed, in one read: the bytes it returns are
// the bytes it checked, so a file swapped after a check cannot be passed off
// as checked.
func TestReadChecked(t *testing.T) {
	s := New(t.TempDir())
	ref, err := s.PutBytes([]byte("line 1\nline 2\nline 3\n"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.ReadChecked(ref, 0); err != nil || string(b) != "line 1\nline 2\nline 3\n" {
		t.Fatalf("ReadChecked(all) = %q, %v", b, err)
	}
	if b, err := s.ReadChecked(ref, 7); err != nil || string(b) != "line 3\n" {
		t.Fatalf("ReadChecked(tail 7) = %q, %v", b, err)
	}
	p := s.Path(ref.SHA256)
	os.Chmod(p, 0o600)
	if err := os.WriteFile(p, []byte("line 1\nline 2\nline X\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := s.ReadChecked(ref, 0); !errors.Is(err, ErrMismatch) || b != nil {
		t.Fatalf("ReadChecked of a changed blob = %q, %v, want ErrMismatch and nothing", b, err)
	}
	empty, _ := s.PutBytes(nil, "text/plain")
	if b, err := s.ReadChecked(empty, 0); err != nil || b == nil || len(b) != 0 {
		t.Fatalf("ReadChecked of an empty blob = %#v, %v, want an empty slice", b, err)
	}
	if _, err := s.ReadChecked(Ref{SHA256: strings.Repeat("0", 64)}, 0); !errors.Is(err, ErrMissing) {
		t.Fatalf("ReadChecked of a missing blob = %v, want ErrMissing", err)
	}
}
