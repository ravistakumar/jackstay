// Command jackstay runs agent-driven software work as durable, stateful
// stages, recorded in a hash-chained journal.
//
// See docs/design.md for how it works.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/jackstay-run/jackstay/internal/shim"
)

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
	}
	fmt.Fprintf(stderr, "jackstay: unknown command %q\n\n%s\n", args[0], usage)
	return 2
}

const usage = `usage: jackstay <command> [arguments]

jackstay is under construction. Commands so far:

  shim <attempt-dir>   supervise one child process (started by the daemon)`
