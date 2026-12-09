package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/engine/effects"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/internal/supervisor"
)

// tailLines is how many lines of an attempt's output show prints.
const tailLines = 10

// tailBytes is how much of the end of an output blob show reads.
const tailBytes = 64 << 10

// showJSON is `show --json`.
type showJSON struct {
	statusJSON
	Attempts  []attemptJSON  `json:"attempts"`
	Artifacts []artifactJSON `json:"artifacts"`
}

// artifactJSON is the latest version of one artifact in `show --json`.
type artifactJSON struct {
	Name string   `json:"name"`
	Blob blob.Ref `json:"blob"`
	// Text is the artifact, as the agent wrote it, up to the first
	// tailBytes; Problem says why it is not shown.
	Text    string `json:"text,omitempty"`
	Problem string `json:"problem,omitempty"`
}

// attemptJSON is one attempt in `show --json`.
type attemptJSON struct {
	ID         string     `json:"id"`
	Stage      string     `json:"stage"`
	Visit      int        `json:"visit"`
	N          int        `json:"n"`
	Status     string     `json:"status"`
	Code       int        `json:"code"`
	Signal     string     `json:"signal,omitempty"`
	Lost       string     `json:"lost,omitempty"`
	Commands   []string   `json:"commands"`
	Started    *time.Time `json:"started,omitempty"`
	Ended      *time.Time `json:"ended,omitempty"`
	Stdout     *blob.Ref  `json:"stdout,omitempty"`
	StdoutTail string     `json:"stdout_tail,omitempty"`
	// StdoutProblem says why the tail is not shown: the blob is missing
	// (deleted, perhaps because it leaked a secret) or does not match.
	StdoutProblem string `json:"stdout_problem,omitempty"`
	// Stderr is the attempt's stderr, stored as a blob when it exited, and
	// StderrTail its end: from the blob, or, for an attempt that has not
	// exited (or one recorded before stderr was stored), from stderr.log in
	// its directory, which verify does not cover. StderrProblem is as
	// StdoutProblem.
	Stderr        *blob.Ref `json:"stderr,omitempty"`
	StderrTail    string    `json:"stderr_tail,omitempty"`
	StderrProblem string    `json:"stderr_problem,omitempty"`
	// Scrubbed counts the env.secret values replaced in what was recorded
	// from the attempt, by variable name.
	Scrubbed map[string]int `json:"scrubbed,omitempty"`
	// Warnings are what jackstay warned of when it launched the attempt
	// (attempt.started): a home secret directory too big to search whole
	// for links, say.
	Warnings []string `json:"warnings,omitempty"`
	// WaitingOnChildLock and ChildLock are as in statusJSON, for this
	// attempt.
	WaitingOnChildLock bool   `json:"waiting_on_child_lock,omitempty"`
	ChildLock          string `json:"child_lock,omitempty"`
	wait               *childLockWait
}

