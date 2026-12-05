package shim

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWriteJSONAtomic(t *testing.T) {
	dir := t.TempDir()
	if err := WriteJSONAtomic(dir, "x.json", map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(dir, "x.json", map[string]int{"a": 2}); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	if err := ReadJSON(filepath.Join(dir, "x.json"), &got); err != nil {
		t.Fatal(err)
	}
	if got["a"] != 2 {
		t.Fatalf("got %v", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
	fi, _ := os.Stat(filepath.Join(dir, "x.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
}

func TestWriteJSONAtomicErrors(t *testing.T) {
	if err := WriteJSONAtomic(filepath.Join(t.TempDir(), "absent"), "x.json", 1); err == nil || !strings.HasPrefix(err.Error(), "shim: ") {
		t.Fatalf("err = %v", err)
	}
	if err := WriteJSONAtomic(t.TempDir(), "x.json", func() {}); err == nil {
		t.Fatal("marshalled a func")
	}
}

func TestClaimExclusive(t *testing.T) {
	dir := t.TempDir()
	if err := claim(dir, Started{V: Version, Attempt: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := claim(dir, Started{V: Version, Attempt: "b"}); !errors.Is(err, errClaimed) {
		t.Fatalf("second claim err = %v, want errClaimed", err)
	}
	var s Started
	if err := ReadJSON(filepath.Join(dir, StartedFile), &s); err != nil || s.Attempt != "a" {
		t.Fatalf("started = %+v, %v", s, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
}

// The JSON field names are the ones appendix E of the design gives.
func TestJSONFieldNames(t *testing.T) {
	check := func(v any, want ...string) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		for _, k := range want {
			if _, ok := m[k]; !ok {
				t.Errorf("%T JSON %s lacks %q", v, b, k)
			}
		}
	}
	check(Launch{Stdin: "p", EnvFile: "/e", EnvSet: map[string]string{"A": "b"}, MaxWallMS: 1},
		"v", "argv", "cwd", "stdin", "env_file", "env_set", "interrupt", "grace_ms", "max_wall_ms", "home", "attempt")
	check(Started{}, "v", "attempt", "shim_pid", "argv_sha256")
	check(Child{}, "child_pid", "pgid")
	e := Exit{EndedAt: time.Now()}
	e.Cancel.Requested = true
	check(e, "v", "exit_code", "signal", "ended_at", "stdout_bytes", "cancel", "error")
	b, _ := json.Marshal(e)
	if !strings.Contains(string(b), `"cancel":{"requested":true}`) {
		t.Errorf("exit JSON %s", b)
	}
}

func TestSignalName(t *testing.T) {
	for sig, want := range map[int]string{2: "INT", 15: "TERM", 9: "KILL", 1: "HUP", 200: "SIG200"} {
		if got := signalName(syscall.Signal(sig)); got != want {
			t.Errorf("signalName(%d) = %q, want %q", sig, got, want)
		}
	}
}
