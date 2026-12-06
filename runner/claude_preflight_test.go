package runner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Anything at .claude anywhere in the worktree (outside the worktree's own
// .git; a nested .git is checked), whatever its case, is refused before every launch: Claude reads project settings, commands, skills,
// agents and hooks from there, and any of them could change what the next
// invocation may do. Nothing in it is allowed. A link anywhere in the
// worktree whose target names a .claude is refused too, as is a link that
// leads outside the worktree and a worktree that is itself a link; CLAUDE.md and other files are fine.
func TestClaudePreflight(t *testing.T) {
	link := func(target, name string) func(*testing.T, string) {
		return func(t *testing.T, wt string) {
			if err := os.Symlink(target, filepath.Join(wt, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, wt string)
		want  string // empty: no error
	}{
		{"no .claude", func(*testing.T, string) {}, ""},
		{"CLAUDE.md and other files", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "CLAUDE.md"), "x")
			mustWrite(t, filepath.Join(wt, "src", ".claude-notes"), "x")
			mustWrite(t, filepath.Join(wt, "docs", "claude", "x.md"), "x")
		}, ""},
		{"an empty .claude", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".claude")) }, ".claude"},
		{"settings.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.json"), `{"hooks":{}}`)
		}, ".claude"},
		{"settings.local.json", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "settings.local.json"), `{}`)
		}, ".claude"},
		{"commands", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "commands", "x.md"), "x")
		}, ".claude"},
		{"skills", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "skills", "x", "SKILL.md"), "---\nallowed-tools: Bash\n---\n")
		}, ".claude"},
		{"agents", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", "agents", "x.md"), "---\ntools: Bash\n---\n")
		}, ".claude"},
		{"a file named .claude", func(t *testing.T, wt string) { mustWrite(t, filepath.Join(wt, ".claude"), "x") }, ".claude"},
		{"a case variant", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".Claude", "settings.json"), "{}")
		}, ".Claude"},
		{"another case variant", func(t *testing.T, wt string) { mustMkdir(t, filepath.Join(wt, ".CLAUDE")) }, ".CLAUDE"},
		{".claude a link", func(t *testing.T, wt string) {
			link(t.TempDir(), ".claude")(t, wt)
		}, ".claude"},
		{".claude a dangling link", link("/nowhere", ".claude"), ".claude"},
		{"a link to .claude", link(".claude", "x"), "x"},
		{"a link to .Claude/settings.json", link(".Claude/settings.json", "s.json"), "s.json"},
		{"a link elsewhere", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "README.md"), "x")
			link("README.md", "x")(t, wt)
		}, ""},
		{"a nested .claude", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "src", ".claude", "skills", "x", "SKILL.md"), "x")
		}, filepath.Join("src", ".claude")},
		{"a nested case variant", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "pkg", "deep", ".Claude", "commands"))
		}, filepath.Join("pkg", "deep", ".Claude")},
		{"a nested link to the top .claude", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "src"))
			link("../.claude", filepath.Join("src", "x"))(t, wt)
		}, filepath.Join("src", "x")},
		{"a nested link into a .CLAUDE elsewhere", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "a", "b"))
			link("/elsewhere/.CLAUDE/settings.json", filepath.Join("a", "b", "s"))(t, wt)
		}, filepath.Join("a", "b", "s")},
		{"a nested link that only resolves to .claude", func(t *testing.T, wt string) {
			// "c/../.claude" names .claude only once resolved against its
			// directory; as text its components include .claude too.
			mustMkdir(t, filepath.Join(wt, "d"))
			link("c/../.claude", filepath.Join("d", "l"))(t, wt)
		}, filepath.Join("d", "l")},
		{"a nested link elsewhere", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "README.md"), "x")
			mustMkdir(t, filepath.Join(wt, "src"))
			link("../README.md", filepath.Join("src", "r"))(t, wt)
		}, ""},
		{"the worktree's .git a directory", func(t *testing.T, wt string) {
			mustRemove(t, filepath.Join(wt, ".git"))
			mustMkdir(t, filepath.Join(wt, ".git", "objects"))
		}, "linked worktree"},
		{"the worktree's .git a link", func(t *testing.T, wt string) {
			mustRemove(t, filepath.Join(wt, ".git"))
			link(t.TempDir(), ".git")(t, wt)
		}, "linked worktree"},
		{"no .git", func(t *testing.T, wt string) { mustRemove(t, filepath.Join(wt, ".git")) }, "linked worktree"},
		{"a link into a .git directory put in place of the gitfile", func(t *testing.T, wt string) {
			mustRemove(t, filepath.Join(wt, ".git"))
			mustWrite(t, filepath.Join(wt, ".git", "payload", ".claude", "settings.json"), "{}")
			link(".git/payload", "src")(t, wt)
		}, "linked worktree"},
		{"a link to the gitfile", link(".git", "g"), "the worktree's .git"},
		{"a link to the gitfile in another case", func(t *testing.T, wt string) {
			if _, err := os.Lstat(filepath.Join(wt, ".GIT")); err != nil {
				t.Skip("a case-sensitive file system: .GIT is another name")
			}
			link(".GIT", "g")(t, wt)
		}, "the worktree's .git"},
		{"a .claude inside a nested .git", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "sub", ".git", ".claude"))
		}, filepath.Join("sub", ".git", ".claude")},
		{"a nested .git without .claude", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "sub", ".git", "config"), "x")
		}, ""},
		{"a link to a directory outside that holds a .claude", func(t *testing.T, wt string) {
			outside := t.TempDir()
			mustMkdir(t, filepath.Join(outside, ".claude"))
			mustMkdir(t, filepath.Join(wt, "vendor"))
			link(outside, filepath.Join("vendor", "x"))(t, wt)
		}, "outside the worktree"},
		{"a link to a file outside", func(t *testing.T, wt string) {
			outside := t.TempDir()
			mustWrite(t, filepath.Join(outside, "f"), "x")
			link(filepath.Join(outside, "f"), "f")(t, wt)
		}, "outside the worktree"},
		{"a relative link that climbs out", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "src"))
			link("../../elsewhere", filepath.Join("src", "x"))(t, wt)
		}, "cannot be resolved"},
		{"a dangling link outside", link("/nowhere/x", "y"), "cannot be resolved"},
		{"a relative link that climbs out to something", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "src"))
			mustWrite(t, filepath.Join(filepath.Dir(wt), "sibling-file"), "x")
			link("../../sibling-file", filepath.Join("src", "x"))(t, wt)
		}, "outside the worktree"},
		{"a link inside by its absolute path", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, "README.md"), "x")
			link(filepath.Join(wt, "README.md"), "r")(t, wt)
		}, ""},
		{"a link inside by the worktree's real path", func(t *testing.T, wt string) {
			real, err := filepath.EvalSymlinks(wt)
			if err != nil {
				t.Fatal(err)
			}
			mustMkdir(t, filepath.Join(wt, "d"))
			link(filepath.Join(real, "d"), "r")(t, wt)
		}, ""},
		{"a dangling link inside", link("missing/file", "m"), "cannot be resolved"},
		{"a link loop", func(t *testing.T, wt string) {
			link("l2", "l1")(t, wt)
			link("l1", "l2")(t, wt)
		}, "cannot be resolved"},
		// Claude Code itself makes <cwd>/.claude/.cc-writes, where it stages
		// atomic writes (seen live with 2.1.326 after an Edit); a top
		// .claude that holds only that directory is Claude's own and is
		// allowed. Anything else beside it, or the same names elsewhere or
		// in another form, is refused.
		{"Claude's own .claude/.cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude", ".cc-writes"))
		}, ""},
		{"a staged write in .cc-writes", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", ".cc-writes", "tmp-123"), "x")
		}, ""},
		{".cc-writes beside settings.json", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude", ".cc-writes"))
			mustWrite(t, filepath.Join(wt, ".claude", "settings.json"), "{}")
		}, ".claude"},
		{".cc-writes a file", func(t *testing.T, wt string) {
			mustWrite(t, filepath.Join(wt, ".claude", ".cc-writes"), "x")
		}, ".claude"},
		{".cc-writes a link", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude"))
			link(t.TempDir(), filepath.Join(".claude", ".cc-writes"))(t, wt)
		}, ".claude"},
		{"a .claude inside .cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude", ".cc-writes", ".claude"))
		}, filepath.Join(".claude", ".cc-writes", ".claude")},
		{"a link out of .cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude", ".cc-writes"))
			link(t.TempDir(), filepath.Join(".claude", ".cc-writes", "x"))(t, wt)
		}, "outside the worktree"},
		{"a nested .claude/.cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, "src", ".claude", ".cc-writes"))
		}, filepath.Join("src", ".claude")},
		{"a case variant of .claude/.cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".Claude", ".cc-writes"))
		}, ".Claude"},
		{"a case variant of .cc-writes", func(t *testing.T, wt string) {
			mustMkdir(t, filepath.Join(wt, ".claude", ".CC-Writes"))
		}, ".claude"},
		{"a link through a linked parent with ..", func(t *testing.T, wt string) {
			// b's text cleans to wt/f, inside; the kernel goes through z
			// to outside/deep/.. and finds no f there.
			outside := t.TempDir()
			mustMkdir(t, filepath.Join(outside, "deep"))
			link(filepath.Join(outside, "deep"), "z")(t, wt)
			mustWrite(t, filepath.Join(wt, "f"), "x")
			link("z/../f", "b")(t, wt)
		}, "link b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt := gitfileWorktree(t)
			tc.setup(t, wt)
			turn := claudeTurn()
			turn.Workdir = wt
			err := NewClaude("/opt/jackstay/bin/jackstay").Preflight(turn)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Preflight: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Preflight: %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

// A worktree that is itself a link is refused.
func TestClaudePreflightWorktreeLink(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	if err := os.Symlink(t.TempDir(), wt); err != nil {
		t.Fatal(err)
	}
	turn := claudeTurn()
	turn.Workdir = wt
	if err := NewClaude("jackstay").Preflight(turn); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("Preflight: %v", err)
	}
}

