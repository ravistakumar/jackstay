package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// dirWith returns a new directory holding files, by name, with their
// content.
func dirWith(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const testScript = `{"name": "x", "scripts": {"test": "vitest run"}}`

func TestDetectChecks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		kind  string
		run   []string
	}{
		{"go", map[string]string{"go.mod": "module x\n"}, "go", []string{"go build ./...", "go test ./..."}},
		{"npm without a lockfile", map[string]string{"package.json": testScript}, "node", []string{"npm test"}},
		{"npm", map[string]string{"package.json": testScript, "package-lock.json": "{}"}, "node", []string{"npm test"}},
		{"pnpm", map[string]string{"package.json": testScript, "pnpm-lock.yaml": ""}, "node", []string{"pnpm test"}},
		{"yarn", map[string]string{"package.json": testScript, "yarn.lock": ""}, "node", []string{"yarn test"}},
		{"bun.lock", map[string]string{"package.json": testScript, "bun.lock": ""}, "node", []string{"bun run test"}},
		{"bun.lockb", map[string]string{"package.json": testScript, "bun.lockb": ""}, "node", []string{"bun run test"}},
		{"pnpm before yarn", map[string]string{"package.json": testScript, "yarn.lock": "", "pnpm-lock.yaml": "", "package-lock.json": ""},
			"node", []string{"pnpm test"}},
		{"yarn before bun", map[string]string{"package.json": testScript, "yarn.lock": "", "bun.lockb": ""}, "node", []string{"yarn test"}},
		{"bun before npm", map[string]string{"package.json": testScript, "bun.lock": "", "package-lock.json": ""}, "node", []string{"bun run test"}},
		{"cargo", map[string]string{"Cargo.toml": "[package]\n"}, "cargo", []string{"cargo build", "cargo test"}},
		{"pyproject", map[string]string{"pyproject.toml": "[project]\n"}, "python", []string{"pytest"}},
		{"pytest.ini", map[string]string{"pytest.ini": "[pytest]\n"}, "python", []string{"pytest"}},
		{"make", map[string]string{"Makefile": "build:\n\tcc x.c\n\ntest: build\n\t./x\n"}, "make", []string{"make test"}},
		{"make, space before the colon", map[string]string{"Makefile": "test : build\n"}, "make", []string{"make test"}},
		{"make, double colon", map[string]string{"Makefile": ".PHONY: test\ntest::\n\t./x\n"}, "make", []string{"make test"}},

		{"go before node", map[string]string{"go.mod": "module x\n", "package.json": testScript}, "go", []string{"go build ./...", "go test ./..."}},
		{"node before cargo", map[string]string{"package.json": testScript, "Cargo.toml": ""}, "node", []string{"npm test"}},
		{"cargo before python", map[string]string{"Cargo.toml": "", "pyproject.toml": ""}, "cargo", []string{"cargo build", "cargo test"}},
		{"python before make", map[string]string{"pytest.ini": "", "Makefile": "test:\n"}, "python", []string{"pytest"}},

		{"package.json without scripts falls through", map[string]string{"package.json": `{"name": "x"}`, "Cargo.toml": ""},
			"cargo", []string{"cargo build", "cargo test"}},
		{"package.json without a test script falls through", map[string]string{"package.json": `{"scripts": {"build": "tsc"}}`, "pytest.ini": ""},
			"python", []string{"pytest"}},
		{"an empty test script falls through", map[string]string{"package.json": `{"scripts": {"test": ""}}`, "Makefile": "test:\n"},
			"make", []string{"make test"}},
		{"a test script that is not a string falls through", map[string]string{"package.json": `{"scripts": {"test": 1}}`, "Makefile": "test:\n"},
			"make", []string{"make test"}},
		{"scripts that is not an object falls through", map[string]string{"package.json": `{"scripts": ["test"]}`, "Makefile": "test:\n"},
			"make", []string{"make test"}},
		{"a broken package.json falls through", map[string]string{"package.json": `{"scripts": {"test": "jest"`, "Makefile": "test:\n"},
			"make", []string{"make test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DetectChecks(dirWith(t, tc.files))
			if err != nil {
				t.Fatalf("DetectChecks: %v", err)
			}
			if want := (Checks{Kind: tc.kind, Run: tc.run}); !reflect.DeepEqual(got, want) {
				t.Errorf("DetectChecks = %+v, want %+v", got, want)
			}
		})
	}
}

func TestDetectChecksNone(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"empty":                               nil,
		"other files only":                    {"README.md": "hi\n", "main.c": ""},
		"package.json without a test script":  {"package.json": `{"scripts": {"start": "node ."}}`, "yarn.lock": ""},
		"Makefile without a test target":      {"Makefile": "build:\n\tcc x.c\ntests:\n\t./x\nlint test:\n\ntest := 1\ntest ::= 2\n\ttest:\n# test:\n"},
		"Makefile naming test only in .PHONY": {"Makefile": ".PHONY: test\nall:\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := DetectChecks(dirWith(t, files))
			if !errors.Is(err, ErrNoChecks) {
				t.Fatalf("DetectChecks = %+v, %v; want ErrNoChecks", got, err)
			}
		})
	}
	if msg := ErrNoChecks.Error(); !strings.Contains(msg, "--check") || !strings.Contains(msg, "verify") {
		t.Errorf("ErrNoChecks does not say how to set checks: %q", msg)
	}
}

// A file that is a symbolic link, or not a regular file, counts as absent:
// a repository's go.mod could link anywhere.
func TestDetectChecksIgnoresLinksAndDirectories(t *testing.T) {
	dir := dirWith(t, map[string]string{"real.mod": "module x\n", "Cargo.toml": ""})
	if err := os.Symlink(filepath.Join(dir, "real.mod"), filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "package.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := DetectChecks(dir)
	if err != nil {
		t.Fatalf("DetectChecks: %v", err)
	}
	if got.Kind != "cargo" {
		t.Errorf("DetectChecks = %+v, want the cargo rule (the linked go.mod and the package.json directory are absent)", got)
	}

	// A linked Makefile is not read either.
	dir = dirWith(t, map[string]string{"real": "test:\n"})
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "Makefile")); err != nil {
		t.Fatal(err)
	}
	if got, err := DetectChecks(dir); !errors.Is(err, ErrNoChecks) {
		t.Errorf("DetectChecks with a linked Makefile = %+v, %v; want ErrNoChecks", got, err)
	}
}

// A package.json or Makefile over the limit is skipped, not an error.
func TestDetectChecksSkipsHugeFiles(t *testing.T) {
	huge := `{"scripts": {"test": "jest"}, "x": "` + strings.Repeat("a", maxDetectFile) + `"}`
	got, err := DetectChecks(dirWith(t, map[string]string{"package.json": huge, "Makefile": "test:\n"}))
	if err != nil || got.Kind != "make" {
		t.Errorf("DetectChecks = %+v, %v; want the make rule", got, err)
	}
}
