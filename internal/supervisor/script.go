package supervisor

import (
	"fmt"
	"strings"
)

// Script returns a POSIX sh script that runs cmds in order, each with
// `sh -c --`, and stops at the first that fails, exiting with its code. Before
// each command it prints a marker line on stdout:
//
//	### jackstay: [i/n] <command>
//
// with any newline in the command shown as a space. Every command reaches
// the script as one single-quoted word, so nothing in it is interpreted by
// the script itself. An empty list gives "exit 0".
//
// An interrupt (SIGINT) to the script's shell takes effect once the running
// command ends: the script then exits with code 130 instead of going on to
// the next command.
func Script(cmds []string) string {
	if len(cmds) == 0 {
		return "exit 0"
	}
	var b strings.Builder
	b.WriteString("trap 'exit 130' INT\n")
	for i, c := range cmds {
		marker := fmt.Sprintf("### jackstay: [%d/%d] %s", i+1, len(cmds), strings.ReplaceAll(c, "\n", " "))
		fmt.Fprintf(&b, "printf '%%s\\n' %s\n", quote(marker))
		// "--" keeps a command that starts with "-" from being taken
		// for options of sh.
		fmt.Fprintf(&b, "sh -c -- %s || exit $?\n", quote(c))
	}
	b.WriteString("exit 0\n")
	return b.String()
}

// quote makes s one single-quoted sh word, writing each single quote in s
// as quote, backslash, quote, quote.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
