package runner

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/workflow"
)

// RunnerCodex is the Codex CLI's runner name, as workflow files write it.
const RunnerCodex = workflow.RunnerCodex

// CodexBin is the name of the Codex CLI's executable.
const CodexBin = "codex"

// CodexToolTimeoutSec is how long Codex waits for one call to jackstay's
// tool server (mcp_servers.jackstay.tool_timeout_sec): over the longest
// jackstay_ask_human waits for an answer (mcp.MaxWaitSeconds, 600), so
// that the tool server, not Codex, ends a wait.
const CodexToolTimeoutSec = 900

// codexProfile is the name of the permissions profile a sandboxed turn
// defines and selects.
const codexProfile = "jackstay"

// Codex is the Runner of the Codex CLI: `codex exec --json`, isolated from
// the user's personal setup and sandboxed per the stage's access (design
// appendix G).
type Codex struct {
	exe string
}

// NewCodex returns the Codex CLI's runner. exe is the jackstay executable
// Codex starts as its tool server (`exe mcp --attempt-dir <attempt>`).
func NewCodex(exe string) *Codex { return &Codex{exe: exe} }

// Name returns RunnerCodex.
func (c *Codex) Name() string { return RunnerCodex }

// Capabilities returns Codex's row of the capability table: a thread can
// be resumed and its shell is sandboxed. Its thread ID is known only once
// it reports it, it reports tokens but no cost, and it cannot stop itself
// at a budget.
func (c *Codex) Capabilities() Capabilities {
	caps, _ := CapabilitiesOf(RunnerCodex)
	return caps
}

// codexIsolationFlags keep the user's personal Codex setup out of an
// invocation (spike, 2026-12-05): no config.toml and no execpolicy rules;
// no plugins, apps, hooks, memories or skills (--ignore-user-config drops
// none of them); no login shell, which would source the user's dotfiles;
// no shell snapshot, which is taken from the user's login shell and kept
// under ~/.codex, which the sandboxed shell may not read; and only the
// core variables in the shell's environment, plus JACKSTAY_AGENT=1, which
// the shim sets for Codex but "core" would drop, so that the CLI refuses
// decisions in the agent's shell too (advisory: the trust model).
var codexIsolationFlags = []string{
	"--json", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check",
	"--disable", "plugins", "--disable", "apps", "--disable", "hooks", "--disable", "memories",
	"--disable", "remote_plugin", "--disable", "plugin_discovery_prefetch", "--disable", "skill_search",
	"--disable", "shell_snapshot",
	"-c", "skills.include_instructions=false", "-c", "skills.bundled.enabled=false",
	"-c", "allow_login_shell=false", "-c", "shell_environment_policy.inherit=" + tomlString("core"),
	"-c", "shell_environment_policy.set.JACKSTAY_AGENT=" + tomlString("1"),
}

// codexWorktreeConfig are the worktree entries Codex reads configuration
// from (project config, hooks, rules, agents, skills, plugin
// marketplaces): Preflight refuses them, and the sandbox keeps the agent
// from creating them.
var codexWorktreeConfig = []string{".codex", ".agents"}

