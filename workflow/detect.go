package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"

	"github.com/ravistakumar/jackstay/internal/fsread"
)

// ErrNoChecks is returned by [DetectChecks] when nothing in the repository
// says how to build and test it.
var ErrNoChecks = errors.New("workflow: no checks detected (looked for go.mod, a package.json with a test script, " +
	"Cargo.toml, pyproject.toml, pytest.ini and a Makefile with a test target); " +
	"name them with jackstay init --check CMD, or set the verify stage's run in .jackstay/workflow.yaml")

// Checks are the commands that build and test a repository: what the verify
// stage of the built-in default workflow runs.
type Checks struct {
	// Kind names the rule that found them: "go", "node", "cargo", "python"
	// or "make". It is empty for checks someone named.
	Kind string
	// Run is the shell commands, in order.
	Run []string
}

// maxDetectFile bounds a package.json or Makefile that detection reads.
const maxDetectFile = 1 << 20

// makeTest matches a Makefile line that starts a rule for the target test
// (test: or test::, with or without a space before the colon), and not an
// assignment such as test := 1.
var makeTest = regexp.MustCompile(`^test[ \t]*(:|::)([^:=]|$)`)

// DetectChecks works out the check commands of the repository at root from
// the files at its top. The first rule that matches wins:
//
//   - go.mod: go build ./... and go test ./...
//   - package.json with a non-empty string scripts.test: the test command of
//     the package manager its lockfile names (pnpm-lock.yaml, yarn.lock,
//     bun.lock or bun.lockb, in that order), else npm test
//   - Cargo.toml: cargo build and cargo test
//   - pyproject.toml or pytest.ini: pytest
//   - a Makefile with a test target: make test
//
// A file that is a symbolic link or not a regular file counts as absent: it
// is the repository's, and could point anywhere. So does a package.json or
// Makefile over 1 MiB. A package.json that does
// not parse, or has no test script, lets detection go on to the next rule.
// If no rule matches it returns [ErrNoChecks].
func DetectChecks(root string) (Checks, error) {
	has := func(name string) (bool, error) {
		f, _, err := fsread.Open(filepath.Join(root, name))
		if err == nil {
			f.Close()
			return true, nil
		}
		return false, absent(err)
	}
	read := func(name string) ([]byte, error) {
		b, err := fsread.Read(filepath.Join(root, name), maxDetectFile)
		if err != nil {
			return nil, absent(err)
		}
		return b, nil
	}

	if ok, err := has("go.mod"); err != nil {
		return Checks{}, err
	} else if ok {
		return Checks{Kind: "go", Run: []string{"go build ./...", "go test ./..."}}, nil
	}

	pkg, err := read("package.json")
	if err != nil {
		return Checks{}, err
	}
	if pkg != nil && hasTestScript(pkg) {
		pm := "npm test"
		for _, l := range []struct{ file, cmd string }{
			{"pnpm-lock.yaml", "pnpm test"},
			{"yarn.lock", "yarn test"},
			{"bun.lock", "bun run test"},
			{"bun.lockb", "bun run test"},
		} {
			ok, err := has(l.file)
			if err != nil {
				return Checks{}, err
			}
			if ok {
				pm = l.cmd
				break
			}
		}
		return Checks{Kind: "node", Run: []string{pm}}, nil
	}

	if ok, err := has("Cargo.toml"); err != nil {
		return Checks{}, err
	} else if ok {
		return Checks{Kind: "cargo", Run: []string{"cargo build", "cargo test"}}, nil
	}
	for _, name := range []string{"pyproject.toml", "pytest.ini"} {
		if ok, err := has(name); err != nil {
			return Checks{}, err
		} else if ok {
			return Checks{Kind: "python", Run: []string{"pytest"}}, nil
		}
	}

	mk, err := read("Makefile")
	if err != nil {
		return Checks{}, err
	}
	for line := range bytes.Lines(mk) {
		if makeTest.Match(line) {
			return Checks{Kind: "make", Run: []string{"make test"}}, nil
		}
	}
	return Checks{}, ErrNoChecks
}

// absent turns an error opening a file detection looks at into nil when the
// file counts as absent: missing, a symbolic link, not a regular file, or
// (for one detection reads) over maxDetectFile.
func absent(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsread.ErrNotRegular) || errors.Is(err, fsread.ErrTooLarge) {
		return nil
	}
	return fmt.Errorf("workflow: detecting checks: %w", err)
}

// hasTestScript reports whether pkg, a package.json, parses and has a
// non-empty string scripts.test.
func hasTestScript(pkg []byte) bool {
	var p struct {
		Scripts map[string]any `json:"scripts"`
	}
	if json.Unmarshal(pkg, &p) != nil {
		return false
	}
	s, ok := p.Scripts["test"].(string)
	return ok && s != ""
}