// The fake runner has no settings to check: it is not a Preflighter.
func TestFakeIsNoPreflighter(t *testing.T) {
	var r Runner = NewFake("jackstay", nil)
	if _, ok := r.(Preflighter); ok {
		t.Fatal("the fake runner checks its worktree")
	}
	var c Runner = NewClaude("jackstay")
	if _, ok := c.(Preflighter); !ok {
		t.Fatal("Claude's runner does not check its worktree")
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, name, s string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(name))
	if err := os.WriteFile(name, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The walk is bounded: a worktree with more entries than the bound is
// refused rather than handed over unchecked.
func TestClaudePreflightBound(t *testing.T) {
	wt := gitfileWorktree(t)
	for i := range 20 {
		mustWrite(t, filepath.Join(wt, "d", fmt.Sprintf("f%02d", i)), "x")
	}
	turn := claudeTurn()
	turn.Workdir = wt
	old := preflightMaxEntries
	preflightMaxEntries = 10
	defer func() { preflightMaxEntries = old }()
	if err := NewClaude("jackstay").Preflight(turn); err == nil || !strings.Contains(err.Error(), "more than 10") {
		t.Fatalf("Preflight: %v", err)
	}
}

// How long Preflight takes: on a tree of 20000 files in 400 directories,
// and on the directory JACKSTAY_PREFLIGHT_DIR names, if set (an export of
// this repository, say, with a gitfile .git added). Logged, for the report; -v shows it.
func TestClaudePreflightTime(t *testing.T) {
	wt := gitfileWorktree(t)
	for d := range 400 {
		dir := filepath.Join(wt, fmt.Sprintf("d%03d", d/20), fmt.Sprintf("e%02d", d%20))
		mustMkdir(t, dir)
		for f := range 50 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.go", f)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	dirs := []string{wt}
	if d := os.Getenv("JACKSTAY_PREFLIGHT_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	for _, d := range dirs {
		turn := claudeTurn()
		turn.Workdir = d
		start := time.Now()
		err := NewClaude("jackstay").Preflight(turn)
		t.Logf("Preflight of %s: %v in %v", d, err, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
	}
}

// gitfileWorktree is an empty linked worktree: a directory whose .git is
// a gitfile, as git worktree add makes it.
func gitfileWorktree(t *testing.T) string {
	t.Helper()
	wt := t.TempDir()
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: /repo/.git/worktrees/wt\n")
	return wt
}

func mustRemove(t *testing.T, name string) {
	t.Helper()
	if err := os.RemoveAll(name); err != nil {
		t.Fatal(err)
	}
}

// The walk itself, not only ownOnly's snapshot of .claude, refuses any
// direct child of an allowed top .claude other than the .cc-writes
// directory: an entry that appears between that snapshot and the walk
// reaching it (a leftover process writing settings.json) is refused by
// name.
func TestClaudeOwnChild(t *testing.T) {
	wt := t.TempDir()
	for _, d := range []string{".claude/.cc-writes", ".claude/.CC-WRITES", ".claude/x/.cc-writes", ".cc-writes"} {
		if err := os.MkdirAll(filepath.Join(wt, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(wt, ".claude", "settings.json"), "{}")
	mustWrite(t, filepath.Join(wt, ".claude", ".cc-writes", "f"), "x")
	if err := os.Symlink(".cc-writes", filepath.Join(wt, ".claude", "lnk")); err != nil {
		t.Fatal(err)
	}
	entry := func(rel string) fs.DirEntry {
		fi, err := os.Lstat(filepath.Join(wt, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return fs.FileInfoToDirEntry(fi)
	}
	for _, tc := range []struct {
		rel       string
		child, ok bool
	}{
		{".claude/.cc-writes", true, true},
		{".claude/.CC-WRITES", true, false},
		{".claude/settings.json", true, false},
		{".claude/lnk", true, false},
		{".claude/x", true, false},
		{".claude/.cc-writes/f", false, false},
		{".claude/x/.cc-writes", false, false},
		{".cc-writes", false, false},
		{".claude", false, false},
	} {
		child, ok := claudeWorktree.ownChild(tc.rel, entry(tc.rel))
		if child != tc.child || ok != tc.ok {
			t.Errorf("ownChild(%s) = %v, %v; want %v, %v", tc.rel, child, ok, tc.child, tc.ok)
		}
	}
	if child, _ := codexWorktree.ownChild(".codex/x", entry(".claude/.cc-writes")); child {
		t.Error("a check with no own directory has none")
	}
}
