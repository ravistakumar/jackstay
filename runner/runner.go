// Package runner defines how jackstay drives a coding agent's CLI: how a
// turn becomes a command line, and how the agent's output stream becomes
// common events.
//
// A Runner is one kind of agent (Claude Code, Codex, or the scripted fake
// agent of this package). Its Launch turns a Turn into the argv,
// environment and files the shim needs; it is pure, so the same Turn always
// gives the same Launch. Its Decoder reads the agent's stdout one whole line
// at a time and returns Events (session bound, message, tool call and
// result, usage, turn ended, warning, raw), each carrying the byte offset of
// the end of the line that produced it, so the engine can journal how far it
// has read. A decoder never fails: a line it cannot read becomes a raw
// event. When the daemon reattaches to a running agent, Replay rebuilds a
// new decoder's state from the output already journaled, without emitting
// anything.
//
// NewClaude is Claude Code's runner: `claude -p` with its stream-json
// output, isolated from the user's personal setup and sandboxed per the
// stage's access. CapabilitiesOf says what each runner can do, for the
// engine, which decides without a runner at hand.
//
// The fake runner (NewFake, FakeMain) is a scripted stand-in for tests: no
// model, no network. It runs as `jackstay fake-agent --script FILE` and
// follows a JSON script of steps (see FakeMain).
package runner

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/jackstay/workflow"
)

// Runner is one kind of coding agent.
type Runner interface {
	// Name is the runner's name in workflow files, such as "claude".
	Name() string
	// Capabilities says what the agent can do.
	Capabilities() Capabilities
	// Probe finds the agent's binary and reports its version and login
	// mode, for jackstay doctor.
	Probe(ctx context.Context) (Probe, error)
	// Launch returns how to start the agent for t. It is pure: it reads
	// nothing and the same Turn gives the same Launch.
	Launch(t Turn) (Launch, error)
	// NewDecoder returns a decoder for one invocation's output stream.
	NewDecoder() Decoder
}

// Turn is one invocation of an agent: an attempt of an agent stage.
type Turn struct {
	// AttemptDir is the attempt directory the shim runs in; files in
	// Launch.Files are placed there.
	AttemptDir string
	// Workdir is the agent's working directory, the run's worktree.
	Workdir string
	// PromptFile is the prompt, inside AttemptDir; the shim gives it to the
	// agent on stdin.
	PromptFile string
	// Session is the agent's native session ID: chosen before launch by
	// runners with Capabilities.PresetSessionID, or, with Resume, the
	// session to resume.
	Session string
	// Resume continues Session instead of starting a new one.
	Resume bool
	// Policy is what the agent may do.
	Policy Policy
	// Model and Effort are passed to the agent when set.
	Model, Effort string
	// Hermetic is reserved for the adapters' isolation mode; nothing reads
	// it yet.
	Hermetic string

	// GitCommonDir is the repository's common git directory, which an
	// agent's sandbox must not write (design, trust model).
	GitCommonDir string
	// DataDir is jackstay's data directory (JACKSTAY_HOME), whose journal,
	// blobs, inbox and captured environments an agent's sandbox must not
	// read.
	DataDir string
	// HomeDir is the home directory the agent runs with, under which its
	// sandbox denies reading the usual secrets (~/.ssh and the like).
	HomeDir string
	// TempDir is the run's temporary directory (TMPDIR as captured when
	// the run was created, resolved), which an agent's sandbox lets it
	// write as temp space: a GOCACHE passed under it, say. Empty when there
	// is none, or when CheckTempDir refuses it (the supervisor leaves it
	// out then, with a warning).
	TempDir string
	// HomeLinks maps each of those secrets (and each path read back
	// inside them), as a path relative to HomeDir, to its real path when
	// that differs, as a dotfile manager's link makes it: the sandbox
	// denies both. Filled by ResolveHomeLinks, so that Launch reads
	// nothing.
	HomeLinks map[string]string
	// Exe is the agent's executable, an absolute path resolved when the
	// run was created (run.created runner_paths), for runners whose agent
	// is a program of the user's: it is launched as it is, never looked
	// up on a PATH the agent could have written to.
	Exe string
}

// Policy is what an agent may do in a turn: a stage's access, network,
// shell allow-list and budget.
type Policy struct {
	// Access is workflow.AccessRead, AccessWrite or AccessFull.
	Access string
	// Network is workflow.NetworkOff or NetworkOn.
	Network string
	// Shell is the workflow's shell.allow, for agents that cannot sandbox
	// their shell.
	Shell []string
	// BudgetUSD is the budget of the stage's visit, for agents that can cap
	// themselves; zero means none.
	BudgetUSD workflow.USD
	// SpentUSD is what the visit's earlier invocations cost, as they
	// reported it: an agent that caps itself gets BudgetUSD less this.
	SpentUSD float64
	// ShellAllowList holds the agent's shell to Shell instead of its own
	// sandbox, for where that sandbox cannot run. Nothing sets it yet.
	ShellAllowList bool
}

// Launch is how to start an agent: what the engine writes into launch.json
// and the attempt directory.
type Launch struct {
	// Argv is the command line; Argv[0] is the executable.
	Argv []string
	// EnvSet is added to the run's captured environment.
	EnvSet map[string]string
	// EnvPass names environment variables the runner needs from the shell
	// that ran jackstay run. Fixed per runner: captured when the run is
	// created.
	EnvPass []string
	// Files are extra files to place in the attempt directory, by name.
	Files map[string][]byte
	// Interrupt is the first signal of the shim's stop ladder.
	Interrupt syscall.Signal
}

