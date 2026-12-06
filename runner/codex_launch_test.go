package runner

import (
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/workflow"
)

const (
	tCodexExe = "/opt/codex/bin/codex"
	tThread   = "019a0000-0000-7000-8000-000000000001"
)

// codexTurn is a write-access turn starting a new thread, network off, no
// model: the base the golden cases change.
func codexTurn() Turn {
	return Turn{
		AttemptDir: tAtt, Workdir: tWork, PromptFile: "prompt.md",
		Policy:       Policy{Access: workflow.AccessWrite, Network: workflow.NetworkOff},
		GitCommonDir: tCommon, DataDir: tData, HomeDir: tHome, Exe: tCodexExe,
	}
}

// codexIsolation is what every invocation passes to keep the user's
// personal Codex setup out: no user config, no rules, no plugins, apps,
// hooks, memories or skills, no login shell, no shell snapshot, and the
// core environment only, plus JACKSTAY_AGENT=1, which the shim's sets but
// "core" drops, so that the CLI's refusal of decisions reaches the agent's
// shell.
var codexIsolation = []string{"--json", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check",
	"--disable", "plugins", "--disable", "apps", "--disable", "hooks", "--disable", "memories",
	"--disable", "remote_plugin", "--disable", "plugin_discovery_prefetch", "--disable", "skill_search",
	"--disable", "shell_snapshot",
	"-c", "skills.include_instructions=false", "-c", "skills.bundled.enabled=false",
	"-c", "allow_login_shell=false", "-c", `shell_environment_policy.inherit="core"`,
	"-c", `shell_environment_policy.set.JACKSTAY_AGENT="1"`}

// codexMCP is the tool server's configuration, last before the prompt.
var codexMCP = []string{
	"-c", `mcp_servers.jackstay.command="/opt/jackstay/bin/jackstay"`,
	"-c", `mcp_servers.jackstay.args=["mcp","--attempt-dir","` + tAtt + `"]`,
	"-c", `mcp_servers.jackstay.default_tools_approval_mode="approve"`,
	"-c", "mcp_servers.jackstay.tool_timeout_sec=900"}

// The secrets every sandboxed turn denies reading, for HOME /home/user,
// then the data directory: the same list as Claude's sandbox, with nothing
// read back.
const tCodexDeny = `"/home/user/.ssh"="deny","/home/user/.gnupg"="deny","/home/user/.aws"="deny","/home/user/.azure"="deny",` +
	`"/home/user/.config/gcloud"="deny","/home/user/.config/gh"="deny","/home/user/.config/git/credentials"="deny",` +
	`"/home/user/.docker/config.json"="deny","/home/user/.kube"="deny","/home/user/.netrc"="deny","/home/user/.git-credentials"="deny",` +
	`"/home/user/.npmrc"="deny","/home/user/.pypirc"="deny","/home/user/.pgpass"="deny","/home/user/.vault-token"="deny",` +
	`"/home/user/.terraform.d"="deny","/home/user/.cargo/credentials"="deny","/home/user/.cargo/credentials.toml"="deny",` +
	`"/home/user/.gem/credentials"="deny","/home/user/.local/share/keyrings"="deny","/home/user/Library/Keychains"="deny",` +
	`"/home/user/.bash_history"="deny","/home/user/.zsh_history"="deny",` +
	`"/home/user/.claude"="deny","/home/user/.claude.json"="deny","/home/user/.codex"="deny",` +
	`"/home/user/.jackstay"="deny"`

// What the profile keeps read-only: the repository's common git directory
// and, in the worktree, the gitfile and the directories Codex reads
// configuration from.
const tCodexReadOnly = `"/work/repo/.git"="read","/home/user/.jackstay/worktrees/run_1/.git"="read",` +
	`"/home/user/.jackstay/worktrees/run_1/.codex"="read","/home/user/.jackstay/worktrees/run_1/.agents"="read"`

// codexSandbox is the permissions profile of a sandboxed turn: the
// built-in profile it extends, how the worktree is given back inside the
// denied data directory, and the network.
func codexSandbox(extends, worktree, network string) []string {
	return []string{"-c", `default_permissions="jackstay"`, "-c", `permissions.jackstay.extends="` + extends + `"`,
		"-c", `permissions.jackstay.filesystem={` + tCodexReadOnly + `,` + tCodexDeny +
			`,"/home/user/.jackstay/worktrees/run_1"="` + worktree + `"}`,
		"-c", "permissions.jackstay.network.enabled=" + network}
}