// Launch returns Codex's command line for t (design appendix G):
//
//	<exe> exec <isolation> -C <worktree> <sandbox> [-m <model>]
//	  [-c model_reasoning_effort="<effort>"] <tool server> -
//
// and, to resume the thread t.Session,
//
//	<exe> exec -C <worktree> [-s danger-full-access] resume <isolation>
//	  <sandbox profile> [-m …] [-c model_reasoning_effort=…] <tool server>
//	  <thread> -
//
// with the prompt on stdin (`resume` has no -C or -s of its own). <exe> is
// t.Exe, the absolute path the run resolved when it was created. A turn
// with Resume continues t.Session, the thread the agent reported; any
// other starts a new thread, whose ID Codex chooses.
//
// The sandbox of access write and read is a permissions profile, not
// `-s`: Codex's sandbox modes cannot deny reads, and `-s` selects them
// over any profile. The profile ("jackstay") extends the built-in
// :workspace (the worktree and temporary space writable, the rest
// read-only) or, for read, :read-only, and adds a filesystem table that
// makes the run's temporary directory (Turn.TempDir) writable, keeps
// read-only the repository's common git directory, the worktree's
// .git (its gitfile) and its .codex and .agents; denies reading the home
// secrets (homeSecrets, each where it is named and where its links lead)
// and the whole data directory; and gives the worktree back when it lies
// strictly inside the data directory. network.enabled follows the stage's
// network. Access full is `-s danger-full-access`: no sandbox.
//
// The tool server is given in -c overrides, with every tool approved
// (exec refuses each call otherwise) and a call timeout of
// CodexToolTimeoutSec. Every string in a -c value is written as a TOML
// basic string. A budget is not passed: Codex cannot cap itself.
//
// Launch is pure: the same turn gives the same argv. A turn it cannot make
// safe is an error: a directory or executable that is not absolute, a
// resume whose thread is not a lowercase UUID, a new thread with a session
// (Codex takes none), an unknown access or network, a model or effort
// that looks like an option, the shell allow-list mode (Codex has its own
// sandbox), and, for a sandboxed turn, a path the filesystem table would
// read as a glob pattern.
func (c *Codex) Launch(t Turn) (Launch, error) {
	if err := c.check(t); err != nil {
		return Launch{}, err
	}
	var sandbox, mode []string
	if t.Policy.Access == workflow.AccessFull {
		mode = []string{"-s", "danger-full-access"}
	} else {
		table, err := codexFilesystem(t)
		if err != nil {
			return Launch{}, err
		}
		extends := ":workspace"
		if t.Policy.Access == workflow.AccessRead {
			extends = ":read-only"
		}
		key := "permissions." + codexProfile
		sandbox = []string{
			"-c", "default_permissions=" + tomlString(codexProfile),
			"-c", key + ".extends=" + tomlString(extends),
			"-c", key + ".filesystem=" + table,
			"-c", key + ".network.enabled=" + strconv.FormatBool(t.Policy.Network == workflow.NetworkOn),
		}
	}
	var rest []string
	if t.Model != "" {
		rest = append(rest, "-m", t.Model)
	}
	if t.Effort != "" {
		rest = append(rest, "-c", "model_reasoning_effort="+tomlString(t.Effort))
	}
	rest = append(rest,
		"-c", "mcp_servers.jackstay.command="+tomlString(c.exe),
		"-c", "mcp_servers.jackstay.args="+tomlArray("mcp", "--attempt-dir", t.AttemptDir),
		"-c", "mcp_servers.jackstay.default_tools_approval_mode="+tomlString("approve"),
		"-c", "mcp_servers.jackstay.tool_timeout_sec="+strconv.Itoa(CodexToolTimeoutSec))

	argv := []string{t.Exe, "exec"}
	if t.Resume {
		argv = append(argv, "-C", t.Workdir)
		argv = append(argv, mode...)
		argv = append(argv, "resume")
		argv = append(argv, codexIsolationFlags...)
		argv = append(argv, sandbox...)
		argv = append(argv, rest...)
		argv = append(argv, t.Session, "-")
	} else {
		argv = append(argv, codexIsolationFlags...)
		argv = append(argv, "-C", t.Workdir)
		argv = append(argv, mode...)
		argv = append(argv, sandbox...)
		argv = append(argv, rest...)
		argv = append(argv, "-")
	}
	return Launch{Argv: argv, Interrupt: syscall.SIGINT}, nil
}

// check refuses a turn Launch cannot make safe.
func (c *Codex) check(t Turn) error {
	for _, d := range []struct{ p, what string }{
		{t.AttemptDir, "attempt directory"}, {t.Workdir, "working directory"},
		{t.GitCommonDir, "repository's git directory"}, {t.DataDir, "data directory"}, {t.HomeDir, "home directory"},
	} {
		if d.p == "" || !filepath.IsAbs(d.p) {
			return fmt.Errorf("runner: codex: the %s %q is not an absolute path", d.what, d.p)
		}
		if err := codexText(d.what, d.p); err != nil {
			return err
		}
	}
	if !filepath.IsAbs(t.Exe) {
		return fmt.Errorf("runner: codex: the executable %q is not an absolute path resolved when the run was created", t.Exe)
	}
	if err := codexText("tool server", c.exe); err != nil {
		return err
	}
	switch {
	case t.Resume && t.Session == "":
		return errors.New("runner: codex: the turn resumes no thread")
	case t.Resume && !uuidRE.MatchString(t.Session):
		return fmt.Errorf("runner: codex: thread %q is not a lowercase UUID", t.Session)
	case !t.Resume && t.Session != "":
		return fmt.Errorf("runner: codex: a new thread's ID cannot be chosen (session %q): Codex reports it", t.Session)
	case t.Policy.Access != workflow.AccessRead && t.Policy.Access != workflow.AccessWrite && t.Policy.Access != workflow.AccessFull:
		return fmt.Errorf("runner: codex: unknown access %q", t.Policy.Access)
	case t.Policy.Network != "" && t.Policy.Network != workflow.NetworkOff && t.Policy.Network != workflow.NetworkOn:
		return fmt.Errorf("runner: codex: unknown network %q", t.Policy.Network)
	case strings.HasPrefix(t.Model, "-"):
		return fmt.Errorf("runner: codex: model %q looks like an option", t.Model)
	case strings.HasPrefix(t.Effort, "-"):
		return fmt.Errorf("runner: codex: effort %q looks like an option", t.Effort)
	}
	if err := codexText("model", t.Model); err != nil {
		return err
	}
	if err := codexText("effort", t.Effort); err != nil {
		return err
	}
	if t.TempDir != "" {
		if err := CheckTempDir(t.TempDir, t.DataDir, t.HomeDir, t.GitCommonDir, t.Workdir); err != nil {
			return fmt.Errorf("runner: codex: %w", err)
		}
	}
	if t.Policy.ShellAllowList {
		return errors.New("runner: codex: the shell allow-list mode is not supported: Codex's own sandbox holds its shell")
	}
	return nil
}