// Decoder turns one invocation's output stream into events. It keeps state
// between lines (a session ID seen, whether the turn ended), so each
// invocation needs its own.
type Decoder interface {
	// Decode reads one whole line, without its trailing newline. off is the
	// byte offset in the stream just past the line's newline, and every
	// event returned carries it. A line Decode cannot read, or of a kind it
	// does not know, becomes a raw event: never an error, never a panic.
	Decode(line []byte, off int64) []Event
	// Finish is called once the agent has exited, with how it ended, and
	// returns any events the end implies (such as a turn that ended
	// without saying so).
	Finish(exit Exit) []Event
}

// Capabilities says what an agent can do.
type Capabilities struct {
	// PresetSessionID: the harness can choose the session ID before launch.
	PresetSessionID bool
	// Resume: a session can be continued by a later invocation.
	Resume bool
	// PermissionPrompt: the agent can ask for permission through a tool.
	PermissionPrompt bool
	// NativeSandbox: the agent can sandbox its own shell.
	NativeSandbox bool
	// CostUSD: the agent reports what an invocation cost.
	CostUSD bool
	// BudgetCap: the agent can stop itself at a budget.
	BudgetCap bool
}

// Probe is what a Runner's Probe found.
type Probe struct {
	// Path is the agent's executable.
	Path string
	// Version is the agent's version, as it reports it.
	Version string
	// Auth is how the agent is logged in, such as "subscription" or
	// "api-key"; empty when unknown.
	Auth string
	// Installed reports whether the agent was found.
	Installed bool
}

// Exit is how an agent's process ended: the decoder's view of the shim's
// exit.json, which the engine converts.
type Exit struct {
	// Code is the exit code: 128 plus the signal number for a process
	// killed by a signal, -1 for one that could not be started.
	Code int
	// Signal names the signal that killed the process, such as "KILL";
	// empty if it exited by itself.
	Signal string
	// Error says why the process could not be started.
	Error string
	// EndedAt is when the process ended, by the shim's clock; zero if
	// unknown.
	EndedAt time.Time
	// Stderr is the end of what the process wrote to its standard error,
	// at most MaxExitStderr bytes: for an agent that reports a failure
	// there and nowhere else. It is read once the process has exited, so a
	// decoder rebuilt on a reattach sees the same text.
	Stderr string
}

// MaxExitStderr caps the bytes of standard error an Exit carries.
const MaxExitStderr = 16 << 10

// Replay feeds d the whole lines of data that end at or before offset upTo
// and discards the events, to rebuild a new decoder's state when the daemon
// reattaches to a running agent: data is the stream from offset 0 and upTo
// the journaled offset. A line is whole when it ends in a newline; a partial
// line at the end is not decoded, because the agent has not finished it.
func Replay(d Decoder, data []byte, upTo int64) {
	if upTo > int64(len(data)) {
		upTo = int64(len(data))
	}
	var start int64
	for start < upTo {
		i := bytes.IndexByte(data[start:upTo], '\n')
		if i < 0 {
			return
		}
		end := start + int64(i) + 1
		d.Decode(data[start:end-1], end)
		start = end
	}
}

// CheckTempDir reports why tmp cannot be an agent's writable temp space
// (Turn.TempDir) beside the data directory data, the home directory home,
// the repository's common git directory common and the worktree workdir:
// it must be an absolute path with no character a sandbox path pattern
// could read as a glob or an escape, and must neither hold nor lie inside
// the data directory, the home (where the secrets are), the common git
// directory or the worktree's own .git, or the sandbox would let the agent
// write the journal, the inbox, the home's files or the repository (its
// hooks, say, which the user's git runs outside any sandbox). Lying inside
// matters as much as holding: a sandbox profile may let the more specific
// write entry win over a read entry for the directory around it (Codex's
// does). common and workdir may be empty. They are compared as given,
// without letter case (refusing more on a case-sensitive file system);
// the supervisor passes them resolved.
func CheckTempDir(tmp, data, home, common, workdir string) error {
	var dotGit string
	if workdir != "" {
		dotGit = filepath.Join(workdir, ".git")
	}
	switch {
	case !filepath.IsAbs(tmp):
		return fmt.Errorf("the temporary directory %q is not an absolute path", tmp)
	case strings.ContainsAny(tmp, "()*?[]{}\\\x00"):
		return fmt.Errorf("the temporary directory %q has a character a sandbox path pattern could read as a glob", tmp)
	case withinFold(data, tmp) || withinFold(tmp, data):
		return fmt.Errorf("the temporary directory %s holds or lies in the data directory %s", tmp, data)
	case withinFold(home, tmp) || withinFold(tmp, home):
		return fmt.Errorf("the temporary directory %s holds or lies in the home directory %s", tmp, home)
	case common != "" && (withinFold(common, tmp) || withinFold(tmp, common)):
		return fmt.Errorf("the temporary directory %s holds or lies in the repository's git directory %s", tmp, common)
	case dotGit != "" && (withinFold(dotGit, tmp) || withinFold(tmp, dotGit)):
		return fmt.Errorf("the temporary directory %s holds or lies in the worktree's %s", tmp, dotGit)
	}
	return nil
}
