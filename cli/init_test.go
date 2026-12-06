package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravistakumar/jackstay/workflow"
)

// initFiles are the files init writes, relative to the repository root.
var initFiles = []string{
	".jackstay/workflow.yaml",
	".jackstay/prompts/spec.md",
	".jackstay/prompts/implement.md",
	".jackstay/prompts/review.md",
}

// assertInitWrote checks that root holds what init writes for checks: the
// default workflow and the built-in prompts, each 0644, that the workflow
// parses and passes run's prompt check, and that no temporary file is left.
func assertInitWrote(t *testing.T, root string, checks workflow.Checks) {
	t.Helper()
	want := map[string][]byte{".jackstay/workflow.yaml": workflow.DefaultWorkflow(checks)}
	for _, n := range []string{"spec", "implement", "review"} {
		p, _ := workflow.BuiltinPrompt(n)
		want[".jackstay/prompts/"+n+".md"] = p
	}
	for name, w := range want {
		path := filepath.Join(root, filepath.FromSlash(name))
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: mode %v, want a regular file with 0644", name, fi.Mode())
		}
		if got, _ := os.ReadFile(path); string(got) != string(w) {
			t.Errorf("%s =\n%s\nwant\n%s", name, got, w)
		}
	}
	path, err := workflow.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := workflow.Parse(path, mustRead(t, path))
	if err != nil {
		t.Fatalf("the workflow init wrote: %v", err)
	}
	if _, err := collectFiles(root, wf); err != nil {
		t.Errorf("the workflow init wrote fails run's prompt check: %v", err)
	}
	_, i, _ := wf.Stage("verify")
	if !reflect.DeepEqual(wf.Stages[i].Run, checks.Run) {
		t.Errorf("verify runs %q, want %q", wf.Stages[i].Run, checks.Run)
	}
	for _, dir := range []string{".jackstay", ".jackstay/prompts"} {
		entries, _ := os.ReadDir(filepath.Join(root, dir))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tmp") || strings.HasPrefix(e.Name(), ".") {
				t.Errorf("%s/%s left behind", dir, e.Name())
			}
		}
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// assertNoneWritten fails if any file init writes exists under root.
func assertNoneWritten(t *testing.T, root string, except ...string) {
	t.Helper()
	for _, name := range initFiles {
		if slices.Contains(except, name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); err == nil {
			t.Errorf("%s exists: a refused init wrote it", name)
		}
	}
}

