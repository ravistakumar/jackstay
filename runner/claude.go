package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/ravistakumar/jackstay/workflow"
)

// RunnerClaude is Claude Code's runner name, as workflow files write it.
const RunnerClaude = workflow.RunnerClaude

// The files Claude's Launch places in the attempt directory: the tool
// server's configuration (--mcp-config) and the session's settings
// (--settings), sandbox included.
const (
	ClaudeMCPFile      = "claude-mcp.json"
	ClaudeSettingsFile = "claude-settings.json"
)

// ClaudeBin is the name of Claude Code's executable, found on the run's
// PATH by the shim.
const ClaudeBin = "claude"

// Claude is the Runner of Claude Code: `claude -p` with the stream-json
// output, isolated from the user's personal setup and sandboxed per the
// stage's access (design appendix G).
type Claude struct {
	exe string
}

// NewClaude returns Claude Code's runner. exe is the jackstay executable
// Claude starts as its tool server (`exe mcp --attempt-dir <attempt>`).
func NewClaude(exe string) *Claude { return &Claude{exe: exe} }

// Name returns RunnerClaude.
func (c *Claude) Name() string { return RunnerClaude }

// Capabilities returns Claude Code's row of the capability table: a preset
// session ID, resume, its own shell sandbox, a cost per invocation and a
// budget cap. It cannot route permission prompts to jackstay yet (M3).
func (c *Claude) Capabilities() Capabilities {
	caps, _ := CapabilitiesOf(RunnerClaude)
	return caps
}

// uuidRE is the form --session-id takes.
var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// claudeDisallowedRead are the tools a read-only turn may not use.
var claudeDisallowedRead = []string{"Edit", "Write", "NotebookEdit"}

// claudeHomeSecrets are the paths under the home directory a sandboxed
// shell may not read: keys and keychains, cloud, cluster, registry and
// package-index credentials, shell histories, and the agents' own logins,
// settings and transcripts (Claude's and Codex's). Claude itself runs
// outside the sandbox, so its own login still works.
var claudeHomeSecrets = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".config/gcloud", ".config/gh", ".config/git/credentials",
	".docker/config.json", ".kube", ".netrc", ".git-credentials", ".npmrc", ".pypirc", ".pgpass", ".vault-token",
	".terraform.d", ".cargo/credentials", ".cargo/credentials.toml", ".gem/credentials", ".local/share/keyrings",
	"Library/Keychains", ".bash_history", ".zsh_history", ".claude", ".claude.json", ".codex",
}

// claudeHomeReadable are what a sandboxed shell may read back inside
// claudeHomeSecrets: the shell snapshot Claude's Bash tool runs before each
// command.
var claudeHomeReadable = []string{".claude/shell-snapshots"}

// claudeSettings is claude-settings.json; the field order is the file's.
type claudeSettings struct {
	AutoMemoryEnabled bool              `json:"autoMemoryEnabled"`
	DisableAllHooks   bool              `json:"disableAllHooks"`
	Permissions       claudePermissions `json:"permissions"`
	Sandbox           claudeSandbox     `json:"sandbox"`
}

type claudePermissions struct {
	Deny []string `json:"deny"`
}

type claudeSandbox struct {
	Enabled                  bool              `json:"enabled"`
	AutoAllowBashIfSandboxed *bool             `json:"autoAllowBashIfSandboxed,omitempty"`
	AllowUnsandboxedCommands *bool             `json:"allowUnsandboxedCommands,omitempty"`
	Filesystem               *claudeFilesystem `json:"filesystem,omitempty"`
	Network                  *claudeNetwork    `json:"network,omitempty"`
}

type claudeFilesystem struct {
	DenyWrite []string `json:"denyWrite"`
	DenyRead  []string `json:"denyRead"`
	AllowRead []string `json:"allowRead"`
}

type claudeNetwork struct {
	AllowedDomains []string `json:"allowedDomains"`
}

// claudeMCP is claude-mcp.json.
type claudeMCP struct {
	MCPServers map[string]claudeMCPServer `json:"mcpServers"`
}

