package supervisor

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
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/scrub"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// PromptFile is the name of an agent attempt's prompt in its directory:
// the preamble, then the stage's prompt. The shim gives it to the agent on
// stdin.
const PromptFile = "prompt.md"

// WarningsFile is the name, in an agent attempt's directory, of what the
// supervisor warns of about the launch (a JSON array of lines), written
// before the shim starts and absent when there is nothing: it is reported
// with the attempt's start, by a later daemon too.
const WarningsFile = "warnings.json"

// RunnerFor makes the runner of an agent attempt. script is the fake
// agent's script (nil for other runners, and when only a decoder is
// wanted, on a reattach).
type RunnerFor func(spec engine.AttemptSpec, script []byte) (runner.Runner, error)

// defaultRunners is the registry Options.Runners defaults to: the fake
// runner, run by exe, and Claude Code's and the Codex CLI's, whose tool
// server is exe.
func defaultRunners(exe string) map[string]RunnerFor {
	return map[string]RunnerFor{
		workflow.RunnerFake: func(_ engine.AttemptSpec, script []byte) (runner.Runner, error) {
			return runner.NewFake(exe, script), nil
		},
		workflow.RunnerClaude: func(engine.AttemptSpec, []byte) (runner.Runner, error) {
			return runner.NewClaude(exe), nil
		},
		workflow.RunnerCodex: func(engine.AttemptSpec, []byte) (runner.Runner, error) {
			return runner.NewCodex(exe), nil
		},
	}
}

// errNoStart marks a problem that keeps an agent attempt from ever
// starting (a blob is missing, the runner is unknown): the attempt is
// reported lost rather than tried again.
var errNoStart = errors.New("the agent cannot be started")

func noStart(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errNoStart, fmt.Sprintf(format, args...))
}

// runnerOf returns the runner of spec.
func (s *Supervisor) runnerOf(spec engine.AttemptSpec, script []byte) (runner.Runner, error) {
	mk, ok := s.opt.Runners[spec.Runner]
	if !ok {
		return nil, noStart("runner %q is not supported", spec.Runner)
	}
	r, err := mk(spec, script)
	if err != nil {
		return nil, noStart("runner %s: %v", spec.Runner, err)
	}
	return r, nil
}

