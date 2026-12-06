package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitError   = 1
	ExitUsage   = 2
	ExitRefused = 3
)

// Defaults for Env fields left zero.
const (
	// DefaultWait is how long a command waits for the daemon's reply.
	DefaultWait = 30 * time.Second
	// DefaultPoll is how often attach reads the journal again.
	DefaultPoll = 250 * time.Millisecond
)

// Terminal is an interactive terminal: attach prompts on one at an open
// gate. It is an interface so tests can script the answers.
type Terminal interface {
	// ReadLine shows prompt and returns the line typed, without its line
	// feed.
	ReadLine(prompt string) (string, error)
}

// Env is everything a command uses from its process, so that tests can
// give their own.
type Env struct {
	// Home is the data directory.
	Home string
	// Exe is the jackstay binary a daemon is started from.
	Exe string
	// Dir is the working directory.
	Dir string
	// Stdin is where `answer -` reads its answer; nil reads nothing.
	Stdin io.Reader
	// Stdout and Stderr are where output and errors go.
	Stdout, Stderr io.Writer
	// TTY says Stdout is a terminal: text from the journal, blobs and the
	// repository is then written with its control characters made visible
	// (see visible), unless a command's --raw asks for the bytes. A
	// non-nil Term implies it.
	TTY bool
	// Getenv reads one variable of the caller's environment; Environ lists
	// them all as KEY=VALUE (what `run` captures from).
	Getenv  func(string) string
	Environ func() []string
	// Term is the terminal, or nil when stdin or stdout is not one: then
	// nothing prompts and `run` does not attach.
	Term Terminal
	// Version is the jackstay version, as `jackstay version` prints it
	// (doctor reports it).
	Version string
	// Wait is how long a command waits for its reply (DefaultWait if
	// zero); Poll is how often attach looks again (DefaultPoll if zero).
	Wait, Poll time.Duration
}

// FromOS returns the Env of this process: JACKSTAY_HOME (default
// ~/.jackstay), this executable, the working directory, and a Terminal
// when both stdin and stdout are terminals.
func FromOS(stdin *os.File, stdout, stderr io.Writer) (Env, error) {
	home := os.Getenv("JACKSTAY_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return Env{}, fmt.Errorf("cli: no data directory: %w", err)
		}
		home = filepath.Join(h, ".jackstay")
	}
	exe, err := os.Executable()
	if err != nil {
		return Env{}, fmt.Errorf("cli: %w", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return Env{}, fmt.Errorf("cli: %w", err)
	}
	env := Env{Home: home, Exe: exe, Dir: dir, Stdin: stdin, Stdout: stdout, Stderr: stderr, Getenv: os.Getenv, Environ: os.Environ}
	if out, ok := stdout.(*os.File); ok && isTerminal(out) {
		env.TTY = true
		if isTerminal(stdin) {
			env.Term = &ttyTerm{in: bufio.NewReader(stdin), out: stdout}
		}
	}
	return env, nil
}

// ttyTerm is the Terminal of a real terminal.
type ttyTerm struct {
	in  *bufio.Reader
	out io.Writer
}

