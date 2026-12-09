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

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
)

// verifyCmd is `jackstay verify`: the checks of design appendix A, "What
// `jackstay verify` checks", for one run or for every run the ledger
// created. It prints one line per run ("<run> ok  …" or "<run> FAIL …",
// naming the first bad record) and a "note" line for what it could not or
// need not hold against the run: a deleted blob (allowed, so not tampering),
// commits not checked because the repository is not at hand. It exits 1 if
// anything failed.
//
// --repo names the repository to check commits in, instead of the path the
// journal records; --ref names another ref (a pushed branch, say) whose
// commits are held against the journal as the run's branch is.
func verifyCmd(c *cmd, args []string) int {
	fs := c.flags()
	repoFlag := fs.String("repo", "", "")
	refFlag := fs.String("ref", "", "")
	pos, err := c.parse(fs, args)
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
		v := &verifier{home: c.env.Home, run: lr.ID, blobs: blob.New(c.env.Home), checked: map[string]bool{},
			repoFlag: *repoFlag, refFlag: *refFlag}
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
	// repoFlag and refFlag are verify's --repo and --ref.
	repoFlag, refFlag string
	blobs             *blob.Store
	checked           map[string]bool // blob digests already checked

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
	// 3: replay. A record of a type this version does not know is skipped,
	// with a note.
	for _, r := range v.recs {
		var s engine.RunState
		var err error
		if engine.IsKnownType(r.Type) {
			s, err = engine.Evolve(v.state, r)
		} else if s, err = engine.Skip(v.state, r); err == nil {
			v.note("%s", skipNote(r))
		}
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

// refKind is how a blob reference field is written and checked.
type refKind int

const (
	// refBlob is a {"sha256","size"} object.
	refBlob refKind = iota
	// refManifest is a refBlob whose blob is a gate manifest; the
	// references inside it are checked too (manifestFields).
	refManifest
	// refDigest is a bare lowercase hex SHA-256 string with no size.
	refDigest
)

// refField is one blob reference field: a dotted path into the data, where
// "*" stands for every value of a map.
type refField struct {
	path string
	kind refKind
}

// blobFields lists, per event type, the fields of its data that the event
// schema (engine/event.go) defines as blob references. Nothing else in a
// record is read as one: free-form data (a note, a comment, an agent's
// structured output or tool arguments) may hold anything, and a look-alike
// reference there is not a citation. TestBlobFieldsMatchEventSchema walks
// every payload type Evolve decodes (engine.PayloadType) and fails when a
// blob.Ref field is missing here; keep refDigest fields (bare digests, which
// the schema types only as strings) in step by hand.
var blobFields = map[string][]refField{
	engine.EventRunCreated: {{"workflow_blob", refBlob}, {"env_digest", refDigest}, {"files.*", refDigest}},
	engine.EventAttemptRequested: {{"spec.artifacts.*", refBlob}, {"spec.prompt", refDigest}, {"spec.preamble", refDigest},
		{"spec.script", refDigest}, {"spec.resume_prompt", refDigest}, {"prompt", refDigest}, {"preamble", refDigest},
		{"resume_prompt", refDigest}, {"spec.feedback", refDigest}, {"feedback", refDigest}},
	engine.EventAttemptExited:        {{"stdout", refBlob}, {"stderr", refBlob}},
	engine.EventAttemptToolRequested: {{"args_blob", refBlob}, {"content_blob", refBlob}},
	engine.EventGateOpened:           {{"subject.manifest", refManifest}},
	engine.EventEffectRequested: {{"params.results.*.stdout", refBlob}, {"params.artifacts.*", refBlob},
		{"params.feedback.output", refBlob}},
	engine.EventEffectSucceeded: {{"result.manifest", refManifest}, {"result.digest", refDigest},
		{"result.prompt", refDigest}},
	engine.EventArtifactRecorded: {{"blob", refBlob}},
}

// manifestFields lists the blob reference fields of a gate manifest
// (effects.Manifest); the same test ties it to that struct.
var manifestFields = []refField{
	{"artifacts.*", refBlob},
	{"diff.patch", refBlob},
	{"results.*.stdout", refBlob},
}

// recordBlobs checks every blob r cites in the fields blobFields lists for
// its type, and, inside a manifest that is intact, the blobs the manifest
// cites.
func (v *verifier) recordBlobs(r journal.Record) string {
	fields := blobFields[r.Type]
	if len(fields) == 0 {
		return ""
	}
	var data any
	if err := json.Unmarshal(r.Data, &data); err != nil {
		return fmt.Sprintf("%s: record seq %d (%s): data: %v", v.file(), r.Seq, r.Type, err)
	}
	return v.checkFields(data, fields, fmt.Sprintf("record seq %d (%s)", r.Seq, r.Type))
}

// checkFields checks the references fields name in data.
func (v *verifier) checkFields(data any, fields []refField, cite string) string {
	for _, f := range fields {
		for _, x := range lookup(data, strings.Split(f.path, ".")) {
			if p := v.checkField(x, f, cite); p != "" {
				return p
			}
		}
	}
	return ""
}

// checkField checks one reference field's value x.
func (v *verifier) checkField(x any, f refField, cite string) string {
	if x == nil {
		return ""
	}
	if f.kind == refDigest {
		s, ok := x.(string)
		if !ok || !isHex64(s) {
			return fmt.Sprintf("%s: %s is %v, not a SHA-256 digest", cite, f.path, x)
		}
		return v.checkDigest(s, cite)
	}
	m, _ := x.(map[string]any)
	ref, ok := asRef(m)
	if !ok {
		return fmt.Sprintf("%s: %s is not a blob reference", cite, f.path)
	}
	raw, p := v.checkRef(ref, cite)
	if p != "" || raw == nil || f.kind != refManifest {
		return p
	}
	var man any
	if json.Unmarshal(raw, &man) != nil {
		return fmt.Sprintf("manifest blob %s cited by %s is not JSON", ref.SHA256, cite)
	}
	return v.checkFields(man, manifestFields, "manifest "+ref.SHA256+" cited by "+cite)
}

// lookup returns the values at path in x; "*" matches every value of a map,
// in key order. A path that is not there gives nothing.
func lookup(x any, path []string) []any {
	if len(path) == 0 {
		return []any{x}
	}
	m, ok := x.(map[string]any)
	if !ok {
		return nil
	}
	if path[0] != "*" {
		next, ok := m[path[0]]
		if !ok {
			return nil
		}
		return lookup(next, path[1:])
	}
	var out []any
	for _, k := range sortedKeys(m) {
		out = append(out, lookup(m[k], path[1:])...)
	}
	return out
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
// effect recorded exists and binds to the run as the commit reconcile
// (gitws.Commit) requires: its committer is gitws.CommitterName, and its
// Jackstay-Run, Jackstay-Stage and Jackstay-Effect trailers name the run, the
// effect's stage and the effect, and Jackstay-Journal names one of the
// effect's effect.requested records.
//
// It then walks the run's branch from the base commit, and --ref if given:
// every commit there whose Jackstay-Run trailer names the run must name, in
// Jackstay-Journal, an effect.requested record of the journal. A branch
// commit the journal does not know means the two disagree: the journal was
// rewritten after the commit was made, or the commit was forged.
func (v *verifier) commitsCheck() string {
	repo := v.state.Created.Repo
	if v.repoFlag != "" {
		repo = v.repoFlag
		if _, err := gitws.RepoRoot(repo); err != nil {
			return fmt.Sprintf("--repo %s: not a git repository", repo)
		}
	}
	if repo == "" {
		return ""
	}
	if _, err := gitws.RepoRoot(repo); err != nil {
		v.note("commits not checked: the repository %s is not at hand (pass --repo)", repo)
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
	// A run's branch that is gone was deleted by jackstay clean (or by
	// hand): git may then have collected the commits only it held, so a
	// missing one is not checked rather than taken for tampering.
	branch := v.state.Created.Branch
	gone := false
	if branch != "" {
		_, err := gitRead(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
		if gone, err = branchGone(err); err != nil {
			return fmt.Sprintf("cannot read the branch %s in %s: %v", branch, repo, err)
		}
	}
	cleaned := 0
	for _, id := range sortedKeys(v.state.Effects) {
		e := v.state.Effects[id]
		if e.Spec.Kind != engine.EffectCommit || e.Status != engine.EffectStatusSucceeded || e.Result.Empty || e.Result.SHA == "" {
			continue
		}
		sha, at := e.Result.SHA, fmt.Sprintf("record seq %d (effect.succeeded of %s)", succeeded[id], id)
		typ, err := gitRead(ctx, repo, "cat-file", "-t", sha)
		if (err != nil || typ != "commit") && gone {
			cleaned++
			continue
		}
		if err != nil || typ != "commit" {
			return fmt.Sprintf("commit %s recorded by %s is not in %s", sha, at, repo)
		}
		tr, err := readTrailers(ctx, repo, sha)
		if err != nil {
			return fmt.Sprintf("commit %s recorded by %s: %v", sha, at, err)
		}
		cn, err := gitRead(ctx, repo, "log", "-1", "--format=%cn", sha, "--")
		if err != nil {
			return fmt.Sprintf("commit %s recorded by %s: %v", sha, at, err)
		}
		switch {
		case cn != gitws.CommitterName:
			return fmt.Sprintf("commit %s recorded by %s: its committer is %q, not %q", sha, at, cn, gitws.CommitterName)
		case !slices.Contains(e.RequestedHashes, tr[gitws.TrailerJournal]):
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer %q names none of %s's effect.requested records",
				sha, at, gitws.TrailerJournal, tr[gitws.TrailerJournal], id)
		case tr[gitws.TrailerEffect] != id:
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer is %q", sha, at, gitws.TrailerEffect, tr[gitws.TrailerEffect])
		case tr[gitws.TrailerRun] != v.run:
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer is %q", sha, at, gitws.TrailerRun, tr[gitws.TrailerRun])
		case tr[gitws.TrailerStage] != e.Stage:
			return fmt.Sprintf("commit %s recorded by %s: its %s trailer is %q, not %q", sha, at, gitws.TrailerStage, tr[gitws.TrailerStage], e.Stage)
		}
		v.commits++
	}
	if cleaned > 0 {
		v.note("%s not checked: the branch %s is gone (jackstay clean deletes it), and git no longer has them", plural(cleaned, "commit"), branch)
	}
	return v.walkRefs(ctx, repo)
}

// branchGone reads the error of `git rev-parse --verify --quiet <ref>`: the
// ref is gone only when git exits 1 (it does not exist); any other failure
// (git missing, a repository it cannot read, a timeout) is returned, so a
// run's missing commits are never skipped on the strength of it.
func branchGone(err error) (bool, error) {
	if err == nil {
		return false, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

// walkRefs is the second half of commitsCheck: the commits on the run's
// branch, and on --ref, that claim the run.
func (v *verifier) walkRefs(ctx context.Context, repo string) string {
	requested := map[string]string{} // effect.requested hash -> effect
	for _, r := range v.recs {
		if r.Type == engine.EventEffectRequested {
			requested[r.Hash] = r.Effect
		}
	}
	base := v.state.Created.BaseCommit
	var refs []string
	if b := v.state.Created.Branch; b != "" {
		ref := "refs/heads/" + b
		_, err := gitRead(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		switch gone, err := branchGone(err); {
		case err != nil:
			return fmt.Sprintf("cannot read the branch %s in %s: %v", b, repo, err)
		case gone:
			v.note("branch %s not found in %s: its commits were not walked", b, repo)
		default:
			refs = append(refs, ref)
		}
	}
	if v.refFlag != "" {
		if strings.HasPrefix(v.refFlag, "-") {
			return fmt.Sprintf("--ref %q: not a ref", v.refFlag)
		}
		if _, err := gitRead(ctx, repo, "rev-parse", "--verify", "--quiet", v.refFlag+"^{commit}"); err != nil {
			return fmt.Sprintf("--ref %s: no such commit in %s", v.refFlag, repo)
		}
		refs = append(refs, v.refFlag)
	}
	for _, ref := range refs {
		rng := ref
		if base != "" {
			rng = base + ".." + ref
		}
		out, err := gitRead(ctx, repo, "rev-list", rng, "--")
		if err != nil {
			return fmt.Sprintf("walking %s: %v", ref, err)
		}
		for _, sha := range strings.Fields(out) {
			tr, err := readTrailers(ctx, repo, sha)
			if err != nil {
				return fmt.Sprintf("commit %s on %s: %v", sha, ref, err)
			}
			if tr[gitws.TrailerRun] != v.run {
				continue
			}
			h := tr[gitws.TrailerJournal]
			eff, ok := requested[h]
			switch {
			case !ok:
				return fmt.Sprintf("commit %s on %s claims run %s, but its %s trailer %q is not in the journal: the journal and the branch disagree",
					sha, ref, v.run, gitws.TrailerJournal, h)
			case tr[gitws.TrailerEffect] != eff:
				return fmt.Sprintf("commit %s on %s: its %s trailer is %q, but the journal record it names requested %s",
					sha, ref, gitws.TrailerEffect, tr[gitws.TrailerEffect], eff)
			}
		}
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
		return "", fmt.Errorf("cli: git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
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
