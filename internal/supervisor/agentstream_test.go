package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/runner"
)

// streamAt returns an agent stream of the fake runner over a fresh stdout
// file, with lines capped at maxLine, and a function that appends to it.
func streamAt(t *testing.T, maxLine int) (*agentStream, func(string), *[]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logged []string
	a := &agentStream{path: path, dec: runner.NewFake("/x", nil).NewDecoder(), maxLine: maxLine,
		logf: func(f string, args ...any) { logged = append(logged, fmt.Sprintf(f, args...)) }}
	add := func(s string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	return a, add, &logged
}

const sessionLine = `{"kind":"session_bound","session":"s-1"}` + "\n"

// An over-long line is skipped up to its newline, the cursor moves past it,
// it is reported once, and the lines after it are still decoded.
func TestAgentStreamSkipsOverlongLine(t *testing.T) {
	a, add, logged := streamAt(t, 1024)
	long := strings.Repeat("x", 3000) + "\n"
	add(long[:1500]) // over the cap already, with no newline yet
	if _, off, err := a.poll(); err != nil || off != 0 {
		t.Fatalf("poll mid-line: off %d err %v", off, err)
	}
	add(long[1500:] + sessionLine)
	obs, off, err := a.poll()
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(long) + len(sessionLine)); off != want {
		t.Fatalf("cursor %d, want %d", off, want)
	}
	if len(obs) != 1 || obs[0].Session != "s-1" {
		t.Fatalf("observations after the long line: %+v", obs)
	}
	if len(*logged) != 1 || !strings.Contains((*logged)[0], "3000 bytes") {
		t.Fatalf("reports: %q", *logged)
	}
	if len(a.pending) != 0 {
		t.Fatalf("%d bytes still held", len(a.pending))
	}
}

// A partial line under the cap waits for its newline.
func TestAgentStreamPartialLineWaits(t *testing.T) {
	a, add, _ := streamAt(t, 1024)
	add(sessionLine[:10])
	if obs, off, err := a.poll(); err != nil || off != 0 || len(obs) != 0 {
		t.Fatalf("partial: %+v %d %v", obs, off, err)
	}
	add(sessionLine[10:])
	if obs, off, err := a.poll(); err != nil || off != int64(len(sessionLine)) || len(obs) != 1 {
		t.Fatalf("whole: %+v %d %v", obs, off, err)
	}
}

// A poll reads only what was appended since the last one, and what is held
// of an unterminated line never passes the cap.
func TestAgentStreamReadCostBounded(t *testing.T) {
	a, add, _ := streamAt(t, 1024)
	add(strings.Repeat("y", 100_000))
	if _, _, err := a.poll(); err != nil {
		t.Fatal(err)
	}
	if a.lastRead != 100_000 || len(a.pending) > 1024 {
		t.Fatalf("first poll read %d, holds %d", a.lastRead, len(a.pending))
	}
	for i := 0; i < 3; i++ {
		add("yy")
		if _, _, err := a.poll(); err != nil {
			t.Fatal(err)
		}
		if a.lastRead != 2 || len(a.pending) > 1024 {
			t.Fatalf("poll %d read %d, holds %d", i, a.lastRead, len(a.pending))
		}
	}
}

// Replaying a prefix on reattach goes line by line under the same cap: an
// over-long line in it is skipped, and is not reported again.
func TestAgentStreamReplayCapped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout")
	long := strings.Repeat("z", 5000) + "\n"
	usage := `{"kind":"usage","usage":{"in":7,"out":1}}` + "\n"
	data := sessionLine + long + usage + `{"kind":"usage","usage":{"in":100,"out":1}}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	from := int64(len(sessionLine) + len(long) + len(usage))
	var logged []string
	a := &agentStream{path: path, dec: runner.NewFake("/x", nil).NewDecoder(), maxLine: 1024,
		logf: func(f string, args ...any) { logged = append(logged, fmt.Sprintf(f, args...)) }}
	if err := a.replay(from); err != nil {
		t.Fatal(err)
	}
	if !a.session || a.usage.InputTokens != 7 || a.off != from || len(logged) != 0 {
		t.Fatalf("after replay: session %v usage %+v off %d logged %q", a.session, a.usage, a.off, logged)
	}
	if a.maxHeld > 1024 {
		t.Fatalf("replay held %d bytes of one line", a.maxHeld)
	}
	obs, off, err := a.poll()
	if err != nil || len(obs) != 0 || off != int64(len(data)) || a.usage.InputTokens != 107 {
		t.Fatalf("poll after replay: %+v %d %v usage %+v", obs, off, err, a.usage)
	}
}
