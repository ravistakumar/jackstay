// Command jackstay runs agent-driven software work as durable, stateful
// stages, recorded in a hash-chained journal.
//
// See docs/design.md for how it works.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/ravistakumar/jackstay/cli"
	"github.com/ravistakumar/jackstay/daemon"
	"github.com/ravistakumar/jackstay/internal/shim"
)

// version is the jackstay version, recorded by the daemon in the ledger.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	switch args[0] {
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
		return daemon.Main(version, stderr)
	}
	if cli.Has(args[0]) {
		env, err := cli.FromOS(os.Stdin, stdout, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "jackstay: %v\n", err)
			return cli.ExitError
		}
		return cli.Main(args, env)
	}
	fmt.Fprintf(stderr, "jackstay: unknown command %q\n\n%s\n", args[0], usage)
	return 2
}

var usage = `usage: jackstay <command> [arguments]

Commands:

` + cli.Usage() + `

Run by jackstay itself:

  daemon               run the daemon for $JACKSTAY_HOME (default ~/.jackstay);
                       commands start it when they need it
  shim <attempt-dir>   supervise one child process (started by the daemon)

Exit codes: 0 ok, 1 error, 2 usage, 3 refused.`