// sandboxDirs fills in what a runner that sandboxes its agent needs: the
// repository's common git directory (not to be written), the data
// directory and the home directory the agent runs with (HOME in the run's
// captured environment, else this process's), under which its secrets are
// not to be read. Every sandbox path, the worktree's included, is made
// real (links resolved): the sandbox matches real paths, so a deny written
// through a link would miss. It returns what the launch should warn of: a
// home secret directory too big to search whole for links, PATH entries
// left out (below).
//
// Unless the access is full (no sandbox at all), it refuses the launch
// when what runs outside the sandbox lies where the sandboxed agent may
// write (runner.WritableAreas: the run's TMPDIR, the system temp
// directories, the data directory): the data directory itself (inbox,
// journals) in a temp directory, jackstay's own executable (the tool
// server, the shim), or the agent CLI, turn.Exe, named cli. And it
// returns, in path, the PATH to give the agent: the run's (or, when the
// run has no env.json, the one the shim would pass on, this process's)
// without the entries that lie or lead there, which the agent CLI,
// running outside its sandbox, would search for git or node; nil only
// when that PATH is empty. A PATH none of whose entries is left refuses
// the launch.
func (s *Supervisor) sandboxDirs(turn *runner.Turn, run, repo, cli string) (warnings []string, path *string, err error) {
	if repo == "" {
		return nil, nil, noStart("the attempt does not name its repository")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	common, err := gitws.CommonDir(ctx, repo)
	if err != nil {
		return nil, nil, noStart("%v", err)
	}
	// The agent CLI runs git in the worktree when it starts, outside its
	// sandbox: the gitfile must still name the run's own administrative
	// directory, and that the repository's common directory, not a git
	// directory (and config) the agent made.
	if err := gitws.CheckLinks(ctx, repo, turn.Workdir); err != nil {
		return nil, nil, noStart("the worktree's link to its git directory: %v; restore it (git worktree repair %s, run in the repository), then jackstay retry", err, turn.Workdir)
	}
	env := map[string]string{}
	err = shim.ReadJSON(envFile(s.opt.Home, run), &env)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("supervisor: %w", err)
	}
	// The PATH the agent would get: the run's, or, with no env.json, the
	// one the shim passes on from its own environment, this process's.
	basePath := env["PATH"]
	if err != nil {
		basePath = os.Getenv("PATH")
	}
	home := env["HOME"]
	if !filepath.IsAbs(home) {
		if home, err = os.UserHomeDir(); err != nil {
			return nil, nil, noStart("no home directory: %v", err)
		}
	}
	data, err := filepath.Abs(s.opt.Home)
	if err != nil {
		return nil, nil, fmt.Errorf("supervisor: %w", err)
	}
	for _, p := range []*string{&data, &home, &turn.Workdir} {
		real, err := filepath.EvalSymlinks(*p)
		if err != nil {
			return nil, nil, noStart("resolving %s for the sandbox: %v", *p, err)
		}
		*p = real
	}
	if turn.Policy.Access != workflow.AccessFull {
		tmpdir := env["TMPDIR"]
		if real, err := filepath.EvalSymlinks(tmpdir); err == nil {
			tmpdir = real
		}
		fix := "keep it outside temporary directories and jackstay's data directory"
		if err := runner.CheckNotExposed("the data directory", data, runner.WritableAreas(tmpdir, "")); err != nil {
			return nil, nil, noStart("%v; set JACKSTAY_HOME to a directory outside them (the default ~/.jackstay), or run jackstay run with a TMPDIR that does not hold it", err)
		}
		areas := runner.WritableAreas(tmpdir, data)
		exe, err := filepath.Abs(s.opt.Exe)
		if err == nil {
			err = runner.CheckNotExposed("jackstay's own executable", exe, areas)
		}
		if err != nil {
			return nil, nil, noStart("%v; install jackstay elsewhere (go install, or a release archive unpacked outside them), or %s", err, fix)
		}
		if err := runner.CheckNotExposed(cli, turn.Exe, areas); err != nil {
			return nil, nil, noStart("%v; install %s elsewhere, or %s, and start a new run", err, cli, fix)
		}
		safe, dropped := runner.SafePath(basePath, areas)
		if basePath != "" && safe == "" {
			return nil, nil, noStart("no entry of the agent's PATH (%s) is left once those a sandboxed agent may be able to write are left out (the agent CLI runs outside its sandbox and would look programs up there); run jackstay run with a PATH that holds directories outside temporary directories and jackstay's data directory", basePath)
		}
		if basePath != "" {
			path = &safe // always set: the shim would pass on its own otherwise
		}
		if len(dropped) > 0 {
			warnings = append(warnings, fmt.Sprintf("left out of the agent's PATH, since a sandboxed agent may be able to write there and the agent CLI runs outside its sandbox: %s (if the agent CLI needs a program only found there, it fails)",
				strings.Join(dropped, ", ")))
		}
	}
	// Home secrets that are links (a dotfile manager's) are denied where
	// they lead too; access: full has no sandbox, so nothing to resolve.
	var links map[string]string
	if turn.Policy.Access != workflow.AccessFull {
		var more []string
		if links, more, err = runner.ResolveHomeLinks(home); err != nil {
			return nil, nil, noStart("%v", err)
		}
		warnings = append(warnings, more...)
	}
	turn.GitCommonDir, turn.DataDir, turn.HomeDir, turn.HomeLinks = common, data, home, links
	// The run's TMPDIR is temp space the sandbox lets the agent write,
	// resolved like the rest; one that is missing, or would open the data
	// or home directory or a git directory to writes (runner.CheckTempDir),
	// is left out, and the launch says so.
	if tmp := env["TMPDIR"]; tmp != "" && turn.Policy.Access != workflow.AccessFull {
		real, err := filepath.EvalSymlinks(tmp)
		if err == nil {
			err = runner.CheckTempDir(real, data, home, common, turn.Workdir)
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("the run's TMPDIR is not writable in the agent's sandbox: %v", err))
		} else {
			turn.TempDir = real
		}
	}
	return warnings, path, nil
}