// Launch is golden: the argv for a new thread and a resume, each access,
// network on and off, and a model and effort.
func TestCodexLaunchGolden(t *testing.T) {
	head := []string{tCodexExe, "exec"}
	cd := []string{"-C", tWork}
	write := codexSandbox(":workspace", "write", "false")
	for _, tc := range []struct {
		name   string
		change func(*Turn)
		argv   []string
	}{
		{"new thread, write, network off", func(*Turn) {},
			slices.Concat(head, codexIsolation, cd, write, codexMCP, []string{"-"})},
		{"network unset is off", func(t *Turn) { t.Policy.Network = "" },
			slices.Concat(head, codexIsolation, cd, write, codexMCP, []string{"-"})},
		{"network on", func(t *Turn) { t.Policy.Network = workflow.NetworkOn },
			slices.Concat(head, codexIsolation, cd, codexSandbox(":workspace", "write", "true"), codexMCP, []string{"-"})},
		{"read", func(t *Turn) { t.Policy.Access = workflow.AccessRead },
			slices.Concat(head, codexIsolation, cd, codexSandbox(":read-only", "read", "false"), codexMCP, []string{"-"})},
		{"read, network on", func(t *Turn) { t.Policy.Access, t.Policy.Network = workflow.AccessRead, workflow.NetworkOn },
			slices.Concat(head, codexIsolation, cd, codexSandbox(":read-only", "read", "true"), codexMCP, []string{"-"})},
		{"full", func(t *Turn) { t.Policy.Access = workflow.AccessFull },
			slices.Concat(head, codexIsolation, cd, []string{"-s", "danger-full-access"}, codexMCP, []string{"-"})},
		{"model and effort", func(t *Turn) { t.Model, t.Effort = "gpt-6.2-sol", "high" },
			slices.Concat(head, codexIsolation, cd, write, []string{"-m", "gpt-6.2-sol", "-c", `model_reasoning_effort="high"`}, codexMCP, []string{"-"})},
		{"a budget changes nothing", func(t *Turn) { t.Policy.BudgetUSD, t.Policy.SpentUSD = 500, 1.2 },
			slices.Concat(head, codexIsolation, cd, write, codexMCP, []string{"-"})},
		// resume has no -C or -s of its own: they go before the subcommand,
		// and every other flag after it.
		{"resume", func(t *Turn) { t.Resume, t.Session = true, tThread },
			slices.Concat(head, cd, []string{"resume"}, codexIsolation, write, codexMCP, []string{tThread, "-"})},
		{"resume, full", func(t *Turn) { t.Resume, t.Session, t.Policy.Access = true, tThread, workflow.AccessFull },
			slices.Concat(head, cd, []string{"-s", "danger-full-access", "resume"}, codexIsolation, codexMCP, []string{tThread, "-"})},
		{"resume, model and effort", func(t *Turn) { t.Resume, t.Session, t.Model, t.Effort = true, tThread, "m", "low" },
			slices.Concat(head, cd, []string{"resume"}, codexIsolation, write,
				[]string{"-m", "m", "-c", `model_reasoning_effort="low"`}, codexMCP, []string{tThread, "-"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := codexTurn()
			tc.change(&turn)
			c := NewCodex("/opt/jackstay/bin/jackstay")
			l, err := c.Launch(turn)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(l.Argv, tc.argv) {
				t.Errorf("argv:\n got %q\nwant %q", l.Argv, tc.argv)
			}
			if l.Interrupt != syscall.SIGINT || len(l.EnvSet) != 0 || len(l.EnvPass) != 0 || len(l.Files) != 0 {
				t.Errorf("launch %+v: want SIGINT, no environment and no files", l)
			}
			again, err := c.Launch(turn)
			if err != nil || !reflect.DeepEqual(again, l) {
				t.Errorf("Launch is not pure: %+v then %+v (%v)", l, again, err)
			}
		})
	}
}

// launchTable returns the value of a turn's filesystem table.
func launchTable(t *testing.T, turn Turn) string {
	t.Helper()
	l, err := NewCodex("/opt/jackstay/bin/jackstay").Launch(turn)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range l.Argv {
		if v, ok := strings.CutPrefix(a, "permissions.jackstay.filesystem="); ok {
			return v
		}
	}
	t.Fatalf("argv %q has no filesystem table", l.Argv)
	return ""
}

// Every -c string is a TOML basic string: a path with a quote, a
// backslash or a control character is escaped, never passed raw.
func TestCodexLaunchQuotesTOML(t *testing.T) {
	turn := codexTurn()
	turn.AttemptDir = `/home/us"er/a\b` + "\tc/att"
	turn.GitCommonDir = `/work/re"po/.g\it`
	turn.Effort = `hi"gh`
	c := NewCodex(`/opt/jack"stay/bin\jackstay`)
	l, err := c.Launch(turn)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`mcp_servers.jackstay.command="/opt/jack\"stay/bin\\jackstay"`,
		`mcp_servers.jackstay.args=["mcp","--attempt-dir","/home/us\"er/a\\b\u0009c/att"]`,
		`model_reasoning_effort="hi\"gh"`,
	} {
		if !slices.Contains(l.Argv, want) {
			t.Errorf("argv %q lacks %s", l.Argv, want)
		}
	}
	if fs := launchTable(t, turn); !strings.Contains(fs, `{"/work/re\"po/.g\\it"="read",`) {
		t.Errorf("filesystem table %s", fs)
	}
	for in, want := range map[string]string{"": `""`, "a": `"a"`, `"`: `"\""`, `\`: `"\\"`, "\n": `"\u000A"`, "\x7f": `"\u007F"`, "é": `"é"`} {
		if got := tomlString(in); got != want {
			t.Errorf("tomlString(%q) = %s, want %s", in, got, want)
		}
	}
}

// A home secret that is a link is denied where it is and where it leads,
// with the links found inside it, those inside ~/.claude/shell-snapshots
// included (Codex reads nothing back). A path named twice keeps its
// strictest access, once: a TOML table may not repeat a key.
func TestCodexLaunchHomeLinks(t *testing.T) {
	turn := codexTurn()
	turn.HomeLinks = map[string]string{".ssh": "/home/user/dotfiles/ssh", ".aws/credentials": "/home/user/dotfiles/aws-credentials",
		".claude/shell-snapshots": "/elsewhere/snapshots", ".claude/shell-snapshots/x": "/elsewhere/x",
		".gnupg": "/home/user/dotfiles/ssh", ".kube": tWork, ".netrc": tCommon}
	fs := launchTable(t, turn)
	for _, want := range []string{`"/home/user/.ssh"="deny","/home/user/dotfiles/ssh"="deny",`,
		`"/home/user/.aws"="deny","/home/user/dotfiles/aws-credentials"="deny",`,
		`"/home/user/.claude"="deny","/elsewhere/snapshots"="deny","/elsewhere/x"="deny",`,
		`{"/work/repo/.git"="deny",`, `"/home/user/.jackstay/worktrees/run_1"="deny"`} {
		if !strings.Contains(fs, want) {
			t.Errorf("filesystem table lacks %s:\n%s", want, fs)
		}
	}
	for _, once := range []string{`"/home/user/dotfiles/ssh"=`, `"/work/repo/.git"=`, `"/home/user/.jackstay/worktrees/run_1"=`} {
		if n := strings.Count(fs, once); n != 1 {
			t.Errorf("filesystem table names %s %d times:\n%s", once, n, fs)
		}
	}
}

// A worktree outside the data directory needs no entry of its own; one
// that is the data directory is never given back.
func TestCodexLaunchWorktreeAndDataDir(t *testing.T) {
	turn := codexTurn()
	turn.Workdir = "/work/elsewhere/wt"
	if fs := launchTable(t, turn); strings.Contains(fs, `"/work/elsewhere/wt"=`) || !strings.Contains(fs, `"/home/user/.jackstay"="deny"}`) {
		t.Errorf("filesystem table %s", fs)
	}
	turn.Workdir = tData
	if fs := launchTable(t, turn); !strings.Contains(fs, `"/home/user/.jackstay"="deny"}`) || strings.Contains(fs, `"/home/user/.jackstay"="write"`) {
		t.Errorf("filesystem table %s", fs)
	}
}

// Launch refuses a turn it cannot make safe.
func TestCodexLaunchRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Turn)
		want   string
	}{
		{"no attempt directory", func(t *Turn) { t.AttemptDir = "" }, "attempt directory"},
		{"relative worktree", func(t *Turn) { t.Workdir = "wt" }, "working directory"},
		{"no git directory", func(t *Turn) { t.GitCommonDir = "" }, "git directory"},
		{"relative data directory", func(t *Turn) { t.DataDir = "data" }, "data directory"},
		{"no home", func(t *Turn) { t.HomeDir = "" }, "home directory"},
		{"relative executable", func(t *Turn) { t.Exe = "codex" }, "executable"},
		{"no executable", func(t *Turn) { t.Exe = "" }, "executable"},
		{"resume without a thread", func(t *Turn) { t.Resume = true }, "thread"},
		{"resume of an option", func(t *Turn) { t.Resume, t.Session = true, "--last" }, "UUID"},
		{"resume of a name", func(t *Turn) { t.Resume, t.Session = true, "my thread" }, "UUID"},
		{"a new thread with a session", func(t *Turn) { t.Session = tThread }, "cannot be chosen"},
		{"unknown access", func(t *Turn) { t.Policy.Access = "admin" }, "access"},
		{"no access", func(t *Turn) { t.Policy.Access = "" }, "access"},
		{"unknown network", func(t *Turn) { t.Policy.Network = "lan" }, "network"},
		{"model like an option", func(t *Turn) { t.Model = "--oss" }, "model"},
		{"effort like an option", func(t *Turn) { t.Effort = "-c" }, "effort"},
		{"shell allow-list mode", func(t *Turn) { t.Policy.ShellAllowList = true }, "allow-list"},
		{"a glob in the worktree", func(t *Turn) { t.Workdir = "/work/w*t" }, "pattern"},
		{"a glob in the home", func(t *Turn) { t.HomeDir = "/home/[u]ser" }, "pattern"},
		{"a glob in the data directory", func(t *Turn) { t.DataDir = "/home/user/.jack?stay" }, "pattern"},
		{"a glob where a secret leads", func(t *Turn) { t.HomeLinks = map[string]string{".ssh": "/x/{a,b}"} }, "pattern"},
		{"a relative secret target", func(t *Turn) { t.HomeLinks = map[string]string{".ssh": "x/y"} }, "absolute"},
		{"invalid UTF-8", func(t *Turn) { t.Workdir = "/work/w\xfft" }, "UTF-8"},
		{"a NUL", func(t *Turn) { t.AttemptDir = "/a\x00b" }, "NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := codexTurn()
			tc.change(&turn)
			_, err := NewCodex("/opt/jackstay/bin/jackstay").Launch(turn)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "runner: codex: ") {
				t.Fatalf("Launch: %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
	// access: full has no sandbox, so a glob in a path it would only deny
	// does not matter.
	turn := codexTurn()
	turn.Policy.Access, turn.HomeDir = workflow.AccessFull, "/home/[u]ser"
	if _, err := NewCodex("/opt/jackstay/bin/jackstay").Launch(turn); err != nil {
		t.Fatalf("full access with a glob in HOME: %v", err)
	}
}

// Codex waits for a tool call longer than jackstay_ask_human can wait for
// an answer.
func TestCodexToolTimeout(t *testing.T) {
	if CodexToolTimeoutSec <= mcp.MaxWaitSeconds {
		t.Fatalf("tool timeout %d s is not over jackstay_ask_human's longest wait, %d s", CodexToolTimeoutSec, mcp.MaxWaitSeconds)
	}
}

// Codex's capabilities are its row of the table: a thread can be resumed
// and its shell is sandboxed, but its ID is not chosen before launch and
// it reports no cost and takes no budget.
func TestCodexCapabilities(t *testing.T) {
	c := NewCodex("jackstay")
	want := Capabilities{Resume: true, NativeSandbox: true}
	if got := c.Capabilities(); got != want || c.Name() != "codex" {
		t.Fatalf("%s: %+v, want %+v", c.Name(), got, want)
	}
}

// The run's temporary directory is writable in the profile, for read
// access too, where :read-only gives no temp space (seen live: a read-only
// reviewer could not run go test); one Launch cannot make safe is refused.
func TestCodexLaunchTempDir(t *testing.T) {
	for _, access := range []string{workflow.AccessRead, workflow.AccessWrite} {
		turn := codexTurn()
		turn.Policy.Access, turn.TempDir = access, "/var/tmp/user-T"
		if fs := launchTable(t, turn); !strings.Contains(fs, `"/var/tmp/user-T"="write"`) {
			t.Errorf("%s: filesystem table %s", access, fs)
		}
	}
	if fs := launchTable(t, codexTurn()); strings.Contains(fs, `"write"`) && !strings.Contains(fs, tWork) {
		t.Errorf("no TempDir: filesystem table %s", fs)
	}
	// Inside the common git directory too: the profile's more specific
	// write entry would win over its read entry, and a read-only reviewer
	// could write the repository's hooks.
	for _, tmp := range []string{"tmp", tHome, tData, "/var/tmp/x*", tCommon, tCommon + "/hooks", tCommon + "/objects"} {
		turn := codexTurn()
		turn.TempDir = tmp
		if _, err := NewCodex("/opt/jackstay/bin/jackstay").Launch(turn); err == nil || !strings.Contains(err.Error(), "temporary directory") {
			t.Errorf("TempDir %s: Launch: %v", tmp, err)
		}
	}
	turn := codexTurn()
	turn.Workdir, turn.TempDir = "/src/wt", "/src/wt/.git"
	if _, err := NewCodex("/opt/jackstay/bin/jackstay").Launch(turn); err == nil || !strings.Contains(err.Error(), "temporary directory") {
		t.Errorf("TempDir in the worktree's .git: Launch: %v", err)
	}
}
