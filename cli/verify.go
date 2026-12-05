package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jackstay-run/jackstay/engine"
	"github.com/jackstay-run/jackstay/internal/blob"
	"github.com/jackstay-run/jackstay/internal/gitws"
	"github.com/jackstay-run/jackstay/internal/journal"
)

// verifyCmd is `jackstay verify`: the checks of design appendix A, "What
// `jackstay verify` checks", for one run or for every run the ledger
// created. It prints one line per run ("<run> ok  …" or "<run> FAIL …",
// naming the first bad record) and a "note" line for what it could not or
// need not hold against the run: a deleted blob (allowed, so not tampering),
// commits not checked because the repository is not at hand. It exits 1 if
// anything failed.
func verifyCmd(c *cmd, args []string) int {
	pos, err := c.parse(c.flags(), args)
	if err != nil || len(pos) > 1 {
		return c.usage("%v", orExtra(err, pos))
	}
	l, err := readLedger(c.env.Home)
	if err != nil {
		c.out("ledger.log FAIL %v", err)
		return ExitError
	}
	c.out("ledger.log ok  %d records", l.Records)
	runs := l.Runs
	if len(pos) == 1 {
		lr, err := l.resolve(pos[0])
		if err != nil {
			return c.fail("%v", err)
		}
		runs = []*ledgerRun{lr}
	}
	code := ExitOK
	for _, lr := range runs {
		v := &verifier{home: c.env.Home, run: lr.ID, blobs: blob.New(c.env.Home), checked: map[string]bool{}}
		problem := v.verify()
		for _, n := range v.notes {
			c.out("%s note %s", lr.ID, n)
		}
		if problem != "" {
			c.out("%s FAIL %s", lr.ID, problem)
			code = ExitError
			continue
		}
		c.out("%s ok  %s", lr.ID, v.summary())
	}
	return code
}

// verifier checks one run.
type verifier struct {
	home, run string
	blobs     *blob.Store
	checked   map[string]bool // blob digests already checked

	report  journal.VerifyReport
	recs    []journal.Record
	state   engine.RunState
	notes   []string
	nBlobs  int
	commits int
	repoOK  bool
}