// showCmd is `jackstay show`.
func showCmd(c *cmd, args []string) int {
	fs := c.flags()
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) != 1 {
		return c.usage("name one run")
	}
	v, err := loadRun(c.env.Home, pos[0])
	if v == nil {
		return c.fail("%v", err)
	}
	j := showJSON{statusJSON: summary(c.env.Home, v, err), Attempts: []attemptJSON{}, Artifacts: []artifactJSON{}}
	blobs := blob.New(c.env.Home)
	for _, name := range sortedKeys(v.State.Artifacts) {
		ref := v.State.Artifacts[name]
		x := artifactJSON{Name: name, Blob: ref}
		x.Text, x.Problem = head(blobs, ref)
		j.Artifacts = append(j.Artifacts, x)
	}
	for _, a := range attemptsInOrder(v.State) {
		x := attemptJSON{ID: a.ID, Stage: a.Stage, Visit: a.Visit, N: a.N, Status: string(a.Status), Code: a.Code,
			Signal: a.Signal, Lost: a.LostReason, Commands: a.Spec.Commands, Stdout: a.Stdout, Stderr: a.Stderr, Scrubbed: a.Scrubbed, Warnings: a.Warnings}
		if !a.StartedAt.IsZero() {
			t := a.StartedAt
			x.Started = &t
		}
		if !a.EndedAt.IsZero() {
			t := a.EndedAt
			x.Ended = &t
		}
		if a.Stdout != nil {
			x.StdoutTail, x.StdoutProblem = tail(blobs, *a.Stdout)
		}
		if a.Stderr != nil {
			x.StderrTail, x.StderrProblem = tail(blobs, *a.Stderr)
		} else {
			x.StderrTail = fileTail(filepath.Join(supervisor.AttemptDir(c.env.Home,
				engine.AttemptRef{Run: v.ID, Stage: a.Stage, Visit: a.Visit, N: a.N}), shim.StderrFile))
		}
		if w, ok := findWait(j.waiting, a.ID); ok {
			x.WaitingOnChildLock, x.ChildLock, x.wait = true, w.Lock, w
		}
		j.Attempts = append(j.Attempts, x)
	}
	if *asJSON {
		return c.printJSON(j)
	}
	c.printRun(j.statusJSON)
	c.out("created %s", j.Created.Format(time.RFC3339))
	for _, x := range j.Attempts {
		line := "attempt " + x.ID + " " + x.Status
		switch {
		case x.Status == string(engine.AttemptStatusExited) && x.Signal != "":
			line += fmt.Sprintf(" %d (%s)", x.Code, x.Signal)
		case x.Status == string(engine.AttemptStatusExited):
			line += fmt.Sprintf(" %d", x.Code)
		case x.Lost != "":
			line += ": " + oneLine(x.Lost)
		}
		if x.Started != nil && x.Ended != nil {
			line += "  " + duration(x.Ended.Sub(*x.Started))
		}
		c.out("%s", line)
		if x.wait != nil {
			c.out("  %s", x.wait.text())
		}
		for _, w := range x.Warnings {
			c.out("  warning: %s", oneLine(w))
		}
		for _, cmd := range x.Commands {
			c.out("  $ %s", oneLine(cmd))
		}
		switch {
		case x.StdoutProblem != "":
			c.out("  output: %s", x.StdoutProblem)
		case x.StdoutTail != "":
			for _, l := range strings.Split(strings.TrimRight(x.StdoutTail, "\n"), "\n") {
				c.out("  | %s", l)
			}
		}
		switch {
		case x.StderrProblem != "":
			c.out("  stderr: %s", x.StderrProblem)
		case x.StderrTail != "":
			for _, l := range strings.Split(strings.TrimRight(x.StderrTail, "\n"), "\n") {
				c.out("  ! %s", l)
			}
		}
		if n := sumCounts(x.Scrubbed); n > 0 {
			c.out("  %s masked (%s)", plural(n, "secret value"), strings.Join(sortedKeys(x.Scrubbed), ", "))
		}
	}
	for _, x := range j.Artifacts {
		c.out("artifact %s (%d bytes)", x.Name, x.Blob.Size)
		if x.Problem != "" {
			c.out("  %s", x.Problem)
			continue
		}
		lines := strings.Split(strings.TrimRight(x.Text, "\n"), "\n")
		more := 0
		if len(lines) > tailLines {
			lines, more = lines[:tailLines], len(lines)-tailLines
		}
		for _, l := range lines {
			c.out("  | %s", l)
		}
		if more > 0 {
			c.out("  ... %d more lines", more)
		}
	}
	if err != nil {
		return ExitError
	}
	return ExitOK
}

// head returns the start of the blob ref cites, up to tailBytes, or why it
// cannot.
func head(blobs *blob.Store, ref blob.Ref) (text, problem string) {
	b, err := readBlob(blobs, ref)
	if errors.Is(err, blob.ErrMissing) {
		return "", fmt.Sprintf("missing (blob %s was deleted)", ref.SHA256)
	}
	if err != nil {
		return "", err.Error()
	}
	if len(b) > tailBytes {
		b = b[:tailBytes]
	}
	return string(b), ""
}