type claudeMCPServer struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// Launch returns Claude Code's command line for t (design appendix G):
//
//	<exe> -p --output-format stream-json --verbose
//	  --session-id <uuid> | --resume <uuid>
//	  --setting-sources= --strict-mcp-config
//	  --mcp-config <att>/claude-mcp.json --settings <att>/claude-settings.json
//	  <access> --allowedTools mcp__jackstay__*
//	  [--disallowedTools Edit Write NotebookEdit] --permission-prompts none
//	  [--max-budget-usd <left>] [--model <m>] [--effort <e>]
//
// with the prompt on stdin. <exe> is t.Exe, the absolute path the run
// resolved when it was created. The empty setting-source list loads no
// user, project or local settings (nor the project's CLAUDE.md, commands,
// skills and agents); --settings and managed settings still apply, and
// the login is not a setting. Access write is --permission-mode
// acceptEdits in the sandbox; read is --permission-mode dontAsk without the
// edit tools, in a sandbox that also denies writing the worktree; full is
// --dangerously-skip-permissions with no sandbox. The sandbox denies
// writing the repository's common git directory and the worktree's
// .claude, and reading the secrets under HomeDir and the whole data
// directory (allowRead gives back the stage's worktree when it lies
// inside), and allows network only with network on. Every turn's settings turn off
// all hooks (disableAllHooks) and deny the file tools the worktree's
// .claude (an Edit(//<worktree>/.claude/**) rule); these are a second
// layer behind Preflight, which refuses any .claude before every launch.
// The budget passed is the visit's budget less what its earlier
// invocations spent, rounded down to the cent and at least one cent.
// Auto-memory is turned off both in the settings (autoMemoryEnabled) and
// by CLAUDE_CODE_DISABLE_AUTO_MEMORY. The interrupt is SIGINT, after which
// Claude ends its turn with a result.
//
// Launch is pure: the same turn gives the same argv and bytes. A turn it
// cannot make safe (a missing directory or executable, a session that is
// not a UUID, an unknown access, the shell allow-list mode, which Claude
// does not need since it has its own sandbox) is an error.
func (c *Claude) Launch(t Turn) (Launch, error) {
	if err := checkClaudeTurn(t); err != nil {
		return Launch{}, err
	}
	att := t.AttemptDir
	argv := []string{t.Exe, "-p", "--output-format", "stream-json", "--verbose"}
	if t.Resume {
		argv = append(argv, "--resume", t.Session)
	} else {
		argv = append(argv, "--session-id", t.Session)
	}
	argv = append(argv, "--setting-sources=", "--strict-mcp-config",
		"--mcp-config", filepath.Join(att, ClaudeMCPFile), "--settings", filepath.Join(att, ClaudeSettingsFile))

	access := t.Policy.Access
	switch access {
	case workflow.AccessRead:
		argv = append(argv, "--permission-mode", "dontAsk")
	case workflow.AccessWrite:
		argv = append(argv, "--permission-mode", "acceptEdits")
	case workflow.AccessFull:
		argv = append(argv, "--dangerously-skip-permissions")
	}
	argv = append(argv, "--allowedTools", "mcp__jackstay__*")
	if access == workflow.AccessRead {
		argv = append(argv, "--disallowedTools")
		argv = append(argv, claudeDisallowedRead...)
	}
	argv = append(argv, "--permission-prompts", "none")
	if b := t.Policy.BudgetUSD; b > 0 {
		argv = append(argv, "--max-budget-usd", budgetLeft(b, t.Policy.SpentUSD).String())
	}
	if t.Model != "" {
		argv = append(argv, "--model", t.Model)
	}
	if t.Effort != "" {
		argv = append(argv, "--effort", t.Effort)
	}

	// Every turn: no hooks from any settings source, and no file tool
	// writes to the worktree's .claude, where project settings live.
	dotClaude := filepath.Join(t.Workdir, ".claude")
	settings := claudeSettings{DisableAllHooks: true,
		Permissions: claudePermissions{Deny: []string{"Edit(/" + dotClaude + "/**)"}}}
	if access != workflow.AccessFull {
		yes, no := true, false
		// The worktree's own .git (a linked worktree's gitfile) too, so
		// the agent cannot put a directory of its own in its place; git
		// in the worktree only reads it.
		fs := &claudeFilesystem{DenyWrite: []string{t.GitCommonDir, filepath.Join(t.Workdir, ".git"), dotClaude}}
		if access == workflow.AccessRead {
			fs.DenyWrite = append(fs.DenyWrite, t.Workdir)
		}
		// Each where it is named and, when a link leads elsewhere, where
		// it leads, and then where each link found inside it leads.
		for _, p := range claudeHomeSecrets {
			fs.DenyRead = append(fs.DenyRead, homePaths(t, p)...)
		}
		for _, p := range claudeHomeReadable {
			fs.AllowRead = append(fs.AllowRead, homePaths(t, p)...)
		}
		// The whole data directory, so that what it gains later is denied
		// too; the stage's own worktree, when it lies inside, is read back.
		fs.DenyRead = append(fs.DenyRead, t.DataDir)
		// Never the data directory itself, which would re-allow it all.
		if t.Workdir != t.DataDir && within(t.Workdir, t.DataDir) {
			fs.AllowRead = append(fs.AllowRead, t.Workdir)
		}
		settings.Sandbox = claudeSandbox{Enabled: true, AutoAllowBashIfSandboxed: &yes,
			AllowUnsandboxedCommands: &no, Filesystem: fs}
		if t.Policy.Network == workflow.NetworkOn {
			settings.Sandbox.Network = &claudeNetwork{AllowedDomains: []string{"*"}}
		}
	}
	sb, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return Launch{}, fmt.Errorf("runner: claude: %w", err)
	}
	mb, err := json.MarshalIndent(claudeMCP{MCPServers: map[string]claudeMCPServer{
		"jackstay": {Command: c.exe, Args: []string{"mcp", "--attempt-dir", att}},
	}}, "", "  ")
	if err != nil {
		return Launch{}, fmt.Errorf("runner: claude: %w", err)
	}
	return Launch{
		Argv:      argv,
		EnvSet:    map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"},
		Files:     map[string][]byte{ClaudeSettingsFile: append(sb, '\n'), ClaudeMCPFile: append(mb, '\n')},
		Interrupt: syscall.SIGINT,
	}, nil
}

