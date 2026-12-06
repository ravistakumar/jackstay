package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ravistakumar/jackstay/workflow"
)

const (
	tAtt     = "/home/user/.jackstay/runs/run_1/attempts/implement.1.1"
	tWork    = "/home/user/.jackstay/worktrees/run_1"
	tSession = "3f2c1a8e-9b4d-8e7f-a1b2-c3d4e5f60718"
	tCommon  = "/work/repo/.git"
	tData    = "/home/user/.jackstay"
	tHome    = "/home/user"
	tExe     = "/opt/claude/bin/claude"
)

// claudeTurn is a write-access turn starting a new session, network off,
// no budget, no model: the base the golden cases change.
func claudeTurn() Turn {
	return Turn{
		AttemptDir: tAtt, Workdir: tWork, PromptFile: "prompt.md", Session: tSession,
		Policy:       Policy{Access: workflow.AccessWrite, Network: workflow.NetworkOff},
		GitCommonDir: tCommon, DataDir: tData, HomeDir: tHome, Exe: tExe,
	}
}

// claudeHead is the start of every argv: the executable the run resolved,
// print mode, the stream, the session flag and the isolation flags (no
// setting sources: only --settings and managed settings apply).
func claudeHead(sessionFlag string) []string {
	return []string{tExe, "-p", "--output-format", "stream-json", "--verbose", sessionFlag, tSession,
		"--setting-sources=", "--strict-mcp-config",
		"--mcp-config", tAtt + "/claude-mcp.json", "--settings", tAtt + "/claude-settings.json"}
}

// The secrets every sandboxed turn denies reading, for HOME /home/user and
// a worktree inside the data directory.
const tDenyRead = `["/home/user/.ssh","/home/user/.gnupg","/home/user/.aws","/home/user/.azure",
 "/home/user/.config/gcloud","/home/user/.config/gh","/home/user/.config/git/credentials",
 "/home/user/.docker/config.json","/home/user/.kube","/home/user/.netrc","/home/user/.git-credentials",
 "/home/user/.npmrc","/home/user/.pypirc","/home/user/.pgpass","/home/user/.vault-token",
 "/home/user/.terraform.d","/home/user/.cargo/credentials","/home/user/.cargo/credentials.toml",
 "/home/user/.gem/credentials","/home/user/.local/share/keyrings","/home/user/Library/Keychains",
 "/home/user/.bash_history","/home/user/.zsh_history",
 "/home/user/.claude","/home/user/.claude.json","/home/user/.codex",
 "/home/user/.jackstay"]`

// What every sandboxed turn allows reading back inside a denied path: the
// shell snapshot Claude's Bash tool runs before each command, and the
// stage's worktree, inside the denied data directory.
const tAllowRead = `["/home/user/.claude/shell-snapshots","/home/user/.jackstay/worktrees/run_1"]`

// What every turn's settings start with: no auto-memory, no hooks from any
// settings source, and no file tool writes to the worktree's .claude.
const tSettingsHead = `{"autoMemoryEnabled":false,"disableAllHooks":true,` +
	`"permissions":{"deny":["Edit(//home/user/.jackstay/worktrees/run_1/.claude/**)"]},`

func compactJSON(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatalf("compact %s: %v", s, err)
	}
	return b.String()
}

