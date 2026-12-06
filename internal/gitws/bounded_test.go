package gitws

import (
	"errors"
	"testing"
	"time"
)

// bounded returns fn's result when fn answers in time, and errFSTimeout,
// promptly, when it does not (a stat hung on an automounter, say).
func TestBoundedFS(t *testing.T) {
	got, err := bounded(time.Second, "stat x", func() (string, error) { return "ok", nil })
	if got != "ok" || err != nil {
		t.Fatalf("quick: %q, %v", got, err)
	}
	boom := errors.New("boom")
	if _, err := bounded(time.Second, "stat x", func() (int, error) { return 0, boom }); !errors.Is(err, boom) {
		t.Fatalf("error: %v", err)
	}
	release := make(chan struct{})
	defer close(release)
	begin := time.Now()
	_, err = bounded(50*time.Millisecond, "stat /hung", func() (int, error) { <-release; return 1, nil })
	if !errors.Is(err, errFSTimeout) || time.Since(begin) > 2*time.Second {
		t.Fatalf("hung: %v after %v", err, time.Since(begin))
	}
}