// codexText refuses text that cannot be an argument or a TOML string: a
// NUL or invalid UTF-8.
func codexText(what, s string) error {
	switch {
	case strings.ContainsRune(s, 0):
		return fmt.Errorf("runner: codex: the %s %q holds a NUL", what, s)
	case !utf8.ValidString(s):
		return fmt.Errorf("runner: codex: the %s %q is not valid UTF-8", what, s)
	}
	return nil
}

// The accesses of a filesystem entry, the strictest last.
const (
	codexWrite = "write"
	codexRead  = "read"
	codexDeny  = "deny"
)

// codexFilesystem is the filesystem table of a sandboxed turn's profile,
// as a TOML inline table (-c splits its key at every dot, so a path
// cannot be a key of the override itself): path = access, in the order
// the paths are first named. A path named more than once keeps the
// strictest access, since a table may not repeat a key. Codex reads a
// path holding *, ?, [ or { as a glob pattern, so such a path is refused,
// as is one that is not absolute.
func codexFilesystem(t Turn) (string, error) {
	var paths []string
	access := map[string]string{}
	var bad error
	add := func(p, a string) {
		switch {
		case bad != nil:
			return
		case !filepath.IsAbs(p):
			bad = fmt.Errorf("runner: codex: the sandbox path %q is not an absolute path", p)
			return
		case strings.ContainsAny(p, "*?[]{}"):
			bad = fmt.Errorf("runner: codex: the sandbox path %q holds a character Codex reads as a glob pattern (one of *?[]{}), so it cannot be named exactly; rename it, or move what it names", p)
			return
		}
		if err := codexText("sandbox path", p); err != nil {
			bad = err
			return
		}
		old, ok := access[p]
		if !ok {
			paths = append(paths, p)
		}
		if !ok || old == codexWrite || old == codexRead && a == codexDeny {
			access[p] = a
		}
	}
	// The run's temp space, writable in both profiles: :read-only has
	// none (a read-only reviewer could not run go test, seen live).
	if t.TempDir != "" {
		add(t.TempDir, codexWrite)
	}
	add(t.GitCommonDir, codexRead)
	add(filepath.Join(t.Workdir, ".git"), codexRead)
	for _, name := range codexWorktreeConfig {
		add(filepath.Join(t.Workdir, name), codexRead)
	}
	// Each where it is named and, when a link leads elsewhere, where it
	// leads, and then where each link found inside it leads. Nothing is
	// read back: Codex's shell needs nothing from ~/.codex.
	for _, p := range homeSecrets {
		for _, q := range homePaths(t, p, false) {
			add(q, codexDeny)
		}
	}
	// The whole data directory, so that what it gains later is denied
	// too; the stage's own worktree, when it lies inside, is given back.
	// Never the data directory itself, which would give it all back.
	add(t.DataDir, codexDeny)
	if t.Workdir != t.DataDir && within(t.Workdir, t.DataDir) {
		if t.Policy.Access == workflow.AccessRead {
			add(t.Workdir, codexRead)
		} else {
			add(t.Workdir, codexWrite)
		}
	}
	if bad != nil {
		return "", bad
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, p := range paths {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(tomlString(p))
		b.WriteByte('=')
		b.WriteString(tomlString(access[p]))
	}
	b.WriteByte('}')
	return b.String(), nil
}

// tomlString writes s as a TOML basic string: quoted, with the quote, the
// backslash and every control character escaped. s must be valid UTF-8.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlArray writes items as a TOML array of basic strings.
func tomlArray(items ...string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = tomlString(s)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}
