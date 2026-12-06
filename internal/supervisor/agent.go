package supervisor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
	"github.com/ravistakumar/jackstay/workflow"
)

// PromptFile is the name of an agent attempt's prompt in its directory:
// the preamble, then the stage's prompt. The shim gives it to the agent on
// stdin.
const PromptFile = "prompt.md"

// RunnerFor makes the runner of an agent attempt. script is the fake
// agent's script (nil for other runners, and when only a decoder is
// wanted, on a reattach).
type RunnerFor func(spec engine.AttemptSpec, script []byte) (runner.Runner, error)

// defaultRunners is the registry Options.Runners defaults to: the fake
// runner, run by exe.
func defaultRunners(exe string) map[string]RunnerFor {
	return map[string]RunnerFor{
		workflow.RunnerFake: func(_ engine.AttemptSpec, script []byte) (runner.Runner, error) {
			return runner.NewFake(exe, script), nil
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
// against the journaled digest, then the prompt), context.json, and the
// content of the artifacts the agent may read under artifacts/.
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
	turn := runner.Turn{AttemptDir: dir, Workdir: spec.Workdir, PromptFile: PromptFile, Session: spec.Session, Resume: spec.Resume}
	if p := spec.Policy; p != nil {
		turn.Policy = runner.Policy{Access: p.Access, Network: p.Network, Shell: slices.Clone(p.Shell), BudgetUSD: p.BudgetUSD}
	}
	l, err := r.Launch(turn)
	if err != nil {
		return shim.Launch{}, noStart("%v", err)
	}
	for _, name := range sortedKeys(l.Files) {
		if !plainName(name) || name == PromptFile || name == mcp.ContextFile {
			return shim.Launch{}, noStart("runner %s asks for a file named %q in the attempt directory", spec.Runner, name)
		}
		if err := writeFileAtomic(dir, name, l.Files[name]); err != nil {
			return shim.Launch{}, err
		}
	}
	if err := writeFileAtomic(dir, PromptFile, append([]byte(preamble), prompt...)); err != nil {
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
type agentStream struct {
	path    string
	dec     runner.Decoder
	off     int64 // just past the last whole line decoded
	session bool  // the session was reported, or was before the cursor
	usage   engine.Usage
	turn    string
}

// newAgentStream returns the stream of an agent attempt whose output the
// engine has ingested up to from: the decoder is fed that much again, so
// what it remembers (a session seen, a turn ended) is as before, and none
// of it is reported again.
func (s *Supervisor) newAgentStream(spec engine.AttemptSpec, dir string, from int64) (*agentStream, error) {
	r, err := s.runnerOf(spec, nil)
	if err != nil {
		return nil, err
	}
	a := &agentStream{path: filepath.Join(dir, shim.StdoutFile), dec: r.NewDecoder(), off: from}
	if from > 0 {
		data, err := readPrefix(a.path, from)
		if err != nil {
			return nil, err
		}
		var sink []runner.Event
		replay := recorder{events: &sink}
		runner.Replay(replay.wrap(a.dec), data, from)
		for _, e := range sink {
			a.take(e) // a session seen is not reported again
		}
	}
	return a, nil
}

// recorder wraps a decoder to keep the events Replay throws away: the
// usage and turn end they carry still count.
type recorder struct{ events *[]runner.Event }

func (r recorder) wrap(d runner.Decoder) runner.Decoder { return recDecoder{d, r.events} }

type recDecoder struct {
	runner.Decoder
	events *[]runner.Event
}

func (d recDecoder) Decode(line []byte, off int64) []runner.Event {
	ev := d.Decoder.Decode(line, off)
	*d.events = append(*d.events, ev...)
	return ev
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
		a.turn = e.Reason
	}
	return engine.Observation{}, false
}

// poll decodes the whole lines appended since the last call and returns
// the observations they call for, and the end of the last whole line.
func (a *agentStream) poll() ([]engine.Observation, int64, error) {
	f, err := os.Open(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, a.off, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	var obs []engine.Observation
	buf := make([]byte, 64<<10)
	var pending []byte
	pos := a.off
	for {
		n, err := f.ReadAt(buf, pos)
		pending = append(pending, buf[:n]...)
		pos += int64(n)
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			a.off += int64(i) + 1
			for _, e := range a.dec.Decode(pending[:i], a.off) {
				if o, ok := a.take(e); ok {
					obs = append(obs, o)
				}
			}
			pending = pending[i+1:]
		}
		if n == 0 || errors.Is(err, io.EOF) {
			return obs, a.off, nil
		}
		if err != nil {
			return nil, 0, fmt.Errorf("supervisor: %w", err)
		}
	}
}

// finish tells the decoder how the agent ended and folds what that
// implies.
func (a *agentStream) finish(e *shim.Exit) {
	for _, ev := range a.dec.Finish(runner.Exit{Code: e.ExitCode, Signal: e.Signal, Error: e.Error}) {
		a.take(ev)
	}
}

// readPrefix returns the first n bytes of the file at path (fewer if it is
// shorter).
func readPrefix(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("supervisor: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return nil, fmt.Errorf("supervisor: %w", err)
	}
	return b, nil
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
