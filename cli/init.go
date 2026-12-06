package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ravistakumar/jackstay/workflow"
)

// initCmd is `jackstay init`: it writes the built-in default workflow, with
// the repository's checks, and the built-in prompts into .jackstay/ at the
// root of the repository, for you to edit. It does not contact the daemon.
func initCmd(c *cmd, args []string) int {
	flags := c.flags()
	force := flags.Bool("force", false, "")
	var given []string
	flags.Func("check", "", func(s string) error {
		switch {
		case strings.TrimSpace(s) == "":
			return errors.New("a --check command must not be empty")
		case !utf8.ValidString(s):
			return errors.New("a --check command must be valid UTF-8")
		}
		given = append(given, s)
		return nil
	})
	pos, err := c.parse(flags, args)
	if err != nil {
		return c.usage("%v", err)
	}
	if len(pos) > 0 {
		return c.usage("init takes no arguments (got %q)", pos[0])
	}
	root, code := repoRoot(c)
	if code != ExitOK {
		return code
	}

	checks := workflow.Checks{Run: given}
	if len(given) == 0 {
		checks, err = workflow.DetectChecks(root)
		if errors.Is(err, workflow.ErrNoChecks) {
			return c.fail("no checks detected in %s (no go.mod, package.json with a test script, Cargo.toml, "+
				"pyproject.toml, pytest.ini or Makefile with a test target): name them with --check CMD, once per command", root)
		} else if err != nil {
			return c.fail("%v", err)
		}
	}

	type file struct {
		path string
		data []byte
	}
	dir := filepath.Join(root, ".jackstay")
	files := []file{{filepath.Join(dir, "workflow.yaml"), workflow.DefaultWorkflow(checks)}}
	for _, n := range []string{workflow.BuiltinSpec, workflow.BuiltinImplement, workflow.BuiltinReview} {
		p, _ := workflow.BuiltinPrompt(n)
		files = append(files, file{filepath.Join(dir, "prompts", n+".md"), p})
	}

	// Check everything before writing anything.
	for _, f := range files {
		// .jackstay or .jackstay/prompts as a link would have init write
		// wherever a hostile repository points it.
		if err := noLinkAbove(root, f.path); err != nil {
			return c.fail("%v", err)
		}
	}
	for _, d := range []string{dir, filepath.Join(dir, "prompts")} {
		if fi, err := os.Lstat(d); err == nil && !fi.IsDir() {
			return c.fail("%s is not a directory", d)
		}
	}
	jsonPath := filepath.Join(dir, "workflow.json")
	if _, err := os.Lstat(jsonPath); err == nil {
		return c.fail("%s exists, and init writes workflow.yaml: two workflow files is an error. "+
			"Remove workflow.json first to use the default workflow, or keep it and skip init", jsonPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c.fail("%v", err)
	}
	for _, f := range files {
		fi, err := os.Lstat(f.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return c.fail("%v", err)
		case !*force:
			return c.fail("%s already exists; pass --force to overwrite the workflow and the three prompts", f.path)
		case fi.IsDir():
			return c.fail("%s is a directory, not a regular file: --force will not replace it", f.path)
		}
	}

	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil {
		return c.fail("%v", err)
	}
	for _, f := range files {
		if err := writeReplace(f.path, f.data); err != nil {
			return c.fail("%v", err)
		}
		c.out("wrote %s", f.path)
	}

	if checks.Kind != "" {
		c.out("checks (detected: %s):", checks.Kind)
	} else {
		c.out("checks (from --check):")
	}
	for _, r := range checks.Run {
		c.out("  %s", r)
	}
	c.out("The workflow's builder uses Claude Code: Claude Code (claude) must be on your PATH when you run")
	c.out("jackstay run. The reviewer runs on Codex (codex) when codex is on your PATH, and on claude when it is not.")
	c.out("next: read and edit %s and the prompts, then commit .jackstay/.", files[0].path)
	return ExitOK
}

// writeReplace writes data to path, mode 0644, by writing a temporary file in
// the same directory and renaming it over path, so that path is never seen
// half written. A symbolic link at path is replaced, not followed.
func writeReplace(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("cli: %w", err)
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
		return fmt.Errorf("cli: writing %s: %w", path, err)
	}
	return nil
}