func (t *ttyTerm) ReadLine(prompt string) (string, error) {
	t.out.Write(visible([]byte(prompt)))
	line, err := t.in.ReadString('\n')
	if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// cmd is one command being run.
type cmd struct {
	name string
	env  Env
	// raw is set by a command's --raw: its output is written as it is,
	// even to a terminal.
	raw bool
}

// write writes b to stdout: as it is, or through visible when stdout is a
// terminal and --raw was not given.
func (c *cmd) write(b []byte) {
	if (c.env.TTY || c.env.Term != nil) && !c.raw {
		b = visible(b)
	}
	c.env.Stdout.Write(b)
}

// out writes one line to stdout.
func (c *cmd) out(format string, args ...any) { c.write(fmt.Appendf(nil, format+"\n", args...)) }

// errLine writes one line to stderr. Its control characters are always
// made visible: an error message is never data to pass through.
func (c *cmd) errLine(format string, args ...any) {
	c.env.Stderr.Write(visible(fmt.Appendf(nil, format, args...)))
}

// fail reports an error and returns ExitError.
func (c *cmd) fail(format string, args ...any) int {
	c.errLine("jackstay %s: %s\n", c.name, fmt.Sprintf(format, args...))
	return ExitError
}

// usage reports a usage error and returns ExitUsage.
func (c *cmd) usage(format string, args ...any) int {
	c.errLine("jackstay %s: %s\nusage: %s\n", c.name, fmt.Sprintf(format, args...), commands[c.name].usage)
	return ExitUsage
}

// refuse reports a refusal and returns ExitRefused.
func (c *cmd) refuse(format string, args ...any) int {
	c.errLine("jackstay %s: %s\n", c.name, fmt.Sprintf(format, args...))
	return ExitRefused
}

// note writes a remark that is not an error to stderr.
func (c *cmd) note(format string, args ...any) {
	c.errLine("jackstay %s: %s\n", c.name, fmt.Sprintf(format, args...))
}

// flags returns an empty flag set for the command; errors are reported by
// parse.
func (c *cmd) flags() *flag.FlagSet {
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parse parses args with fs, allowing flags after positional arguments,
// and returns the positional ones. Everything after "--" is positional.
func (c *cmd) parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return append(pos, tail...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

type command struct {
	run   func(c *cmd, args []string) int
	usage string
	help  string
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"init":    {initCmd, "jackstay init [--force] [--check CMD]...", "write the default workflow and prompts into .jackstay/"},
		"run":     {runCmd, `jackstay run [--workflow FILE] [--detach] "<intent>"`, "start a run in this repository"},
		"status":  {statusCmd, "jackstay status [--all] [--json] [run]", "list runs, or one run's stages"},
		"attach":  {attachCmd, "jackstay attach <run>", "follow a run; prompt at its gates"},
		"gates":   {gatesCmd, "jackstay gates [--json] [run]", "list open gates"},
		"approve": {approveCmd, "jackstay approve <gate> [--run RUN] [--comment TEXT]", "approve a gate"},
		"reject":  {rejectCmd, `jackstay reject <gate> [--run RUN] --comment "<why>"`, "reject a gate"},
		"decide":  {decideCmd, "jackstay decide <gate> <choice> [--run RUN] [--comment TEXT]", "answer a gate with one of its options (succeeded, failed, rerun; extend, stop)"},
		"answer":  {answerCmd, "jackstay answer <gate> <text|-> [--run RUN] [--choice N]", "answer an agent's question"},
		"show":    {showCmd, "jackstay show [--json] <run>", "show a run and its attempts"},
		"diff":    {diffCmd, "jackstay diff [--raw] <run> [gate]", "print a gate's patch, or the run's change so far"},
		"log":     {logCmd, "jackstay log [--raw] <run>", "print a run's journal"},
		"verify":  {verifyCmd, "jackstay verify [--repo DIR] [--ref REF] [run]", "check the journals, blobs and commits"},
		"cancel":  {cancelCmd, "jackstay cancel <run> [--reason TEXT]", "cancel a run"},
		"retry":   {retryCmd, "jackstay retry [--fresh] <run> [stage]", "retry a failed run"},
		"up":      {upCmd, "jackstay up", "start the daemon"},
		"down":    {downCmd, "jackstay down", "stop the daemon and keep it stopped"},
		"clean":   {cleanCmd, "jackstay clean [--all] [--force] [--dry-run] [run...]", "remove the worktrees, refs and merged branches of runs that have ended"},
		"doctor":  {doctorCmd, "jackstay doctor [--json]", "check git, the data dir, the agent CLIs and this repository's workflow"},
	}
}

// Names lists the commands Main runs, in the order Usage shows them.
var Names = []string{"init", "run", "status", "attach", "gates", "approve", "reject", "decide", "answer", "show", "diff", "log", "verify", "cancel", "retry", "clean", "up", "down", "doctor"}

// Has reports whether name is a command Main runs.
func Has(name string) bool {
	_, ok := commands[name]
	return ok
}

// Usage returns one line per command.
func Usage() string {
	var b strings.Builder
	for _, n := range Names {
		fmt.Fprintf(&b, "  %-58s %s\n", commands[n].usage[len("jackstay "):], commands[n].help)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Main runs the command args[0] with the rest of args and returns its exit
// code.
func Main(args []string, env Env) int {
	if env.Wait <= 0 {
		env.Wait = DefaultWait
	}
	if env.Poll <= 0 {
		env.Poll = DefaultPoll
	}
	if env.Getenv == nil {
		env.Getenv = func(string) string { return "" }
	}
	if env.Environ == nil {
		env.Environ = func() []string { return nil }
	}
	if len(args) == 0 {
		fmt.Fprintf(env.Stderr, "usage: jackstay <command> [arguments]\n%s\n", Usage())
		return ExitUsage
	}
	cm, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(env.Stderr, "jackstay: unknown command %q\n", args[0])
		return ExitUsage
	}
	return cm.run(&cmd{name: args[0], env: env}, args[1:])
}