// writeWarnings puts the launch's warnings in the attempt directory dir,
// or removes what an earlier preparation left when there are none.
func writeWarnings(dir string, warnings []string) error {
	if len(warnings) == 0 {
		if err := os.Remove(filepath.Join(dir, WarningsFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("supervisor: %w", err)
		}
		return nil
	}
	if err := shim.WriteJSONAtomic(dir, WarningsFile, warnings); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	return nil
}

// started is the observation that the shim with pid claimed the attempt in
// dir, with the warnings its preparation left there if it is an agent
// attempt (only those are prepared with warnings; a command's directory is
// not read for them). Warnings that cannot be read are logged and left
// out: they do not hold up the attempt.
func (s *Supervisor) started(ref engine.AttemptRef, spec engine.AttemptSpec, dir string, pid int) engine.Observation {
	var warnings []string
	if spec.Kind != engine.AttemptKindAgent {
		return s.obs(ref, engine.Observation{Kind: engine.ObsStarted, ShimPID: pid})
	}
	if err := shim.ReadJSON(filepath.Join(dir, WarningsFile), &warnings); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.opt.Logf("supervisor: %s: its launch warnings cannot be read: %v", filepath.Base(dir), err)
		warnings = nil
	}
	return s.obs(ref, engine.Observation{Kind: engine.ObsStarted, ShimPID: pid, Warnings: warnings})
}

