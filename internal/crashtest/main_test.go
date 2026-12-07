package crashtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravistakumar/jackstay/cli"
	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"

	// Every package that declares a failpoint, so that failpoint.Names
	// lists them all. Most are imported anyway; the list is the contract.
	_ "github.com/ravistakumar/jackstay/engine"
	_ "github.com/ravistakumar/jackstay/engine/effects"
	_ "github.com/ravistakumar/jackstay/internal/journal"
	_ "github.com/ravistakumar/jackstay/internal/mailbox"
)

// envMain makes the test binary act as the jackstay binary when the test, a
// daemon or a shim re-executes it.
const envMain = "JACKSTAY_CRASHTEST_MAIN"

// envShimOnce names a file. A shim keeps the JACKSTAY_FAILPOINT it inherited
// only if it is the first to create that file; every other shim drops it.
//
// Shims inherit the environment of the daemon that started them, and a
// failpoint in a shim (attempt.spawn.after_fork) would otherwise kill every
// shim that daemon starts, including the one that re-runs the attempt the
// first kill lost. Shims never start a daemon in this suite (the `stopped`
// marker is always present), so no daemon inherits a shim's failpoint.
const envShimOnce = "JACKSTAY_CRASHTEST_SHIM_ONCE"

const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

func TestMain(m *testing.M) {
	// The test's temporary directories (data directories, stand-ins, this
	// binary) may lie under /tmp: no system temporary directory is
	// refused here, in this process or a re-executed one. The run's own
	// TMPDIR and data directory still are; runner's tests pin the list.
	runner.SystemTempDirs = nil
	// The fake agent and the tool server it starts are reached by their
	// first argument alone: a run's processes get the run's environment,
	// which does not carry envMain.
	if len(os.Args) >= 2 && (os.Args[1] == "fake-agent" || os.Args[1] == "mcp") {
		os.Exit(mainAs(os.Args[1:]))
	}
	if os.Getenv(envMain) == "1" && len(os.Args) >= 2 {
		os.Exit(mainAs(os.Args[1:]))
	}
	if unknownArgv(os.Args) {
		fmt.Fprintf(os.Stderr, "crashtest: not running the tests for the argument %q\n", os.Args[1])
		os.Exit(2)
	}
	gitHome, err := os.MkdirTemp("", "jackstay-crashtest-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := filepath.Join(gitHome, "gitconfig")
	if err := os.WriteFile(cfg, []byte(testGitConfig), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for k, v := range map[string]string{
		"HOME": gitHome, "XDG_CONFIG_HOME": filepath.Join(gitHome, "xdg"),
		"GIT_CONFIG_GLOBAL": cfg, "GIT_CONFIG_NOSYSTEM": "1",
		envMain: "1",
	} {
		os.Setenv(k, v)
	}
	for _, k := range []string{
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
		"JACKSTAY_FAILPOINT", "JACKSTAY_FAILPOINT_LOG", "JACKSTAY_HOME", "JACKSTAY_AGENT",
		envShimOnce,
	} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(gitHome)
	os.Exit(code)
}

// unknownArgv reports whether args, the test binary's argv, starts with an
// argument that is not a flag, after TestMain dispatched the commands it
// knows: such a binary is a process that was meant to be something else
// (an agent's stand-in, a command), and running the tests there could
// start the binary again, without end.
func unknownArgv(args []string) bool {
	return len(args) >= 2 && !strings.HasPrefix(args[1], "-")
}

// mainAs is the jackstay binary's main, as cmd/jackstay dispatches it.
func mainAs(args []string) int {
	switch args[0] {
	case "shim":
		if len(args) != 2 {
			return 2
		}
		shimFailpoint()
		return shim.Run(args[1])
	case "fake-agent":
		return runner.FakeMain(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "mcp":
		return mcp.Main(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "daemon":
		if len(args) != 1 {
			return 2
		}
		// No attempt.progress record: the suite names journal writes by
		// their count (journal.append.torn@25), and a record that comes
		// after ProgressEvery (15s by default) would shift the count on a
		// machine slow enough to let an attempt run that long.
		return daemon.Main("crashtest", os.Stderr, daemon.Options{ProgressEvery: 24 * time.Hour})
	}
	if cli.Has(args[0]) {
		env, err := cli.FromOS(os.Stdin, os.Stdout, os.Stderr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "jackstay: %v\n", err)
			return cli.ExitError
		}
		return cli.Main(args, env)
	}
	fmt.Fprintf(os.Stderr, "crashtest: unknown command %q\n", args[0])
	return 2
}

// shimFailpoint drops JACKSTAY_FAILPOINT unless this shim is the one envShimOnce
// lets keep it. The failpoint package reads the environment on the first
// hit, which comes later.
func shimFailpoint() {
	if os.Getenv("JACKSTAY_FAILPOINT") == "" {
		return
	}
	if once := os.Getenv(envShimOnce); once != "" {
		if f, err := os.OpenFile(once, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			f.Close()
			return
		}
	}
	os.Unsetenv("JACKSTAY_FAILPOINT")
}
