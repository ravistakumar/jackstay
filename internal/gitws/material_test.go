package gitws

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// materialFixture builds a base commit and a head commit on a run branch that
// exercise every kind of change a gate has to describe: add, modify, delete,
// rename (with a small edit) and a binary file.
type materialFixture struct {
	r          run
	base, head string
}

func newMaterialFixture(t *testing.T) materialFixture {
	t.Helper()
	repo := initRepo(t)
	lines := func(n int, prefix string) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			b.WriteString(prefix)
			b.WriteString(strings.Repeat("x", i))
			b.WriteString("\n")
		}
		return b.String()
	}
	writeFile(t, repo, "mod.txt", lines(10, "m"))
	writeFile(t, repo, "del.txt", lines(7, "d"))
	writeFile(t, repo, "ren_old.txt", lines(20, "r"))
	if err := os.WriteFile(filepath.Join(repo, "bin.dat"), []byte{0, 1, 2, 3, 0, 255, 0, 7}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "fixture base")
	base := gitT(t, repo, "rev-parse", "HEAD")

	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/mat-ab12", Base: base}
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	// add
	writeFile(t, wt.Path, "new.txt", "n1\nn2\nn3\n")
	// modify: +2 -1
	writeFile(t, wt.Path, "mod.txt", strings.Replace(lines(10, "m"), "mxxx\n", "MODIFIED\nEXTRA\n", 1))
	// delete
	if err := os.Remove(filepath.Join(wt.Path, "del.txt")); err != nil {
		t.Fatal(err)
	}
	// rename with one appended line
	if err := os.MkdirAll(filepath.Join(wt.Path, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, wt.Path, "mv", "ren_old.txt", "sub/ren_new.txt")
	f, err := os.OpenFile(filepath.Join(wt.Path, "sub", "ren_new.txt"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("appended\n")
	f.Close()
	// binary
	if err := os.WriteFile(filepath.Join(wt.Path, "bin.dat"), []byte{0, 1, 2, 9, 9, 0, 255, 0, 7, 8}, 0o644); err != nil {
		t.Fatal(err)
	}
	r := run{repo: repo, base: base, wt: wt}
	head, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err != nil {
		t.Fatal(err)
	}
	return materialFixture{r: r, base: base, head: head}
}

func byPath(m Material) map[string]FileStat {
	out := map[string]FileStat{}
	for _, f := range m.Numstat {
		out[f.Path] = f
	}
	return out
}

func TestGateMaterialNumstat(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	m, err := GateMaterial(t.Context(), fx.r.repo, fx.base, fx.head, "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Base != fx.base || m.Head != fx.head {
		t.Errorf("Base/Head = %s/%s, want %s/%s", m.Base, m.Head, fx.base, fx.head)
	}
	got := byPath(m)
	want := map[string]FileStat{
		"new.txt":         {Path: "new.txt", Added: 3},
		"mod.txt":         {Path: "mod.txt", Added: 2, Deleted: 1},
		"del.txt":         {Path: "del.txt", Deleted: 7},
		"sub/ren_new.txt": {Path: "sub/ren_new.txt", OldPath: "ren_old.txt", Added: 1},
		"bin.dat":         {Path: "bin.dat", Binary: true},
	}
	if len(got) != len(want) {
		t.Errorf("numstat has %d entries, want %d: %+v", len(got), len(want), m.Numstat)
	}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("%s: got %+v, want %+v", path, got[path], w)
		}
	}
	if m.Behind != 0 || m.Conflicts {
		t.Errorf("without a base ref: Behind=%d Conflicts=%v, want 0 false", m.Behind, m.Conflicts)
	}
}

func TestGateMaterialPatch(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	m, err := GateMaterial(t.Context(), fx.r.repo, fx.base, fx.head, "")
	if err != nil {
		t.Fatal(err)
	}
	patch := string(m.Patch)
	fullIndex := regexp.MustCompile(`(?m)^index [0-9a-f]{40}\.\.[0-9a-f]{40}`)
	for _, want := range []string{
		"diff --git a/new.txt b/new.txt\nnew file mode 100644\n",
		"diff --git a/del.txt b/del.txt\ndeleted file mode 100644\n",
		"rename from ren_old.txt\nrename to sub/ren_new.txt\n",
		"GIT binary patch\n",
		"+MODIFIED\n",
	} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch lacks %q", want)
		}
	}
	if !fullIndex.MatchString(patch) {
		t.Error("patch does not use full-length object IDs")
	}

	// The strongest check: the patch rebuilds head's tree from base's.
	scratch := filepath.Join(t.TempDir(), "scratch")
	gitT(t, fx.r.repo, "worktree", "add", "-q", "--detach", scratch, fx.base)
	patchFile := filepath.Join(t.TempDir(), "gate.patch")
	if err := os.WriteFile(patchFile, m.Patch, 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, scratch, "apply", "--binary", "--index", patchFile)
	if got, want := gitT(t, scratch, "write-tree"), gitT(t, fx.r.repo, "rev-parse", fx.head+"^{tree}"); got != want {
		t.Errorf("applying the patch gives tree %s, want %s", got, want)
	}
}

