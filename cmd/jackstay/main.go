// Command jackstay runs agent-driven software work as durable, stateful
// stages, recorded in a hash-chained journal.
//
// See docs/design.md for how it works.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"

	"github.com/ravistakumar/jackstay/cli"
	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/mcp"
	"github.com/ravistakumar/jackstay/runner"
)

// version is the jackstay version, recorded by the daemon in the ledger. A
// release build sets it with -ldflags "-X main.version=v1.2.3"; otherwise
// buildVersion reads it from the module and VCS information Go embeds.
var version = "dev"

// buildVersion returns version, or, for a build that did not set it, what
// the build information says: the module version (a tag or a
// pseudo-version) when there is one, else the VCS revision, with
// "+dirty" for an uncommitted tree.
func buildVersion() string {
	if version != "dev" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev, dirty string
	for _, s := range bi.Settings {
		switch {
		case s.Key == "vcs.revision" && len(s.Value) >= 12:
			rev = s.Value[:12]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "+dirty"
		}
	}
	if rev == "" {
		return version
	}
	return "dev-" + rev + dirty
}

// daemonTest holds the daemon's test-only options (daemon.Main): zero
// (the defaults), except in the e2e test binary, whose TestMain shortens
// the agent retry policy's waits and may swap the runners.
var daemonTest daemon.Options

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintf(stdout, "jackstay %s (%s %s/%s)\n", buildVersion(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0
	case "shim":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "usage: jackstay shim <attempt-dir>")
			return 2
		}
		return shim.Run(args[1])
	case "daemon":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "usage: jackstay daemon")
			return 2
		}
		return daemon.Main(buildVersion(), stderr, daemonTest)
	case "fake-agent":
		// The scripted fake agent of tests (package runner). Hidden: not
		// in the usage text.
		return runner.FakeMain(args[1:], os.Stdin, stdout, stderr)
	case "mcp":
		// The tool server an agent CLI starts (package mcp). Hidden: the
		// agent's own configuration names it, never a person.
		mcp.Version = buildVersion()
		return mcp.Main(args[1:], os.Stdin, stdout, stderr)
	}
	if cli.Has(args[0]) {
		env, err := cli.FromOS(os.Stdin, stdout, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "jackstay: %v\n", err)
			return cli.ExitError
		}
		env.Version = buildVersion()
		return cli.Main(args, env)
	}
	fmt.Fprintf(stderr, "jackstay: unknown command %q\n\n%s\n", args[0], usage)
	return 2
}

var usage = `usage: jackstay <command> [arguments]

Commands:

` + cli.Usage() + `
  version                                                    print the version

Run by jackstay itself:

  daemon               run the daemon for $JACKSTAY_HOME (default ~/.jackstay);
                       commands start it when they need it
  shim <attempt-dir>   supervise one child process (started by the daemon)

Exit codes: 0 ok, 1 error, 2 usage, 3 refused.`
