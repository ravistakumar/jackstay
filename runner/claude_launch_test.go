package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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

// What of the data directory every sandboxed turn denies writing: what
// carries commands and records (not the whole directory, whose deny would
// win over the worktree inside it).
const tDataDenyWrite = `"/home/user/.jackstay/blobs","/home/user/.jackstay/daemon.err","/home/user/.jackstay/daemon.lock",` +
	`"/home/user/.jackstay/daemon.log","/home/user/.jackstay/inbox","/home/user/.jackstay/ledger.log",` +
	`"/home/user/.jackstay/locks","/home/user/.jackstay/replies","/home/user/.jackstay/runs",` +
	`"/home/user/.jackstay/stopped","/home/user/.jackstay/tmp"`

// What every sandboxed turn allows reading back inside a denied path: the
// shell snapshot Claude's Bash tool runs before each command, and the
// stage's worktree, inside the denied data directory.
const tAllowRead = `["/home/user/.claude/shell-snapshots","/home/user/.jackstay/worktrees/run_1"]`

// What every turn's settings start with: no auto-memory, no hooks from any
// settings source, and no file tool writes to the worktree's .claude or
// its .git gitfile.
const tSettingsHead = `{"autoMemoryEnabled":false,"disableAllHooks":true,` +
	`"permissions":{"deny":["Edit(//home/user/.jackstay/worktrees/run_1/.claude/**)","Edit(//home/user/.jackstay/worktrees/run_1/.git)"]},`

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
		s := tSettingsHead + `"sandbox":{"enabled":true,"failIfUnavailable":true,"autoAllowBashIfSandboxed":true,` +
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
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"resume", func(t *Turn) { t.Resume = true },
			slices.Concat(claudeHead("--resume"), writeTail),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"network on", func(t *Turn) { t.Policy.Network = workflow.NetworkOn },
			slices.Concat(claudeHead("--session-id"), writeTail),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, `{"allowedDomains":["*"]}`)},
		{"read", func(t *Turn) { t.Policy.Access = workflow.AccessRead },
			slices.Concat(claudeHead("--session-id"), []string{"--permission-mode", "dontAsk",
				"--allowedTools", "mcp__jackstay__*", "Bash", "--disallowedTools", "Edit", "Write", "NotebookEdit",
				"--permission-prompts", "none"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude","/home/user/.jackstay/worktrees/run_1",`+tDataDenyWrite+`]`, "")},
		{"full", func(t *Turn) { t.Policy.Access = workflow.AccessFull },
			slices.Concat(claudeHead("--session-id"), []string{"--dangerously-skip-permissions",
				"--allowedTools", "mcp__jackstay__*", "--permission-prompts", "none"}),
			unsandboxed},
		{"budget", func(t *Turn) { t.Policy.BudgetUSD = 250 },
			slices.Concat(claudeHead("--session-id"), writeTail, []string{"--max-budget-usd", "2.5"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"budget partly spent", func(t *Turn) { t.Resume, t.Policy.BudgetUSD, t.Policy.SpentUSD = true, 250, 0.4801 },
			slices.Concat(claudeHead("--resume"), writeTail, []string{"--max-budget-usd", "2.01"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"budget spent", func(t *Turn) { t.Resume, t.Policy.BudgetUSD, t.Policy.SpentUSD = true, 100, 1.2 },
			slices.Concat(claudeHead("--resume"), writeTail, []string{"--max-budget-usd", "0.01"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"model and effort", func(t *Turn) { t.Model, t.Effort = "sonnet", "high" },
			slices.Concat(claudeHead("--session-id"), writeTail, []string{"--model", "sonnet", "--effort", "high"}),
			sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, "")},
		{"worktree outside the data directory", func(t *Turn) { t.Workdir = "/work/wt" },
			slices.Concat(claudeHead("--session-id"), writeTail),
			strings.ReplaceAll(strings.Replace(sandboxed(`["/work/repo/.git","/home/user/.jackstay/worktrees/run_1/.git","/home/user/.jackstay/worktrees/run_1/.claude",`+tDataDenyWrite+`]`, ""),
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
      "Edit(//home/user/.jackstay/worktrees/run_1/.claude/**)",
      "Edit(//home/user/.jackstay/worktrees/run_1/.git)"
    ]
  },
  "sandbox": {
    "enabled": true,
    "failIfUnavailable": true,
    "autoAllowBashIfSandboxed": true,
    "allowUnsandboxedCommands": false,
    "filesystem": {
      "denyWrite": [
        "/work/repo/.git",
        "/home/user/.jackstay/worktrees/run_1/.git",
        "/home/user/.jackstay/worktrees/run_1/.claude",
        "/home/user/.jackstay/blobs",
        "/home/user/.jackstay/daemon.err",
        "/home/user/.jackstay/daemon.lock",
        "/home/user/.jackstay/daemon.log",
        "/home/user/.jackstay/inbox",
        "/home/user/.jackstay/ledger.log",
        "/home/user/.jackstay/locks",
        "/home/user/.jackstay/replies",
        "/home/user/.jackstay/runs",
        "/home/user/.jackstay/stopped",
        "/home/user/.jackstay/tmp"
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
	got, _, err := ResolveHomeLinks(home)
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

// The walk inside a secret directory lists a bounded number of directories
// below its top level; files and links cost nothing. A secret under the
// bound is walked whole, with no warning: a link four levels down, among
// many files, still gets its target. One over the bound is cut short, with
// no error and a warning that names it.
func TestResolveHomeLinksBudget(t *testing.T) {
	defer func(n int) { homeWalkDirs = n }(homeWalkDirs)
	homeWalkDirs = 3
	home, dots := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(dots, "key"), "x")
	deep := filepath.Join(home, ".aws", "a", "b", "c") // three directories below the top
	mustMkdir(t, deep)
	for _, d := range []string{filepath.Join(home, ".aws"), filepath.Join(home, ".aws", "a"), deep} {
		for i := range 40 {
			mustWrite(t, filepath.Join(d, fmt.Sprintf("f%02d", i)), "x")
		}
	}
	if err := os.Symlink(filepath.Join(dots, "key"), filepath.Join(deep, "key")); err != nil {
		t.Fatal(err)
	}
	for i := range 6 { // six directories below the top: over the bound
		mustMkdir(t, filepath.Join(home, ".ssh", fmt.Sprintf("d%d", i), "sub"))
	}
	got, warnings, err := ResolveHomeLinks(home)
	if err != nil {
		t.Fatal(err)
	}
	realDots, _ := filepath.EvalSymlinks(dots)
	if want := filepath.Join(realDots, "key"); got[".aws/a/b/c/key"] != want {
		t.Errorf("ResolveHomeLinks[.aws/a/b/c/key] = %q, want %s (links %q)", got[".aws/a/b/c/key"], want, got)
	}
	realHome, _ := filepath.EvalSymlinks(home)
	if len(warnings) != 1 || !strings.Contains(warnings[0], filepath.Join(realHome, ".ssh")) || !strings.Contains(warnings[0], "3 directories") {
		t.Fatalf("warnings = %q, want one naming ~/.ssh and the bound", warnings)
	}
	if strings.Contains(warnings[0], ".aws") {
		t.Errorf("warning %q names ~/.aws, which is under the bound", warnings[0])
	}
}

// A directory the walk cannot list (no permission) follows the rule of the
// secrets themselves: skipped on a plain path, refused when a link is on
// the way from home to it, the secret itself included (~/.ssh, a link to a
// mode-000 directory).
func TestResolveHomeLinksWalkUnlistable(t *testing.T) {
	lock := func(dir string) {
		t.Helper()
		mustMkdir(t, dir)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
	}
	plain := t.TempDir()
	lock(filepath.Join(plain, ".gnupg"))
	lock(filepath.Join(plain, ".aws", "sub"))
	if _, warnings, err := ResolveHomeLinks(plain); err != nil || len(warnings) != 0 {
		t.Fatalf("plain mode-000 directories: %q, %v; want them skipped", warnings, err)
	}

	for _, c := range []struct{ name, locked, link string }{
		{"the secret is a link", "ssh", ".ssh"},
		{"a directory inside a linked secret", "kube/cache", ".kube"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, dots := t.TempDir(), t.TempDir()
			lock(filepath.Join(dots, c.locked))
			top := strings.Split(c.locked, "/")[0]
			if err := os.Symlink(filepath.Join(dots, top), filepath.Join(home, c.link)); err != nil {
				t.Fatal(err)
			}
			realHome, _ := filepath.EvalSymlinks(home)
			_, _, err := ResolveHomeLinks(home)
			if err == nil || !strings.Contains(err.Error(), "the link "+filepath.Join(realHome, c.link)) || !strings.Contains(err.Error(), "cannot be listed") {
				t.Fatalf("ResolveHomeLinks: %v, want a refusal naming the link ~/%s", err, c.link)
			}
		})
	}
}

// homeWalkErr is the rule for an error opening or listing a directory in
// the walk: one that is gone is skipped; no permission or not a directory
// is skipped on a plain path and refused behind a link; any other error
// is refused, naming the directory and what to do.
func TestHomeWalkErr(t *testing.T) {
	home, dots := t.TempDir(), t.TempDir()
	mustMkdir(t, filepath.Join(home, ".aws", "sub"))
	mustMkdir(t, filepath.Join(dots, "ssh", "sub"))
	if err := os.Symlink(filepath.Join(dots, "ssh"), filepath.Join(home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	pathErr := func(errno syscall.Errno) error { return &fs.PathError{Op: "open", Path: "x", Err: errno} }
	for _, c := range []struct {
		name, key string
		err       error
		want      string // "" for skipped
	}{
		{"gone", ".aws/sub", pathErr(syscall.ENOENT), ""},
		{"no permission, plain", ".aws/sub", pathErr(syscall.EACCES), ""},
		{"not a directory, plain", ".aws/sub", pathErr(syscall.ENOTDIR), ""},
		{"no permission, behind a link", ".ssh/sub", pathErr(syscall.EACCES), "the link " + filepath.Join(home, ".ssh")},
		{"not a directory, behind a link", ".ssh/sub", pathErr(syscall.ENOTDIR), "the link " + filepath.Join(home, ".ssh")},
		{"an I/O error, plain", ".aws/sub", pathErr(syscall.EIO), "fix or remove it"},
		{"too many open files", ".aws/sub", pathErr(syscall.EMFILE), "fix or remove it"},
	} {
		err := homeWalkErr(home, c.key, c.err)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v, want it skipped", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), filepath.Join(home, c.key)) || !errors.Is(err, c.err)):
			t.Errorf("%s: %v, want a refusal with %q naming the directory", c.name, err, c.want)
		}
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
	got, _, err := ResolveHomeLinks(home)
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
// same user, cannot get through it either. A link loop on a secret is
// refused, naming the path and what to fix.
func TestResolveHomeLinksErrors(t *testing.T) {
	home := t.TempDir()
	mustMkdir(t, filepath.Join(home, ".config"))
	if err := os.Chmod(filepath.Join(home, ".config"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(home, ".config"), 0o755) })
	mustWrite(t, filepath.Join(home, ".docker"), "a file where a directory is expected")
	if _, _, err := ResolveHomeLinks(home); err != nil {
		t.Fatalf("ResolveHomeLinks: %v", err)
	}
	if err := os.Symlink(".ssh-b", filepath.Join(home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh", filepath.Join(home, ".ssh-b")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ResolveHomeLinks(home)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".ssh")) || !strings.Contains(err.Error(), "fix") {
		t.Fatalf("ResolveHomeLinks: %v, want a refusal naming ~/.ssh and what to fix", err)
	}
}

// A secret path jackstay cannot look into is refused, not skipped, when
// a link was met on the way to where its resolution stopped (here
// ~/.config, a link into a worktree, with git under it mode 000): what is
// behind a link may be somewhere the agent can change. A plain path,
// with no link on the way, is skipped.
func TestResolveHomeLinksStoppedBehindLink(t *testing.T) {
	home, wt := t.TempDir(), t.TempDir()
	mustMkdir(t, filepath.Join(wt, "conf", "git"))
	if err := os.Chmod(filepath.Join(wt, "conf", "git"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(wt, "conf", "git"), 0o755) })
	if err := os.Symlink(filepath.Join(wt, "conf"), filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ResolveHomeLinks(home)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".config")) || !strings.Contains(err.Error(), "link") {
		t.Fatalf("ResolveHomeLinks: %v, want a refusal naming the link ~/.config", err)
	}

	plain := t.TempDir()
	mustMkdir(t, filepath.Join(plain, ".config", "git"))
	if err := os.Chmod(filepath.Join(plain, ".config", "git"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(plain, ".config", "git"), 0o755) })
	if _, _, err := ResolveHomeLinks(plain); err != nil {
		t.Fatalf("a plain mode-000 secret directory: %v", err)
	}
}

// The run's temporary directory (its captured TMPDIR) is temp space the
// sandbox lets the agent write, in either sandboxed access; full access has
// no sandbox.
func TestClaudeLaunchTempDir(t *testing.T) {
	for _, access := range []string{workflow.AccessWrite, workflow.AccessRead} {
		turn := claudeTurn()
		turn.Policy.Access, turn.TempDir = access, "/var/tmp/user-T"
		if fs := launchFilesystem(t, turn); !reflect.DeepEqual(fs.AllowWrite, []string{"/var/tmp/user-T"}) {
			t.Errorf("%s: allowWrite %q", access, fs.AllowWrite)
		}
	}
	turn := claudeTurn()
	if fs := launchFilesystem(t, turn); fs.AllowWrite != nil {
		t.Errorf("no TempDir: allowWrite %q", fs.AllowWrite)
	}
	turn.Policy.Access, turn.TempDir = workflow.AccessFull, "/var/tmp/user-T"
	l, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn)
	if err != nil || strings.Contains(string(l.Files[ClaudeSettingsFile]), "allowWrite") {
		t.Errorf("full: %v\n%s", err, l.Files[ClaudeSettingsFile])
	}
}

// A temporary directory that would open the data directory, the home (or
// anything in it) or the repository's git directory (or anything in it) to
// writes is refused, as is one a sandbox path pattern could read as a
// glob: the supervisor never passes one, and Launch does not rely on that.
func TestClaudeLaunchRefusesTempDir(t *testing.T) {
	for _, tmp := range []string{"tmp", "/home", tHome, tData, "/", tData + "/tmp",
		tHome + "/tmp", tHome + "/.ssh", "/work", tCommon, tCommon + "/hooks", "/WORK/repo/.git/objects",
		"/var/tmp/x*", "/var/tmp/[a]", "/var/tmp/{a,b}", "/var/tmp/a\\b"} {
		turn := claudeTurn()
		turn.TempDir = tmp
		if _, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn); err == nil || !strings.Contains(err.Error(), "temporary directory") {
			t.Errorf("TempDir %s: Launch: %v", tmp, err)
		}
	}
	// The worktree's own .git (a file in a linked worktree) is refused too,
	// wherever the worktree is.
	for _, tmp := range []string{"/src/wt/.git", "/src/wt/.git/x", "/src"} {
		turn := claudeTurn()
		turn.Workdir, turn.TempDir = "/src/wt", tmp
		if _, err := NewClaude("/opt/jackstay/bin/jackstay").Launch(turn); err == nil || !strings.Contains(err.Error(), "temporary directory") {
			t.Errorf("worktree /src/wt, TempDir %s: Launch: %v", tmp, err)
		}
	}
}

// CheckTempDir refuses a directory that holds or lies inside the data
// directory, the home, the common git directory or the worktree's .git,
// in any letter case, and allows one beside them all.
func TestCheckTempDir(t *testing.T) {
	const wt = "/src/wt"
	for _, tc := range []struct {
		tmp string
		ok  bool
	}{
		{"/var/tmp/user-T", true},
		{"/src/wt/tmp", true},
		{"/work/repo/tmp", true},
		{"/work/repo/.github", true},
		{tCommon, false},
		{tCommon + "/hooks", false},
		{"/work/repo/.GIT/objects/pack", false},
		{"/work", false},
		{wt + "/.git", false},
		{wt + "/.git/modules", false},
		{"/src", false},
		{tData + "/worktrees", false},
		{tHome + "/Library/Caches", false},
		{"relative/tmp", false},
		{"/var/tmp/x?", false},
	} {
		err := CheckTempDir(tc.tmp, tData, tHome, tCommon, wt)
		if (err == nil) != tc.ok {
			t.Errorf("CheckTempDir(%s): %v, want ok %v", tc.tmp, err, tc.ok)
		}
	}
	if err := CheckTempDir("/var/tmp/user-T", tData, tHome, "", ""); err != nil {
		t.Errorf("no git directory, no worktree: %v", err)
	}
}