// checkClaudeTurn refuses a turn Launch cannot make safe.
func checkClaudeTurn(t Turn) error {
	abs := func(p, what string) error {
		if p == "" || !filepath.IsAbs(p) {
			return fmt.Errorf("runner: claude: the %s %q is not an absolute path", what, p)
		}
		return nil
	}
	for _, d := range []struct{ p, what string }{
		{t.AttemptDir, "attempt directory"}, {t.Workdir, "working directory"},
		{t.GitCommonDir, "repository's git directory"}, {t.DataDir, "data directory"}, {t.HomeDir, "home directory"},
	} {
		if err := abs(d.p, d.what); err != nil {
			return err
		}
	}
	switch {
	case t.Session == "":
		return errors.New("runner: claude: the turn has no session ID")
	case !uuidRE.MatchString(t.Session):
		return fmt.Errorf("runner: claude: session %q is not a lowercase UUID", t.Session)
	case t.Policy.Access != workflow.AccessRead && t.Policy.Access != workflow.AccessWrite && t.Policy.Access != workflow.AccessFull:
		return fmt.Errorf("runner: claude: unknown access %q", t.Policy.Access)
	case t.Policy.Network != "" && t.Policy.Network != workflow.NetworkOff && t.Policy.Network != workflow.NetworkOn:
		return fmt.Errorf("runner: claude: unknown network %q", t.Policy.Network)
	case strings.HasPrefix(t.Model, "-"):
		return fmt.Errorf("runner: claude: model %q looks like an option", t.Model)
	case strings.HasPrefix(t.Effort, "-"):
		return fmt.Errorf("runner: claude: effort %q looks like an option", t.Effort)
	}
	if strings.ContainsAny(t.Workdir, "()*?[]{}\\\x00") {
		return fmt.Errorf("runner: claude: the working directory %q cannot be named in a permission rule", t.Workdir)
	}
	if t.Policy.ShellAllowList {
		return errors.New("runner: claude: the shell allow-list mode is not supported: Claude's own sandbox holds its shell")
	}
	if !filepath.IsAbs(t.Exe) {
		return fmt.Errorf("runner: claude: the executable %q is not an absolute path resolved when the run was created", t.Exe)
	}
	return nil
}