func TestGateMaterialPatchIgnoresUserDiffConfig(t *testing.T) {
	cfg := isolatedEnv(t)
	fx := newMaterialFixture(t)
	plain, err := GateMaterial(t.Context(), fx.r.repo, fx.base, fx.head, "")
	if err != nil {
		t.Fatal(err)
	}
	// Settings people really have: they must not change the bytes whose digest
	// an approval is bound to.
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("[diff]\n\tnoprefix = true\n\talgorithm = histogram\n\tcontext = 9\n\tmnemonicPrefix = true\n\trenames = false\n\texternal = /bin/false\n[color]\n\tui = always\n\tdiff = always\n[core]\n\tquotepath = false\n"); err != nil {
		t.Fatal(err)
	}
	withConfig, err := GateMaterial(t.Context(), fx.r.repo, fx.base, fx.head, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain.Patch, withConfig.Patch) {
		t.Errorf("user diff config changed the patch:\n%s", withConfig.Patch)
	}
	if byPath(withConfig)["sub/ren_new.txt"].OldPath != "ren_old.txt" {
		t.Error("user diff config disabled rename detection in the numstat")
	}
}

func TestGateMaterialEmptyDiff(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	m, err := GateMaterial(t.Context(), r.repo, r.base, r.base, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Numstat) != 0 || len(m.Patch) != 0 {
		t.Errorf("numstat=%v patch=%q, want both empty", m.Numstat, m.Patch)
	}
}

func TestGateMaterialResolvesRevisions(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	m, err := GateMaterial(t.Context(), fx.r.repo, fx.base[:10], fx.r.wt.Branch, "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Base != fx.base || m.Head != fx.head {
		t.Errorf("Base/Head = %s/%s, want full IDs %s/%s", m.Base, m.Head, fx.base, fx.head)
	}
}

func TestGateMaterialBaseMoved(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	repo := fx.r.repo
	user := func() string {
		return gitT(t, repo, "status", "--porcelain") + "|" + gitT(t, repo, "rev-parse", "HEAD")
	}

	// main moves on without touching anything the run changed.
	writeFile(t, repo, "other1.txt", "o1\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "main 1")
	writeFile(t, repo, "other2.txt", "o2\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "main 2")

	m, err := GateMaterial(t.Context(), repo, fx.base, fx.head, "main")
	if err != nil {
		t.Fatal(err)
	}
	if m.Behind != 2 || m.Conflicts {
		t.Errorf("Behind=%d Conflicts=%v, want 2 false", m.Behind, m.Conflicts)
	}

	// main now changes a line the run also changed.
	writeFile(t, repo, "mod.txt", strings.Replace(mustRead(t, filepath.Join(repo, "mod.txt")), "mxxx\n", "CONFLICTING\n", 1))
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "main 3")
	stateBefore := user()

	m, err = GateMaterial(t.Context(), repo, fx.base, fx.head, "main")
	if err != nil {
		t.Fatal(err)
	}
	if m.Behind != 3 || !m.Conflicts {
		t.Errorf("Behind=%d Conflicts=%v, want 3 true", m.Behind, m.Conflicts)
	}
	// The probe never touches the user's checkout or branch.
	if after := user(); after != stateBefore {
		t.Errorf("user's checkout changed: %q -> %q", stateBefore, after)
	}
	if n := gitT(t, repo, "rev-list", "--count", "main"); n != "5" {
		t.Errorf("main has %s commits, want 5 (probe must not commit)", n)
	}

	// And the run's own numbers are unaffected by where main went.
	if got := byPath(m)["mod.txt"]; got.Added != 2 || got.Deleted != 1 {
		t.Errorf("mod.txt = %+v", got)
	}
}

func TestGateMaterialBaseRefAtBase(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	m, err := GateMaterial(t.Context(), fx.r.repo, fx.base, fx.head, "main")
	if err != nil {
		t.Fatal(err)
	}
	if m.Behind != 0 || m.Conflicts {
		t.Errorf("base has not moved: Behind=%d Conflicts=%v", m.Behind, m.Conflicts)
	}
}

func TestGateMaterialErrors(t *testing.T) {
	testEnv(t)
	fx := newMaterialFixture(t)
	for name, args := range map[string][3]string{
		"bad base":     {"no-such-rev", fx.head, ""},
		"bad head":     {fx.base, "no-such-rev", ""},
		"bad base ref": {fx.base, fx.head, "no-such-branch"},
		"empty base":   {"", fx.head, ""},
		"option head":  {fx.base, "--output=/tmp/x", ""},
	} {
		if _, err := GateMaterial(t.Context(), fx.r.repo, args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
