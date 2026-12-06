package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The system temporary directories are the shared ones, as named and as
// macOS resolves them.
func TestWritableAreas(t *testing.T) {
	if want := []string{"/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"}; !slices.Equal(SystemTempDirs, want) &&
		len(SystemTempDirs) != 0 { // emptied by a TestMain whose temp dirs are there
		t.Fatalf("SystemTempDirs %q", SystemTempDirs)
	}
	tmp := t.TempDir()
	link := filepath.Join(t.TempDir(), "tmp-link")
	if err := os.Symlink(tmp, link); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(tmp)
	got := WritableAreas(link, "/no/such/data")
	for _, want := range []string{link, real, "/no/such/data"} {
		if !slices.Contains(got, want) {
			t.Errorf("WritableAreas = %q, lacks %s", got, want)
		}
	}
	if slices.Contains(WritableAreas("", "/d"), "") || slices.Contains(WritableAreas("rel", "/d"), "rel") {
		t.Errorf("an empty or relative TMPDIR is an area")
	}
}

// An executable that lies, is reached through a link that lies, or whose
// real path lies in an area a sandboxed agent may write is refused, naming
// the path in the area; one outside is not.
func TestCheckNotExposed(t *testing.T) {
	safe, area := t.TempDir(), t.TempDir()
	areas := both(t, area)
	exe := func(dir string) string {
		p := filepath.Join(dir, "claude")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	plain := exe(safe)
	inArea := exe(filepath.Join(area))
	// safe/bin/claude -> area/hop -> safe/claude: named and real paths are
	// safe, but the link in the middle is the agent's to replace.
	mkdir(t, filepath.Join(safe, "bin"))
	hop := filepath.Join(area, "hop")
	symlink(t, plain, hop)
	viaHop := filepath.Join(safe, "bin", "claude")
	symlink(t, hop, viaHop)
	// safe/dirlink -> area: a directory on the way.
	symlink(t, area, filepath.Join(safe, "dirlink"))
	// A relative link out of the area: safe/rel -> ../<area>/claude.
	rel, _ := filepath.Rel(safe, inArea)
	symlink(t, rel, filepath.Join(safe, "rel"))
	for _, tc := range []struct {
		name, path, where string // where: the path in the area, "" for none
	}{
		{"outside", plain, ""},
		{"in the area", inArea, inArea},
		{"a link in the area on the way", viaHop, hop},
		{"a directory link into the area", filepath.Join(safe, "dirlink", "claude"), inArea},
		{"a relative link into the area", filepath.Join(safe, "rel"), inArea},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNotExposed("claude", tc.path, areas)
			if tc.where == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var e *ExposedError
			if !errors.As(err, &e) || !slices.Contains(areas, e.Area) || resolve(t, e.Where) != resolve(t, tc.where) ||
				!strings.Contains(err.Error(), e.Area) || !strings.Contains(err.Error(), "claude "+tc.path) {
				t.Fatalf("CheckNotExposed = %v, want it in %s through %s", err, area, tc.where)
			}
		})
	}
	if err := CheckNotExposed("claude", filepath.Join(safe, "missing"), areas); err == nil {
		t.Fatal("a missing executable passes")
	}
}

// The PATH an agent CLI gets drops every entry that lies, or leads through
// a link, in an area, a missing one judged as far as it resolves, and
// relative entries (not listed).
func TestSafePath(t *testing.T) {
	safe, area := t.TempDir(), t.TempDir()
	symlink(t, area, filepath.Join(safe, "into-area"))
	sep := string(os.PathListSeparator)
	path := strings.Join([]string{"/usr/bin", filepath.Join(area, "bin"), ".", filepath.Join(safe, "into-area", "later"), safe, "/bin"}, sep)
	got, dropped := SafePath(path, both(t, area))
	if want := strings.Join([]string{"/usr/bin", safe, "/bin"}, sep); got != want {
		t.Errorf("SafePath = %q, want %q", got, want)
	}
	if want := []string{filepath.Join(area, "bin"), filepath.Join(safe, "into-area", "later")}; !slices.Equal(dropped, want) {
		t.Errorf("dropped %q, want %q", dropped, want)
	}
}

// both is dir as named and resolved, as WritableAreas gives an area.
func both(t *testing.T, dir string) []string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return []string{dir, real}
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func resolve(t *testing.T, p string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, filepath.Base(p))
}