// budgetLeft is budget less spent, with spent rounded up to the cent, and
// at least one cent: what an invocation may still spend.
func budgetLeft(budget workflow.USD, spent float64) workflow.USD {
	if spent < 0 || math.IsNaN(spent) {
		spent = 0
	}
	cents := math.Ceil(spent*100 - 1e-9)
	if cents >= float64(budget) {
		return 1
	}
	return max(budget-workflow.USD(cents), 1)
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// ResolveHomeLinks returns, for each home secret and each path read back
// inside them that exists under home and whose real path (links resolved)
// is not where it is named under home's own real path, that real path, by
// its name relative to home; and, inside each secret directory (bounded by
// claudeHomeWalkMax and claudeHomeWalkDepth), where each link that leads
// out of it leads, by its home path (".ssh/id_ed25519"), since a sandbox
// checks the resolved path. One that does not exist is left out, as is
// one this user may not look into (or under a file) when no link is on
// its way; any other error resolving a secret is returned.
func ResolveHomeLinks(home string) (map[string]string, error) {
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	links := map[string]string{}
	for _, p := range slices.Concat(claudeHomeSecrets, claudeHomeReadable) {
		named := filepath.Join(home, p)
		real, err := filepath.EvalSymlinks(named)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Nothing there: the named deny stands.
		case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOTDIR):
			// Nothing this user, so the agent, can get through: the named
			// deny stands. A sandboxed agent cannot change that, since it
			// may write only its worktree and temporary space, and the
			// sandbox counts chmod and rename as writes (access: full
			// resolves nothing). That holds only for a plain path: behind
			// a link the stopping point may be somewhere the agent can
			// write, so a link met on the way is refused.
			if link := homeLinkOnTheWay(home, p); link != "" {
				return nil, fmt.Errorf("runner: %s cannot be resolved (%w), and the link %s is on its way, so what it hides may be where the agent can change it; make %s a plain directory, or point it somewhere this user can read", named, err, link, link)
			}
		case err != nil:
			return nil, fmt.Errorf("runner: %s cannot be resolved (%w), so jackstay cannot tell where it leads to deny reading it there; fix or remove it (a link loop, or check its ownership and permissions)", named, err)
		default:
			if real != named {
				links[p] = real
			}
			if slices.Contains(claudeHomeSecrets, p) {
				innerHomeLinks(links, p, real)
			}
		}
	}
	return links, nil
}

// claudeHomeWalkMax bounds the entries ResolveHomeLinks visits inside each
// secret directory, and claudeHomeWalkDepth how deep it goes. Past them it
// stops: the directory's own deny stands, and links further in are not
// followed to their targets. Vars so tests can lower them.
var (
	claudeHomeWalkMax   = 1000
	claudeHomeWalkDepth = 4
)

// homePaths is the home path p as named, where it leads (t.HomeLinks[p]),
// and, sorted, where the links found inside it lead (secrets only, never
// inside a readable path).
func homePaths(t Turn, p string) []string {
	out := []string{filepath.Join(t.HomeDir, p)}
	if real, ok := t.HomeLinks[p]; ok {
		out = append(out, real)
	}
	var inner []string
	for k := range t.HomeLinks {
		if strings.HasPrefix(k, p+"/") && !underReadable(k) {
			inner = append(inner, k)
		}
	}
	slices.Sort(inner)
	for _, k := range inner {
		out = append(out, t.HomeLinks[k])
	}
	return out
}

// underReadable reports whether the home path k is, or is under, a path
// read back inside the secrets.
func underReadable(k string) bool {
	return slices.ContainsFunc(claudeHomeReadable, func(r string) bool { return k == r || strings.HasPrefix(k, r+"/") })
}

// innerHomeLinks adds to links, by home path, where each link inside the
// directory real (the home path p's real path) leads, when that is outside
// real. It goes breadth first, level by level, at most claudeHomeWalkDepth
// levels: every entry at the top of real is always examined, and
// claudeHomeWalkMax bounds only the entries below it, so a big early
// subdirectory cannot hide a later top-level link. Listings are read in
// chunks, and a deeper one no further than the bound. A dangling link, an
// unreadable entry, and what is read back (claudeHomeReadable) are
// skipped: this only adds denies, and never fails the turn.
func innerHomeLinks(links map[string]string, p, real string) {
	type dir struct {
		path, key string
		depth     int
	}
	left := claudeHomeWalkMax
	queue := []dir{{real, p, 1}}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		f, err := os.Open(d.path)
		if err != nil {
			continue
		}
		for {
			if d.depth > 1 && left <= 0 {
				break
			}
			entries, err := f.ReadDir(256)
			for _, e := range entries {
				if d.depth > 1 {
					if left <= 0 {
						break
					}
					left--
				}
				path, key := filepath.Join(d.path, e.Name()), d.key+"/"+e.Name()
				if underReadable(key) {
					continue
				}
				switch {
				case e.Type()&fs.ModeSymlink != 0:
					if target, err := filepath.EvalSymlinks(path); err == nil && !within(target, real) {
						links[key] = target
					}
				case e.IsDir() && d.depth < claudeHomeWalkDepth:
					queue = append(queue, dir{path, key, d.depth + 1})
				}
			}
			if err != nil {
				break
			}
		}
		f.Close()
	}
}

// homeLinkOnTheWay returns the first link among the components of the
// home path p, from home down to the first that cannot be looked at or is
// not a directory, or "" if there is none.
func homeLinkOnTheWay(home, p string) string {
	cur := home
	for _, c := range strings.Split(p, "/") {
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		switch {
		case err != nil:
			return ""
		case fi.Mode()&fs.ModeSymlink != 0:
			return cur
		case !fi.IsDir():
			return ""
		}
	}
	return ""
}