// Launch is golden: the argv and both files for each access, a resume,
// network on and off, a budget with and without spend, a model and effort,
// and the shell allow-list mode.
func TestClaudeLaunchGolden(t *testing.T) {
	writeTail := []string{"--permission-mode", "acceptEdits", "--allowedTools", "mcp__jackstay__*", "--permission-prompts", "none"}
	sandboxed := func(denyWrite, network string) string {
		s := tSettingsHead + `"sandbox":{"enabled":true,"autoAllowBashIfSandboxed":true,` +
			`"allowUnsandboxedCommands":false,"filesystem":{"denyWrite":` + denyWrite + `,"denyRead":` + tDenyRead +
			`,"allowRead":` + tAllowRead + `}`
		if network != "" {
			s += `,"network":` + network
		}
		return s + `}}`
	}
	unsandboxed := tSettingsHead + `"sandbox":{"enabled":false}}`
	for _, tc := range []struct {
		name     string
		change   func(*Turn)
		argv     []string
		settings string
	}{
		{"new session, write, network off", func(*Turn) {},
			slices.Concat(claudeHead("--session-id"), writeTail),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"resume", func(t *Turn) { t.Resume = true },
			slices.Concat(claudeHead("--resume"), writeTail),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"network on", func(t *Turn) { t.Policy.Network = workflow.NetworkOn },
			slices.Concat(claudeHead("--session-id"), writeTail),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, `{"allowedDomains":["*"]}`)},
		{"read", func(t *Turn) { t.Policy.Access = workflow.AccessRead },
			slices.Concat(claudeHead("--session-id"), []string{"--permission-mode", "dontAsk",
				"--allowedTools", "mcp__jackstay__*", "--disallowedTools", "Edit", "Write", "NotebookEdit",
				"--permission-prompts", "none"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude","/home/user/.jackstay/worktrees/run_1"]`, "")},
		{"full", func(t *Turn) { t.Policy.Access = workflow.AccessFull },
			slices.Concat(claudeHead("--session-id"), []string{"--dangerously-skip-permissions",
				"--allowedTools", "mcp__jackstay__*", "--permission-prompts", "none"}),
			unsandboxed},
		{"budget", func(t *Turn) { t.Policy.BudgetUSD = 250 },
			slices.Concat(claudeHead("--session-id"), writeTail, []string{"--max-budget-usd", "2.5"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"budget partly spent", func(t *Turn) { t.Resume, t.Policy.BudgetUSD, t.Policy.SpentUSD = true, 250, 0.4801 },
			slices.Concat(claudeHead("--resume"), writeTail, []string{"--max-budget-usd", "2.01"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"budget spent", func(t *Turn) { t.Resume, t.Policy.BudgetUSD, t.Policy.SpentUSD = true, 100, 1.2 },
			slices.Concat(claudeHead("--resume"), writeTail, []string{"--max-budget-usd", "0.01"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"model and effort", func(t *Turn) { t.Model, t.Effort = "sonnet", "high" },
			slices.Concat(claudeHead("--session-id"), writeTail, []string{"--model", "sonnet", "--effort", "high"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, "")},
		{"worktree outside the data directory", func(t *Turn) { t.Workdir = "/work/wt" },
			slices.Concat(claudeHead("--session-id"), writeTail),
			strings.ReplaceAll(strings.Replace(sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude"]`, ""),
				`,"/home/user/.jackstay/worktrees/run_1"]`, `]`, 1), "/home/user/.jackstay/worktrees/run_1", "/work/wt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := claudeTurn()
			tc.change(&turn)
			l, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(l.Argv, tc.argv) {
				t.Errorf("argv\n got %q\nwant %q", l.Argv, tc.argv)
			}
			if got, want := compactJSON(t, string(l.Files[ClaudeSettingsFile])), compactJSON(t, tc.settings); got != want {
				t.Errorf("settings\n got %s\nwant %s", got, want)
			}
			mcpWant := `{"mcpServers":{"jackstay":{"command":"/opt/jackstay/bin/jackstay","args":["mcp","--attempt-dir","` + tAtt + `"]}}}`
			if got := compactJSON(t, string(l.Files[ClaudeMCPFile])); got != mcpWant {
				t.Errorf("mcp config\n got %s\nwant %s", got, mcpWant)
			}
			if len(l.Files) != 2 {
				t.Errorf("files %v", slices.Sorted(func(yield func(string) bool) {
					for k := range l.Files {
						if !yield(k) {
							return
						}
					}
				}))
			}
			if l.Interrupt != syscall.SIGINT {
				t.Errorf("interrupt %v", l.Interrupt)
			}
			if !reflect.DeepEqual(l.EnvSet, map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}) || l.EnvPass != nil {
				t.Errorf("env set %v, pass %v", l.EnvSet, l.EnvPass)
			}
			// Pure: the same turn gives the same bytes.
			again, _ := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn)
			if !reflect.DeepEqual(again, l) {
				t.Errorf("a second Launch differs")
			}
		})
	}
}

// The settings file is written exactly so: indented, keys in this order.
func TestClaudeSettingsBytes(t *testing.T) {
	l, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(claudeTurn())
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "autoMemoryEnabled": false,
  "disableAllHooks": true,
  "permissions": {
    "deny": [
      "Edit(//home/user/.jackstay/worktrees/run_1/.claude/**)"
    ]
  },
  "sandbox": {
    "enabled": true,
    "autoAllowBashIfSandboxed": true,
    "allowUnsandboxedCommands": false,
    "filesystem": {
      "denyWrite": [
        "/work/repo/.git",
        "/home/user/.jackstay/worktrees/run_1/.git",
        "/home/user/.jackstay/worktrees/run_1/.claude"
      ],
      "denyRead": [
        "/home/user/.ssh",`
	if got := string(l.Files[ClaudeSettingsFile]); !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "}\n") {
		t.Fatalf("settings file:\n%s", got)
	}
}

// A turn Launch cannot make safe is refused, never launched loosely.
func TestClaudeLaunchRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Turn)
		want   string
	}{
		{"no attempt dir", func(t *Turn) { t.AttemptDir = "" }, "attempt directory"},
		{"relative attempt dir", func(t *Turn) { t.AttemptDir = "att" }, "attempt directory"},
		{"relative workdir", func(t *Turn) { t.Workdir = "wt" }, "working directory"},
		{"no session", func(t *Turn) { t.Session = "" }, "session"},
		{"session not a UUID", func(t *Turn) { t.Session = "--help" }, "UUID"},
		{"no common dir", func(t *Turn) { t.GitCommonDir = "" }, "git directory"},
		{"no data dir", func(t *Turn) { t.DataDir = "" }, "data directory"},
		{"relative home", func(t *Turn) { t.HomeDir = "home" }, "home directory"},
		{"unknown access", func(t *Turn) { t.Policy.Access = "admin" }, "access"},
		{"unknown network", func(t *Turn) { t.Policy.Network = "lan" }, "network"},
		{"option as model", func(t *Turn) { t.Model = "--bare" }, "model"},
		{"option as effort", func(t *Turn) { t.Effort = "-x" }, "effort"},
		{"workdir a rule cannot name", func(t *Turn) { t.Workdir = "/work/wt (copy)" }, "permission rule"},
		{"workdir with a glob", func(t *Turn) { t.Workdir = "/work/wt*" }, "permission rule"},
		{"no executable", func(t *Turn) { t.Exe = "" }, "executable"},
		{"executable found by name", func(t *Turn) { t.Exe = "claude" }, "executable"},
		{"shell allow-list mode", func(t *Turn) {
			t.Policy.ShellAllowList, t.Policy.Shell = true, []string{"go test *"}
		}, "allow-list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := claudeTurn()
			tc.change(&turn)
			if _, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Launch: %v, want an error about %s", err, tc.want)
			}
		})
	}
}

// launchFilesystem launches turn and returns its sandbox's filesystem.
func launchFilesystem(t *testing.T, turn Turn) claudeFilesystem {
	t.Helper()
	l, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Sandbox struct{ Filesystem claudeFilesystem }
	}
	if err := json.Unmarshal(l.Files[ClaudeSettingsFile], &s); err != nil {
		t.Fatal(err)
	}
	return s.Sandbox.Filesystem
}

// A worktree that is the data directory itself is not read back: that
// would re-allow the whole denied directory.
func TestClaudeLaunchWorktreeIsDataDir(t *testing.T) {
	turn := claudeTurn()
	turn.Workdir = tData
	fs := launchFilesystem(t, turn)
	if slices.Contains(fs.AllowRead, tData) || !slices.Contains(fs.DenyRead, tData) {
		t.Fatalf("denyRead %q, allowRead %q", fs.DenyRead, fs.AllowRead)
	}
}

// A home secret that is a link (a dotfile manager's) is denied both where
// it is and where it leads; a readable path that leads elsewhere is read
// back there too.
func TestClaudeLaunchHomeLinks(t *testing.T) {
	turn := claudeTurn()
	turn.HomeLinks = map[string]string{".ssh": "/home/user/dotfiles/ssh", ".claude/shell-snapshots": "/elsewhere/snapshots",
		".aws/credentials": "/home/user/dotfiles/aws-credentials"}
	fs := launchFilesystem(t, turn)
	for _, p := range []string{"/home/user/.ssh", "/home/user/dotfiles/ssh", "/home/user/.aws", "/home/user/dotfiles/aws-credentials"} {
		if !slices.Contains(fs.DenyRead, p) {
			t.Errorf("denyRead %q lacks %s", fs.DenyRead, p)
		}
	}
	for _, p := range []string{"/home/user/.claude/shell-snapshots", "/elsewhere/snapshots"} {
		if !slices.Contains(fs.AllowRead, p) {
			t.Errorf("allowRead %q lacks %s", fs.AllowRead, p)
		}
	}
}

// ResolveHomeLinks finds the home secrets (and readable paths) that
// resolve elsewhere: a linked entry, or one under a linked parent; and
// the links inside a secret directory, a key behind a linked file in
// ~/.ssh say. An entry that is no link, or does not exist, and a dangling
// link inside, are left out.
func TestResolveHomeLinks(t *testing.T) {
	home, dots := t.TempDir(), t.TempDir()
	mustMkdir(t, filepath.Join(dots, "ssh"))
	mustMkdir(t, filepath.Join(dots, "config", "gh"))
	mustMkdir(t, filepath.Join(home, ".aws", "sub"))
	mustWrite(t, filepath.Join(dots, "keys", "id_ed25519"), "key")
	mustWrite(t, filepath.Join(dots, "aws-credentials"), "x")
	mustWrite(t, filepath.Join(home, ".aws", "config"), "x")
	for _, l := range [][2]string{ // in order: .ssh before what is in it
		{filepath.Join(dots, "ssh"), ".ssh"}, {filepath.Join(dots, "config"), ".config"},
		{filepath.Join(dots, "keys", "id_ed25519"), ".ssh/id_ed25519"},
		{filepath.Join(dots, "aws-credentials"), ".aws/sub/credentials"},
		{filepath.Join(dots, "nowhere"), ".aws/dangling"},
	} {
		target, name := l[0], l[1]
		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ResolveHomeLinks(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	realDots, _ := filepath.EvalSymlinks(dots)
	want := map[string]string{".ssh": filepath.Join(realDots, "ssh"), ".config/gh": filepath.Join(realDots, "config", "gh"),
		".ssh/id_ed25519":      filepath.Join(realDots, "keys", "id_ed25519"),
		".aws/sub/credentials": filepath.Join(realDots, "aws-credentials")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ResolveHomeLinks = %q, want %q", got, want)
	}
}

// The walk inside a secret directory is bounded below its top level: past
// the bound it stops, with no error, and the directory's own deny stands.
func TestResolveHomeLinksBound(t *testing.T) {
	defer func(n int) { claudeHomeWalkMax = n }(claudeHomeWalkMax)
	claudeHomeWalkMax = 3
	home, dots := t.TempDir(), t.TempDir()
	mustMkdir(t, filepath.Join(home, ".ssh", "sub"))
	for i := range 10 {
		mustWrite(t, filepath.Join(dots, fmt.Sprint(i)), "x")
		if err := os.Symlink(filepath.Join(dots, fmt.Sprint(i)), filepath.Join(home, ".ssh", "sub", fmt.Sprintf("k%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ResolveHomeLinks(home, nil)
	if err != nil || len(got) == 0 || len(got) > 3 {
		t.Fatalf("ResolveHomeLinks = %q, %v; want 1 to 3 links", got, err)
	}
}

// The walk inside a secret directory is breadth-first and always looks at
// every top-level entry: a big early subdirectory (a ~/.kube/cache, a
// ~/.claude/file-history) does not use up the bound before a linked
// ~/.kube/config or ~/.claude/settings.json.
func TestResolveHomeLinksBreadthFirst(t *testing.T) {
	home, dots := t.TempDir(), t.TempDir()
	many := func(dir string, n int) {
		mustMkdir(t, dir)
		for i := range n {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%04d", i)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	many(filepath.Join(home, ".kube", "cache", "http"), 1200)
	many(filepath.Join(home, ".claude", "file-history", "s"), 1200)
	many(filepath.Join(home, ".claude", "a-projects", "p"), 1200)
	for _, l := range [][2]string{
		{"kubeconfig", ".kube/config"}, {"claude-settings.json", ".claude/settings.json"},
	} {
		mustWrite(t, filepath.Join(dots, l[0]), "x")
		if err := os.Symlink(filepath.Join(dots, l[0]), filepath.Join(home, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ResolveHomeLinks(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	realDots, _ := filepath.EvalSymlinks(dots)
	for k, v := range map[string]string{".kube/config": filepath.Join(realDots, "kubeconfig"),
		".claude/settings.json": filepath.Join(realDots, "claude-settings.json")} {
		if got[k] != v {
			t.Errorf("ResolveHomeLinks[%s] = %q, want %s", k, got[k], v)
		}
	}
}

// A secret path jackstay cannot look into (no permission, or a parent
// that is a file) is skipped: its named deny stands, and the agent, the
// same user, cannot get through it either, since a sandboxed agent cannot
// change permissions outside what it may write. A link loop on a secret is
// refused, naming the path and what to fix.
func TestResolveHomeLinksErrors(t *testing.T) {
	home := t.TempDir()
	mustMkdir(t, filepath.Join(home, ".config"))
	if err := os.Chmod(filepath.Join(home, ".config"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(home, ".config"), 0o755) })
	mustWrite(t, filepath.Join(home, ".docker"), "a file where a directory is expected")
	if _, err := ResolveHomeLinks(home, nil); err != nil {
		t.Fatalf("ResolveHomeLinks: %v", err)
	}
	if err := os.Symlink(".ssh-b", filepath.Join(home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh", filepath.Join(home, ".ssh-b")); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveHomeLinks(home, nil)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".ssh")) || !strings.Contains(err.Error(), "fix") {
		t.Fatalf("ResolveHomeLinks: %v, want a refusal naming ~/.ssh and what to fix", err)
	}
}

// A secret path jackstay cannot look into is refused, not skipped, when it
// lies where the sandboxed agent may write (its worktree, temporary
// space): there the agent could change its permissions and expose what
// it hides.
func TestResolveHomeLinksWritable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, home string)
		want  string
	}{
		{"no permission", func(t *testing.T, home string) {
			mustMkdir(t, filepath.Join(home, ".config"))
			if err := os.Chmod(filepath.Join(home, ".config"), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(home, ".config"), 0o755) })
		}, ".config"},
		{"a file for a parent", func(t *testing.T, home string) {
			mustWrite(t, filepath.Join(home, ".docker"), "x")
		}, ".docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			area := t.TempDir()
			home := filepath.Join(area, "home")
			mustMkdir(t, home)
			tc.setup(t, home)
			if _, err := ResolveHomeLinks(home, []string{filepath.Join(t.TempDir(), "elsewhere")}); err != nil {
				t.Fatalf("outside the writable areas: %v", err)
			}
			_, err := ResolveHomeLinks(home, []string{area})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "may write") {
				t.Fatalf("ResolveHomeLinks: %v, want a refusal naming %s", err, tc.want)
			}
		})
	}
}