// writeFile writes content to root/name, making its directory.
func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// init, run from a subdirectory, writes the default workflow with the
// detected checks and the prompts at the repository's root, says what it
// did, and does not contact the daemon.
func TestInit(t *testing.T) {
	home := newHome(t)
	root := initRepo(t, "")
	writeFile(t, root, "go.mod", "module x\n")
	sub := filepath.Join(root, "a", "b")
	os.MkdirAll(sub, 0o755)

	env, _, _ := testEnv(t, home, sub)
	r := cliRun(t, env, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	assertInitWrote(t, root, workflow.Checks{Kind: "go", Run: []string{"go build ./...", "go test ./..."}})
	for _, want := range []string{
		filepath.Join(root, ".jackstay", "workflow.yaml"),
		filepath.Join(root, ".jackstay", "prompts", "spec.md"),
		filepath.Join(root, ".jackstay", "prompts", "implement.md"),
		filepath.Join(root, ".jackstay", "prompts", "review.md"),
		"go", "go build ./...", "go test ./...",
		"Claude Code (claude) must be on your PATH", "The reviewer runs on Codex (codex) when codex is on your PATH",
		"and on claude when it is not", "next:",
	} {
		if !strings.Contains(r.out, want) {
			t.Errorf("output does not mention %q:\n%s", want, r.out)
		}
	}
	if strings.Contains(r.out, "not supported") {
		t.Errorf("init says a runner is not supported:\n%s", r.out)
	}
	if strings.Contains(r.out, "cannot run agent stages") {
		t.Errorf("init says agent stages cannot run:\n%s", r.out)
	}
	if _, err := os.Lstat(filepath.Join(sub, ".jackstay")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("init wrote in the working directory, not the repository root")
	}
	assertNothingSent(t, home)
}

// --check, repeated, replaces detection; quoting survives.
func TestInitCheck(t *testing.T) {
	home := newHome(t)
	root := initRepo(t, "")
	writeFile(t, root, "go.mod", "module x\n")
	env, _, _ := testEnv(t, home, root)
	cmds := []string{"make ci", `./x "a: b" 'c' # d`}
	r := cliRun(t, env, "init", "--check", cmds[0], "--check="+cmds[1])
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	assertInitWrote(t, root, workflow.Checks{Run: cmds})
	if !strings.Contains(r.out, "--check") || strings.Contains(r.out, "go build") {
		t.Errorf("output does not say the checks came from --check:\n%s", r.out)
	}

	// No detection needed with --check.
	env, _, _ = testEnv(t, home, initRepo(t, ""))
	if r := cliRun(t, env, "init", "--check", "true"); r.code != ExitOK {
		t.Fatalf("init --check in a repository with nothing to detect: %+v", r)
	}
	assertNothingSent(t, home)
}

// --force overwrites the four files, and only them.
func TestInitForce(t *testing.T) {
	home := newHome(t)
	root := initRepo(t, "")
	writeFile(t, root, "Cargo.toml", "")
	for _, name := range initFiles {
		writeFile(t, root, name, "old\n")
	}
	writeFile(t, root, ".jackstay/prompts/mine.md", "mine\n")
	env, _, _ := testEnv(t, home, root)
	if r := cliRun(t, env, "init", "--force"); r.code != ExitOK {
		t.Fatalf("init --force: %+v", r)
	}
	assertInitWrote(t, root, workflow.Checks{Kind: "cargo", Run: []string{"cargo build", "cargo test"}})
	if got := string(mustRead(t, filepath.Join(root, ".jackstay", "prompts", "mine.md"))); got != "mine\n" {
		t.Errorf("init --force changed another file: %q", got)
	}
	assertNothingSent(t, home)
}

func TestInitRefusals(t *testing.T) {
	home := newHome(t)
	noRepo := t.TempDir()
	empty := filepath.Join(t.TempDir(), "empty")
	os.MkdirAll(empty, 0o755)
	gitT(t, empty, "init", "-q", "-b", "main", "--template=")
	nothing := initRepo(t, "")

	type setup func(t *testing.T, root string)
	for _, c := range []struct {
		name  string
		dir   string // when not a new repository with go.mod
		setup setup
		args  []string
		code  int
		want  []string
		keep  []string // files the setup made, which must be unchanged
	}{
		{name: "outside a repo", dir: noRepo, code: 1, want: []string{"not inside a git repository"}},
		{name: "no commits", dir: empty, code: 1, want: []string{"no commits"}},
		{name: "nothing detected", dir: nothing, code: 1, want: []string{"no checks detected", "--check"}},
		{name: "an argument", args: []string{"x"}, code: 2, want: []string{"usage"}},
		{name: "an empty --check", args: []string{"--check", ""}, code: 2, want: []string{"--check", "usage"}},
		{name: "an unknown flag", args: []string{"--frce"}, code: 2, want: []string{"usage"}},
		{name: "workflow.yaml exists", setup: func(t *testing.T, root string) { writeFile(t, root, ".jackstay/workflow.yaml", "old\n") },
			code: 1, want: []string{"workflow.yaml already exists", "--force"}, keep: []string{".jackstay/workflow.yaml"}},
		{name: "a prompt exists", setup: func(t *testing.T, root string) { writeFile(t, root, ".jackstay/prompts/review.md", "old\n") },
			code: 1, want: []string{"review.md already exists", "--force"}, keep: []string{".jackstay/prompts/review.md"}},
		{name: "a prompt is a link", setup: func(t *testing.T, root string) {
			os.MkdirAll(filepath.Join(root, ".jackstay", "prompts"), 0o755)
			os.Symlink("/dev/null", filepath.Join(root, ".jackstay", "prompts", "spec.md"))
		}, code: 1, want: []string{"spec.md already exists"}, keep: []string{".jackstay/prompts/spec.md"}},
		{name: "workflow.json exists", setup: func(t *testing.T, root string) { writeFile(t, root, ".jackstay/workflow.json", "{}\n") },
			code: 1, want: []string{"workflow.json", "two workflow files"}},
		{name: "workflow.json exists, with --force", args: []string{"--force"},
			setup: func(t *testing.T, root string) { writeFile(t, root, ".jackstay/workflow.json", "{}\n") },
			code:  1, want: []string{"workflow.json", "two workflow files"}},
		{name: "a prompt is a directory, with --force", args: []string{"--force"},
			setup: func(t *testing.T, root string) {
				os.MkdirAll(filepath.Join(root, ".jackstay", "prompts", "implement.md"), 0o755)
			},
			code: 1, want: []string{"implement.md", "not a regular file"}, keep: []string{".jackstay/prompts/implement.md"}},
		{name: ".jackstay is a link", args: []string{"--force"}, setup: func(t *testing.T, root string) {
			os.Symlink(t.TempDir(), filepath.Join(root, ".jackstay"))
		}, code: 1, want: []string{".jackstay is a symbolic link"}},
		{name: ".jackstay/prompts is a link", args: []string{"--force"}, setup: func(t *testing.T, root string) {
			os.MkdirAll(filepath.Join(root, ".jackstay"), 0o755)
			os.Symlink(t.TempDir(), filepath.Join(root, ".jackstay", "prompts"))
		}, code: 1, want: []string{"prompts is a symbolic link"}},
		{name: ".jackstay is a file", setup: func(t *testing.T, root string) { writeFile(t, root, ".jackstay", "x\n") },
			code: 1, want: []string{".jackstay"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := c.dir
			if dir == "" {
				dir = initRepo(t, "")
				writeFile(t, dir, "go.mod", "module x\n")
			}
			if c.setup != nil {
				c.setup(t, dir)
			}
			before := map[string]string{}
			for _, k := range c.keep {
				p := filepath.Join(dir, filepath.FromSlash(k))
				if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
					before[k] = string(mustRead(t, p))
				}
			}
			env, _, _ := testEnv(t, home, dir)
			r := cliRun(t, env, append([]string{"init"}, c.args...)...)
			if r.code != c.code {
				t.Fatalf("%+v, want code %d", r, c.code)
			}
			for _, w := range c.want {
				if !strings.Contains(r.errOut, w) {
					t.Errorf("error does not mention %q: %s", w, r.errOut)
				}
			}
			assertNoneWritten(t, dir, c.keep...)
			for k, v := range before {
				if got := string(mustRead(t, filepath.Join(dir, filepath.FromSlash(k)))); got != v {
					t.Errorf("%s changed to %q", k, got)
				}
			}
		})
	}
	assertNothingSent(t, home)
}

// A linked .jackstay is refused before anything is written through it.
func TestInitDoesNotWriteThroughALink(t *testing.T) {
	home := newHome(t)
	root := initRepo(t, "")
	writeFile(t, root, "go.mod", "module x\n")
	elsewhere := t.TempDir()
	os.Symlink(elsewhere, filepath.Join(root, ".jackstay"))
	env, _, _ := testEnv(t, home, root)
	if r := cliRun(t, env, "init", "--force"); r.code == ExitOK {
		t.Fatalf("init through a linked .jackstay succeeded: %+v", r)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("init wrote through the link: %v", entries)
	}
}

func TestInitIsACommand(t *testing.T) {
	if !Has("init") || !slices.Contains(Names, "init") || !strings.Contains(Usage(), "init [--force] [--check CMD]...") {
		t.Errorf("init is not registered:\n%s", Usage())
	}
}