// summary is the "ok" line's detail.
func (v *verifier) summary() string {
	seal := "open"
	if v.report.Sealed {
		seal = "sealed"
	}
	commits := "commits not checked"
	if v.repoOK {
		commits = plural(v.commits, "commit")
	}
	return fmt.Sprintf("%s, %s, %s, %s, %s", plural(int(v.report.Records), "record"), plural(v.report.Anchors, "anchor"),
		seal, plural(v.nBlobs, "blob"), commits)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (v *verifier) note(format string, args ...any) {
	v.notes = append(v.notes, fmt.Sprintf(format, args...))
}

// file is the run journal's name as verify reports it.
func (v *verifier) file() string { return "runs/" + v.run + "/events.log" }

// verify runs the checks in order and returns the first failure, or "".
func (v *verifier) verify() string {
	// 1, 2: frames, chain, genesis, anchors, seal.
	rep, err := journal.Verify(v.home, v.run)
	v.report = rep
	switch {
	case err != nil && rep.Problem != "":
		return rep.Problem
	case errors.Is(err, fs.ErrNotExist):
		v.note("%s has not been written yet", v.file())
		return ""
	case err != nil:
		return err.Error()
	}
	if rep.Pending > 0 {
		v.note("%s ends with %d bytes of a record being written", v.file(), rep.Pending)
	}
	if p := v.readRecords(); p != "" {
		return p
	}
	// 3: replay.
	for _, r := range v.recs {
		s, err := engine.Evolve(v.state, r)
		if err != nil {
			return fmt.Sprintf("%s: record seq %d (%s) is not a legal transition: %v", v.file(), r.Seq, r.Type, err)
		}
		v.state = s
	}
	// 4: blobs.
	for _, r := range v.recs {
		if p := v.recordBlobs(r); p != "" {
			return p
		}
	}
	// 5: gate subjects.
	if p := v.gates(); p != "" {
		return p
	}
	// 6: commits.
	return v.commitsCheck()
}

// readRecords reads the run's records, with the root from the ledger.
func (v *verifier) readRecords() string {
	l, err := readLedger(v.home)
	if err != nil {
		return err.Error()
	}
	got, err := l.resolve(v.run)
	if err != nil {
		return err.Error()
	}
	rv, err := got.open(v.home)
	if err != nil {
		return err.Error()
	}
	v.recs = rv.Records
	return ""
}

// recordBlobs checks every blob r cites: any object in its data with a
// 64-hex "sha256" and a "size", the "sha256:<hex>" of an env_digest, and,
// inside a manifest that is intact, the blobs the manifest cites.
func (v *verifier) recordBlobs(r journal.Record) string {
	var data any
	if err := json.Unmarshal(r.Data, &data); err != nil {
		return fmt.Sprintf("%s: record seq %d (%s): data: %v", v.file(), r.Seq, r.Type, err)
	}
	cite := fmt.Sprintf("record seq %d (%s)", r.Seq, r.Type)
	return v.walk(data, "", cite)
}

// walk checks the blob references in x, found under key.
func (v *verifier) walk(x any, key, cite string) string {
	switch t := x.(type) {
	case map[string]any:
		if ref, ok := asRef(t); ok {
			raw, p := v.checkRef(ref, cite)
			if p != "" || raw == nil || key != "manifest" {
				return p
			}
			var m any
			if json.Unmarshal(raw, &m) != nil {
				return fmt.Sprintf("manifest blob %s cited by %s is not JSON", ref.SHA256, cite)
			}
			return v.walk(m, "", "manifest "+ref.SHA256+" cited by "+cite)
		}
		for _, k := range sortedKeys(t) {
			if k == "env_digest" {
				if s, ok := t[k].(string); ok && strings.HasPrefix(s, "sha256:") {
					if p := v.checkDigest(strings.TrimPrefix(s, "sha256:"), cite); p != "" {
						return p
					}
				}
				continue
			}
			if p := v.walk(t[k], k, cite); p != "" {
				return p
			}
		}
	case []any:
		for _, e := range t {
			if p := v.walk(e, key, cite); p != "" {
				return p
			}
		}
	}
	return ""
}

// asRef reads a blob reference out of a JSON object.
func asRef(m map[string]any) (blob.Ref, bool) {
	sha, ok1 := m["sha256"].(string)
	size, ok2 := m["size"].(float64)
	if !ok1 || !ok2 || !isHex64(sha) {
		return blob.Ref{}, false
	}
	return blob.Ref{SHA256: sha, Size: int64(size)}, true
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// checkRef checks one cited blob. A missing one is a note; one whose bytes
// differ is the problem returned. raw is its content when intact, read only
// for a manifest-sized blob.
func (v *verifier) checkRef(ref blob.Ref, cite string) (raw []byte, problem string) {
	first := !v.checked[ref.SHA256]
	v.checked[ref.SHA256] = true
	err := v.blobs.Check(ref)
	switch {
	case errors.Is(err, blob.ErrMissing):
		if first {
			v.note("missing blob %s cited by %s (deleted; a deleted blob is not tampering)", ref.SHA256, cite)
		}
		return nil, ""
	case err != nil:
		return nil, fmt.Sprintf("blob %s cited by %s does not match its digest: %v", ref.SHA256, cite, err)
	}
	if first {
		v.nBlobs++
	}
	if ref.Size > 1<<20 {
		return nil, ""
	}
	raw, err = readBlob(v.blobs, ref)
	if err != nil {
		return nil, fmt.Sprintf("blob %s cited by %s: %v", ref.SHA256, cite, err)
	}
	return raw, ""
}

// checkDigest checks a blob cited by digest alone (no size).
func (v *verifier) checkDigest(sha, cite string) string {
	if !isHex64(sha) {
		return fmt.Sprintf("%s cites %q, which is not a SHA-256 digest", cite, sha)
	}
	first := !v.checked[sha]
	v.checked[sha] = true
	f, err := v.blobs.Open(sha)
	if errors.Is(err, blob.ErrMissing) {
		if first {
			v.note("missing blob %s cited by %s (deleted; a deleted blob is not tampering)", sha, cite)
		}
		return ""
	}
	if err != nil {
		return fmt.Sprintf("blob %s cited by %s: %v", sha, cite, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Sprintf("blob %s cited by %s: %v", sha, cite, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return fmt.Sprintf("blob %s cited by %s does not match its digest: its bytes hash to %s", sha, cite, got)
	}
	if first {
		v.nBlobs++
	}
	return ""
}

// gates checks that each gate's subject digest names its manifest blob,
// and that every decision echoed that digest. (Replay already refuses a
// decision with another seen; this says it in the gate's terms.)
func (v *verifier) gates() string {
	opened := map[string]uint64{}
	for _, r := range v.recs {
		switch r.Type {
		case engine.EventGateOpened:
			var d engine.GateOpened
			json.Unmarshal(r.Data, &d)
			opened[d.Gate] = r.Seq
			if d.Subject.Manifest != nil && d.Subject.Manifest.SHA256 != d.Subject.Digest {
				return fmt.Sprintf("%s: record seq %d (gate.opened): gate %s's subject digest %s is not its manifest blob %s",
					v.file(), r.Seq, d.Gate, d.Subject.Digest, d.Subject.Manifest.SHA256)
			}
		case engine.EventGateDecided:
			var d engine.GateDecided
			json.Unmarshal(r.Data, &d)
			if g, ok := v.state.Gates[d.Gate]; !ok || g.Subject.Digest != d.Seen {
				return fmt.Sprintf("%s: record seq %d (gate.decided): gate %s was decided on %q, not on its subject (gate.opened seq %d)",
					v.file(), r.Seq, d.Gate, d.Seen, opened[d.Gate])
			}
		}
	}
	return ""
}

// commitsCheck checks, with the repository at hand, that every commit an
// effect recorded exists and carries the trailers that bind it to the run:
// Jackstay-Journal names one of the effect's effect.requested records.
func (v *verifier) commitsCheck() string {
	repo := v.state.Created.Repo
	if repo == "" {
		return ""
	}
	if _, err := gitws.RepoRoot(repo); err != nil {
		v.note("commits not checked: the repository %s is not at hand", repo)
		return ""
	}
	v.repoOK = true
	succeeded := map[string]uint64{}
	for _, r := range v.recs {
		if r.Type == engine.EventEffectSucceeded {
			succeeded[r.Effect] = r.Seq
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, id := range sortedKeys(v.state.Effects) {
		e := v.state.Effects[id]
		if e.Spec.Kind != engine.EffectCommit || e.Status != engine.EffectStatusSucceeded || e.Result.Empty || e.Result.SHA == "" {
			continue
		}
		sha, at := e.Result.SHA, fmt.Sprintf("record seq %d (effect.succeeded of %s)", succeeded[id], id)
		typ, err := gitRead(ctx, repo, "cat-file", "-t", sha)
		if err != nil || typ != "commit" {
			return fmt.Sprintf("commit %s recorded by %s is not in %s", sha, at, repo)
		}
		tr, err := readTrailers(ctx, repo, sha)
		if err != nil {
			return fmt.Sprintf("commit %s recorded by %s: %v", sha, at, err)
		}
		switch {
		case !slices.Contains(e.RequestedHashes, tr[gitws.TrailerJournal]):
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer %q names none of %s's effect.requested records",
				sha, at, gitws.TrailerJournal, tr[gitws.TrailerJournal], id)
		case tr[gitws.TrailerEffect] != id:
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer is %q", sha, at, gitws.TrailerEffect, tr[gitws.TrailerEffect])
		case tr[gitws.TrailerRun] != v.run:
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer is %q", sha, at, gitws.TrailerRun, tr[gitws.TrailerRun])
		}
		v.commits++
	}
	return ""
}

// gitReadArgs go before every git command verify runs: the harness's
// settings that keep repository config from running anything, and
// --no-replace-objects so a replace ref cannot stand in for a commit.
var gitReadArgs = []string{
	"--no-replace-objects",
	"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "gc.auto=0",
}

// gitRead runs a read-only git command in repo and returns its trimmed
// output. Variables that would point git elsewhere are dropped.
func gitRead(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(slices.Clone(gitReadArgs), args...)...)
	cmd.Dir = repo
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_REPLACE_REF_BASE":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("cli: git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// readTrailers returns the trailers of commit sha, as gitws.Trailers
// parses them.
func readTrailers(ctx context.Context, repo, sha string) (map[string]string, error) {
	if strings.HasPrefix(sha, "-") {
		return nil, fmt.Errorf("cli: invalid commit %q", sha)
	}
	out, err := gitRead(ctx, repo, "log", "-1", "--format=%(trailers:only,unfold)", sha, "--")
	if err != nil {
		return nil, err
	}
	tr := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, val, ok := strings.Cut(line, ":"); ok {
			tr[strings.TrimSpace(k)] = strings.TrimSpace(val)
		}
	}
	return tr, nil
}
