package fsread

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadRegular(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := Read(file, 100); err != nil || string(b) != `{"a":1}` {
		t.Fatalf("Read = %q, %v", b, err)
	}
	if _, err := Read(filepath.Join(dir, "missing"), 100); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Read of a missing file = %v, want fs.ErrNotExist", err)
	}
	if _, err := Read(file, 3); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Read over the limit = %v, want ErrTooLarge", err)
	}
}

func TestReadRefusesALink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secret")
	os.WriteFile(target, []byte("secret"), 0o600)
	link := filepath.Join(dir, "exit.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if b, err := Read(link, 100); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("Read of a symlink = %q, %v, want ErrNotRegular", b, err)
	}
	if _, _, err := Open(link); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("Open of a symlink = %v, want ErrNotRegular", err)
	}
}

// A FIFO is refused at once: opening it for reading must not wait for a
// writer.
func TestReadRefusesAFIFOWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "exit.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() { _, err := Read(fifo, 100); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegular) || !strings.Contains(err.Error(), "FIFO") {
			t.Fatalf("Read of a FIFO = %v, want ErrNotRegular naming a FIFO", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read blocked on a FIFO")
	}
}

func TestOpenReadsAfterTheCheck(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stdout.log")
	os.WriteFile(file, []byte("out\n"), 0o600)
	f, fi, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	if string(b) != "out\n" || fi.Size() != 4 {
		t.Fatalf("Open read %q, size %d", b, fi.Size())
	}
}