// attemptsInOrder returns s's attempts in the order they were requested.
func attemptsInOrder(s engine.RunState) []engine.Attempt {
	var out []engine.Attempt
	for _, id := range sortedKeys(s.Attempts) {
		out = append(out, s.Attempts[id])
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].RequestedAt.Before(out[j-1].RequestedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// fileTail returns the last lines of the file at path, or "" if it cannot
// be read.
func fileTail(path string) string {
	f, _, err := fsread.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > tailBytes {
		f.Seek(fi.Size()-tailBytes, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	return lastLines(string(b))
}

// lastLines returns the last tailLines lines of s.
func lastLines(s string) string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return strings.Join(lines, "")
}

// tail returns the last lines of the blob ref cites, or why it cannot. The
// lines are from the same read that checked the blob.
func tail(blobs *blob.Store, ref blob.Ref) (text, problem string) {
	b, err := blobs.ReadChecked(ref, tailBytes)
	if errors.Is(err, blob.ErrMissing) {
		return "", fmt.Sprintf("missing (blob %s was deleted)", ref.SHA256)
	}
	if err != nil {
		return "", err.Error()
	}
	return lastLines(string(b)), ""
}

// readBlob returns the bytes of the blob ref cites, checked against its
// digest in the same read.
func readBlob(blobs *blob.Store, ref blob.Ref) ([]byte, error) {
	return blobs.ReadChecked(ref, 0)
}

// gateMaterial returns the manifest of gate id in s and its patch (nil if
// the gate shows no diff).
func gateMaterial(home string, s engine.RunState, id string) (effects.Manifest, []byte, error) {
	var m effects.Manifest
	g, ok := s.Gates[id]
	if !ok {
		return m, nil, fmt.Errorf("no gate %q in run %s", id, s.Run)
	}
	if g.Subject.Manifest == nil {
		return m, nil, fmt.Errorf("gate %s has no manifest", id)
	}
	blobs := blob.New(home)
	raw, err := readBlob(blobs, *g.Subject.Manifest)
	if err != nil {
		return m, nil, fmt.Errorf("gate %s's manifest: %w", id, err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, nil, fmt.Errorf("gate %s's manifest: %w", id, err)
	}
	if m.Diff == nil {
		return m, nil, nil
	}
	patch, err := readBlob(blobs, m.Diff.Patch)
	if err != nil {
		return m, nil, fmt.Errorf("gate %s's patch: %w", id, err)
	}
	return m, patch, nil
}

// diffCmd is `jackstay diff`.
func diffCmd(c *cmd, args []string) int {
	fs := c.flags()
	fs.BoolVar(&c.raw, "raw", false, "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) < 1 || len(pos) > 2 {
		return c.usage("name a run, and optionally one of its gates")
	}
	v, err := loadRun(c.env.Home, pos[0])
	if err != nil {
		return c.fail("%v", err)
	}
	s := v.State
	if len(pos) == 2 {
		_, patch, err := gateMaterial(c.env.Home, s, pos[1])
		if err != nil {
			return c.fail("%v", err)
		}
		if patch == nil {
			return c.fail("gate %s shows no diff", pos[1])
		}
		c.writePatch(patch)
		return ExitOK
	}
	if s.Status == engine.StatusNone {
		return c.fail("run %s has not started", v.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The branch's tip is the change as it is now; before the worktree
	// exists, the run's head is.
	var patch bytes.Buffer
	_, err = gitws.GateMaterial(ctx, s.Created.Repo, s.BaseCommit, "refs/heads/"+s.Created.Branch, "", &patch)
	if err != nil {
		patch.Reset()
		_, err = gitws.GateMaterial(ctx, s.Created.Repo, s.BaseCommit, s.Head, "", &patch)
	}
	if err != nil {
		return c.fail("%v", err)
	}
	c.writePatch(patch.Bytes())
	return ExitOK
}

// writePatch writes a patch to stdout, or, when it is empty, says so on
// stderr and leaves stdout empty.
func (c *cmd) writePatch(patch []byte) {
	if len(patch) == 0 {
		c.note("no changes")
		return
	}
	c.write(patch)
}

// logCmd is `jackstay log`.
func logCmd(c *cmd, args []string) int {
	fs := c.flags()
	fs.BoolVar(&c.raw, "raw", false, "")
	pos, err := c.parse(fs, args)
	if err != nil || len(pos) != 1 {
		return c.usage("name one run")
	}
	v, err := loadRun(c.env.Home, pos[0])
	if v == nil {
		return c.fail("%v", err)
	}
	for _, r := range v.Records {
		if c.raw {
			c.write(journal.Frame(r))
			continue
		}
		c.out("%s", logLine(r))
	}
	if err != nil {
		return c.fail("%v", err)
	}
	return ExitOK
}

// logDataMax is how much of a record's data a log line shows.
const logDataMax = 160

// logLine is one record as `log` prints it: seq, time, type, where (stage
// visit, attempt or effect, or "-"), the actor when it is not the system,
// and the start of the data.
func logLine(r journal.Record) string {
	where := "-"
	switch {
	case r.Effect != "":
		where = r.Effect
	case r.Attempt > 0:
		where = engine.AttemptID(r.Stage, r.Visit, r.Attempt)
	case r.Stage != "":
		where = engine.VisitID(r.Stage, r.Visit)
	}
	var data bytes.Buffer
	if json.Compact(&data, r.Data) != nil {
		data.Reset()
		data.Write(r.Data)
	}
	d := data.String()
	if len(d) > logDataMax {
		n := logDataMax
		for n > 0 && !utf8.RuneStart(d[n]) {
			n--
		}
		d = d[:n] + "…"
	}
	line := fmt.Sprintf("%d %s %s %s", r.Seq, r.TS.UTC().Format("2006-01-02T15:04:05.000000Z"), r.Type, where)
	if r.Actor.Kind != "system" && r.Actor.Kind != "" {
		line += " by=" + r.Actor.Principal
		if r.Actor.Via != "" {
			line += " via=" + r.Actor.Via
		}
	}
	return line + " " + d
}

// sumCounts adds up counts.
func sumCounts(counts map[string]int) int {
	n := 0
	for _, k := range counts {
		n += k
	}
	return n
}