// readDigest returns the content of the blob with digest d.
func (s *Supervisor) readDigest(what, d string) ([]byte, error) {
	f, err := s.opt.Blobs.Open(d)
	if err != nil {
		return nil, noStart("%s: %v", what, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("supervisor: reading %s: %w", what, err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != d {
		return nil, noStart("%s: blob %s does not hold what its digest says", what, d)
	}
	return b, nil
}

// prepareAgent fills the attempt directory of an agent attempt and returns
// its launch.json: the runner's files, prompt.md (the preamble, checked
// against the journaled digest, then the prompt; for a resumed turn the
// resume prompt's blob instead), context.json, and the content of the
// artifacts the agent may read under artifacts/.
func (s *Supervisor) prepareAgent(ref engine.AttemptRef, spec engine.AttemptSpec, dir string) (shim.Launch, error) {
	if spec.Context == nil {
		return shim.Launch{}, noStart("the attempt's context was not given")
	}
	prompt, err := s.readDigest("the prompt", spec.Prompt)
	if err != nil {
		return shim.Launch{}, err
	}
	preamble := engine.Preamble(ref.Run, ref.Stage, ref.Visit, spec.Context.Intent)
	if sum := sha256.Sum256([]byte(preamble)); hex.EncodeToString(sum[:]) != spec.Preamble {
		return shim.Launch{}, noStart("the preamble's digest is %x, but the attempt names %s", sum, spec.Preamble)
	}
	var script []byte
	if spec.Script != "" {
		if script, err = s.readDigest("the fake agent's script", spec.Script); err != nil {
			return shim.Launch{}, err
		}
	}
	r, err := s.runnerOf(spec, script)
	if err != nil {
		return shim.Launch{}, err
	}
	turn := runner.Turn{AttemptDir: dir, Workdir: spec.Workdir, PromptFile: PromptFile, Session: spec.Session,
		Resume: spec.Resume, Exe: spec.Context.RunnerPath, Model: spec.Model, Effort: spec.Effort}
	if p := spec.Policy; p != nil {
		turn.Policy = runner.Policy{Access: p.Access, Network: p.Network, Shell: slices.Clone(p.Shell),
			BudgetUSD: p.BudgetUSD, SpentUSD: p.SpentUSD}
	}
	if p, ok := r.(runner.Preflighter); ok {
		if err := p.Preflight(turn); err != nil {
			return shim.Launch{}, noStart("%v", err)
		}
	}
	var warnings []string
	var path *string // the agent's PATH, set explicitly when not nil
	if r.Capabilities().NativeSandbox {
		if warnings, path, err = s.sandboxDirs(&turn, ref.Run, spec.Context.Repo, spec.Runner); err != nil {
			return shim.Launch{}, err
		}
	}
	// A budget only the agent's own reports can enforce: a runner that
	// reports no cost and takes no cap runs with it unenforced, and says
	// so.
	if c := r.Capabilities(); turn.Policy.BudgetUSD > 0 && !c.CostUSD && !c.BudgetCap {
		warnings = append(warnings, fmt.Sprintf("budget_usd %v is not enforced for this stage: %s reports no cost and cannot cap its own spending (its tokens are still counted)",
			turn.Policy.BudgetUSD, spec.Runner))
	}
	for _, w := range warnings {
		s.opt.Logf("supervisor: %s: warning: %s", filepath.Base(dir), w)
	}
	if err := writeWarnings(dir, warnings); err != nil {
		return shim.Launch{}, err
	}
	l, err := r.Launch(turn)
	if err != nil {
		return shim.Launch{}, noStart("%v", err)
	}
	for _, name := range sortedKeys(l.Files) {
		if !plainName(name) || name == PromptFile || name == mcp.ContextFile || name == WarningsFile {
			return shim.Launch{}, noStart("runner %s asks for a file named %q in the attempt directory", spec.Runner, name)
		}
		if err := writeFileAtomic(dir, name, l.Files[name]); err != nil {
			return shim.Launch{}, err
		}
	}
	// A first turn reads the preamble and the stage's prompt; a resumed
	// one only the short text that says why it is resumed, since its
	// session holds the rest.
	text := append([]byte(preamble), prompt...)
	if spec.Resume {
		if text, err = s.readDigest("the resume prompt", spec.ResumePrompt); err != nil {
			return shim.Launch{}, err
		}
	}
	if err := writeFileAtomic(dir, PromptFile, text); err != nil {
		return shim.Launch{}, err
	}
	c := mcp.Context{
		RunID: ref.Run, Stage: ref.Stage, Visit: ref.Visit, Attempt: ref.N,
		Intent: spec.Context.Intent, Workspace: spec.Workdir, Instructions: string(prompt),
		Produces: append([]string{}, spec.Produces...), Artifacts: []mcp.Artifact{}, Notes: []mcp.Note{},
		ResultSchema: map[string][]string{}, Answers: []mcp.Answer{},
	}
	for k, v := range spec.Result {
		c.ResultSchema[k] = slices.Clone(v)
	}
	for _, n := range spec.Context.Notes {
		c.Notes = append(c.Notes, mcp.Note{ID: n.ID, Stage: n.Stage, Text: n.Text})
	}
	for _, a := range spec.Context.Answers {
		c.Answers = append(c.Answers, mcp.Answer{QuestionID: a.QuestionID, Gate: a.Gate, Question: a.Question, Answer: a.Answer})
	}
	if spec.Feedback != "" {
		fb, err := s.readDigest("the feedback", spec.Feedback)
		if err != nil {
			return shim.Launch{}, err
		}
		c.Feedback = string(fb)
	}
	if len(spec.Artifacts) > 0 {
		adir := filepath.Join(dir, mcp.ArtifactsDir)
		if err := mkdirDurable(adir); err != nil {
			return shim.Launch{}, err
		}
		for _, name := range sortedKeys(spec.Artifacts) {
			ref := spec.Artifacts[name]
			if !plainName(name) {
				return shim.Launch{}, noStart("artifact name %q cannot be a file name", name)
			}
			b, err := s.opt.Blobs.ReadChecked(ref, 0)
			if err != nil {
				return shim.Launch{}, noStart("artifact %s: %v", name, err)
			}
			if err := writeFileAtomic(adir, name, b); err != nil {
				return shim.Launch{}, err
			}
			c.Artifacts = append(c.Artifacts, mcp.Artifact{Name: name, SHA256: ref.SHA256, Bytes: ref.Size})
		}
	}
	if err := mcp.WriteContext(dir, c); err != nil {
		return shim.Launch{}, fmt.Errorf("supervisor: %w", err)
	}
	id := engine.AttemptID(ref.Stage, ref.Visit, ref.N)
	env := map[string]string{"JACKSTAY_IDEMPOTENCY_KEY": id, "JACKSTAY_RUN": ref.Run}
	for k, v := range l.EnvSet {
		env[k] = v
	}
	if path != nil {
		env["PATH"] = *path
	}
	sl := shim.Launch{
		V:         shim.Version,
		Argv:      l.Argv,
		Cwd:       spec.Workdir,
		Stdin:     PromptFile,
		EnvSet:    env,
		Interrupt: signalName(l.Interrupt),
		GraceMS:   s.grace,
		MaxWallMS: wallMS(time.Duration(spec.Timeout)),
		Home:      s.opt.Home,
		Attempt:   id,
	}
	if e := envFile(s.opt.Home, ref.Run); exists(e) {
		sl.EnvFile = e
	}
	return sl, nil
}

// signalName is launch.json's name of an interrupt signal: INT, unless the
// runner asks for TERM.
func signalName(sig syscall.Signal) string {
	if sig == syscall.SIGTERM {
		return "TERM"
	}
	return "INT"
}

// plainName reports whether name is a file name with no directory part.
func plainName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// writeFileAtomic writes b to dir/name, mode 0600, through a temporary
// file that is fsynced and renamed into place, then fsyncs dir.
func writeFileAtomic(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, "."+name+".tmp*")
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("supervisor: writing %s: %w", name, err)
	}
	if err := journal.SyncDir(dir); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	return nil
}

// agentStream decodes an agent attempt's stdout as it grows, whole lines
// only, and keeps what the engine is told: the session (reported once,
// at once), the latest usage and why the turn ended.
//
// The agent writes its stdout, so nothing in it bounds a line: a poll reads
// only the bytes appended since the last one (scanned), and holds at most
// maxLine bytes of the line in progress. A longer line is dropped up to
// its newline, logged once, and folded as a raw event, so the cursor still
// moves past it.
type agentStream struct {
	path    string
	scrub   *scrub.Scrubber // what the stderr tail is scrubbed with
	dec     runner.Decoder
	off     int64 // just past the last whole line handled
	session bool  // the session was reported, or was before the cursor
	usage   engine.Usage
	turn    string
	resetAt *time.Time // with turn limit, when the agent said it resets

	maxLine  int                  // the longest line decoded, newline excluded
	logf     func(string, ...any) // where a skipped line is reported
	scanned  int64                // bytes of the file looked at so far
	pending  []byte               // the line in progress, while within maxLine
	skipping bool                 // the line in progress is over maxLine
	skipLen  int                  // its length so far, when skipping
	skipHead []byte               // its first runner.MaxRawBytes, when skipping
	lastRead int64                // bytes the last poll or replay read
	maxHeld  int                  // the most bytes pending ever held
}

// newAgentStream returns the stream of an agent attempt whose output the
// engine has ingested up to from: the decoder is fed that much again, so
// what it remembers (a session seen, a turn ended) is as before, and none
// of it is reported again.
//
// A decoder that reads times printed without a zone (Codex's) reads them in
// the zone of the run's captured TZ, not the daemon's, so a replay by
// another daemon decodes the same reset time.
func (s *Supervisor) newAgentStream(ref engine.AttemptRef, spec engine.AttemptSpec, dir string, from int64) (*agentStream, error) {
	r, err := s.runnerOf(spec, nil)
	if err != nil {
		return nil, err
	}
	dec := r.NewDecoder()
	if z, ok := r.(zonedRunner); ok {
		dec = z.NewDecoderIn(runZone(s.opt.Home, ref.Run))
	}
	a := &agentStream{path: filepath.Join(dir, shim.StdoutFile), dec: dec, maxLine: mcp.MaxLine, logf: s.opt.Logf}
	if from > 0 {
		if err := a.replay(from); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// replay feeds the decoder the stream's first from bytes, line by line under
// the same cap as poll, folding what they carry without reporting any of
// it: a session seen is not reported again, a skipped line not logged
// again. from is the end of a whole line; the stream goes on from there.
func (a *agentStream) replay(from int64) error {
	f, err := os.Open(a.path)
	if errors.Is(err, os.ErrNotExist) {
		a.off, a.scanned = from, from
		return nil
	}
	if err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	if _, err := a.scan(f, from, false); err != nil {
		return err
	}
	a.off, a.scanned = from, from
	a.pending, a.skipping, a.skipLen, a.skipHead = nil, false, 0, nil
	return nil
}

// take folds one event into what is kept, and returns the observation it
// calls for now, if any.
func (a *agentStream) take(e runner.Event) (engine.Observation, bool) {
	switch e.Kind {
	case runner.KindSessionBound:
		if !a.session {
			a.session = true
			return engine.Observation{Kind: engine.ObsSessionBound, Session: e.Session, Model: e.Model, Version: e.Version}, true
		}
	case runner.KindUsage:
		if u := e.Usage; u != nil {
			if u.Cumulative {
				a.usage = engine.Usage{}
			}
			a.usage.InputTokens += u.In + u.CacheRead + u.CacheWrite
			a.usage.OutputTokens += u.Out
			a.usage.CostUSD += u.CostUSD
		}
	case runner.KindTurnEnded:
		a.turn, a.resetAt = e.Reason, e.ResetAt
	}
	return engine.Observation{}, false
}

// poll decodes the whole lines appended since the last call and returns
// the observations they call for, and the end of the last whole line.
func (a *agentStream) poll() ([]engine.Observation, int64, error) {
	f, err := os.Open(a.path)
	if errors.Is(err, os.ErrNotExist) {
		a.lastRead = 0
		return nil, a.off, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	obs, err := a.scan(f, -1, true)
	if err != nil {
		return nil, 0, err
	}
	return obs, a.off, nil
}

// scan reads f from a.scanned up to limit (to its end if limit < 0) and
// handles each line that ends in it. report says whether the observations
// are wanted and a skipped line is logged.
func (a *agentStream) scan(f *os.File, limit int64, report bool) ([]engine.Observation, error) {
	var obs []engine.Observation
	buf := make([]byte, 64<<10)
	a.lastRead = 0
	for limit < 0 || a.scanned < limit {
		want := buf
		if limit >= 0 && limit-a.scanned < int64(len(want)) {
			want = want[:limit-a.scanned]
		}
		n, err := f.ReadAt(want, a.scanned)
		chunk, pos := want[:n], a.scanned
		a.scanned += int64(n)
		a.lastRead += int64(n)
		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, '\n')
			seg := chunk
			if i >= 0 {
				seg = chunk[:i]
			}
			a.hold(seg)
			if i < 0 {
				break
			}
			end := pos + int64(i) + 1
			for _, e := range a.line(end, report) {
				if o, ok := a.take(e); ok && report {
					obs = append(obs, o)
				}
			}
			a.off = end
			chunk, pos = chunk[i+1:], end
		}
		if n == 0 || errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("supervisor: %w", err)
		}
	}
	return obs, nil
}

// hold adds seg, newline-free, to the line in progress, or counts it once
// the line is over the cap.
func (a *agentStream) hold(seg []byte) {
	if a.skipping {
		a.skipLen += len(seg)
		return
	}
	if len(a.pending)+len(seg) <= a.maxLine {
		a.pending = append(a.pending, seg...)
		a.maxHeld = max(a.maxHeld, len(a.pending))
		return
	}
	a.skipping, a.skipLen = true, len(a.pending)+len(seg)
	head := append(a.pending, seg...)
	a.skipHead = bytes.Clone(head[:min(len(head), runner.MaxRawBytes)])
	a.pending = nil
}

// line ends the line in progress at end and returns its events.
func (a *agentStream) line(end int64, report bool) []runner.Event {
	if !a.skipping {
		ev := a.dec.Decode(a.pending, end)
		a.pending = nil
		return ev
	}
	e := runner.RawEvent(a.skipHead, end)
	e.RawLen = a.skipLen
	if report && a.logf != nil {
		a.logf("supervisor: %s: skipped a line of %d bytes ending at %d: longer than %d", a.path, a.skipLen, end, a.maxLine)
	}
	a.skipping, a.skipLen, a.skipHead = false, 0, nil
	return []runner.Event{e}
}

// finish tells the decoder how the agent ended and folds what that
// implies.
func (a *agentStream) finish(e *shim.Exit) {
	// The end of stderr.log is read here, once the agent has exited, so a
	// later daemon that finishes the same attempt reads the same text.
	exit := runner.Exit{Code: e.ExitCode, Signal: e.Signal, Error: e.Error, EndedAt: e.EndedAt,
		Stderr: stderrTail(filepath.Dir(a.path), a.scrub)}
	for _, ev := range a.dec.Finish(exit) {
		a.take(ev)
	}
}

// stderrTail returns the end of the stderr.log in the attempt directory
// dir, the last runner.MaxExitStderr bytes of it with sc's values replaced,
// or nothing when it is missing, not a regular file or unreadable: what it
// says only ever explains an exit, so it never holds one up. The bytes
// just before the tail are read too, as context, so that a value the cut
// runs through is replaced whole rather than leaving its end (sc.Tail).
func stderrTail(dir string, sc *scrub.Scrubber) string {
	f, fi, err := fsread.Open(filepath.Join(dir, shim.StderrFile))
	if err != nil {
		return ""
	}
	defer f.Close()
	off := max(fi.Size()-runner.MaxExitStderr, 0)
	ctx := min(off, int64(max(sc.MaxLen()-1, 0)))
	b, err := io.ReadAll(io.NewSectionReader(f, off-ctx, runner.MaxExitStderr+ctx))
	if err != nil {
		return ""
	}
	return string(sc.Tail(b, int(ctx)))
}

// artifactContent takes a jackstay_artifact_write's content out of its
// arguments: it stores the content as a blob and returns the arguments
// with the name alone. Arguments that do not hold a name and a string
// content are returned as they are (the engine refuses the call).
func (s *Supervisor) artifactContent(args json.RawMessage) (json.RawMessage, *blob.Ref, error) {
	var a struct {
		Name    string  `json:"name"`
		Content *string `json:"content"`
	}
	if json.Unmarshal(args, &a) != nil || a.Name == "" || a.Content == nil {
		return args, nil, nil
	}
	ref, err := s.opt.Blobs.PutBytes([]byte(*a.Content), "text/plain")
	if err != nil {
		return nil, nil, fmt.Errorf("supervisor: storing an artifact's content: %w", err)
	}
	out, err := json.Marshal(map[string]string{"name": a.Name})
	if err != nil {
		return nil, nil, fmt.Errorf("supervisor: %w", err)
	}
	return out, &ref, nil
}

// zonedRunner is a runner whose decoder reads local times in a given zone.
type zonedRunner interface {
	NewDecoderIn(loc *time.Location) runner.Decoder
}

// runZone is the zone the agents of run print local times in: that of the
// TZ in its captured environment (runner.ZoneOf), or the local zone when
// the environment cannot be read or has no TZ.
func runZone(home, run string) *time.Location {
	var vars map[string]string
	if err := shim.ReadJSON(envFile(home, run), &vars); err != nil {
		return time.Local
	}
	tz, set := vars["TZ"]
	return runner.ZoneOf(tz, set)
}
