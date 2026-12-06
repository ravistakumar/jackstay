package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// repoWith makes a repository root holding the given files under .jackstay.
func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if len(files) > 0 {
		dir := filepath.Join(root, ".jackstay")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestFindNoFile(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no .jackstay directory": nil,
		"empty .jackstay":        {},
		"other files only":       {"prompts.md": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if files != nil {
				root = repoWith(t, files)
				if len(files) == 0 {
					if err := os.Mkdir(filepath.Join(root, ".jackstay"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			path, err := Find(root)
			if !errors.Is(err, ErrNoWorkflow) {
				t.Errorf("Find = %q, %v; want ErrNoWorkflow", path, err)
			}
			if path != "" {
				t.Errorf("Find returned the path %q along with an error", path)
			}
		})
	}
}

func TestFindJSON(t *testing.T) {
	root := repoWith(t, map[string]string{"workflow.json": fullExample})
	path, err := Find(root)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if want := filepath.Join(root, ".jackstay", "workflow.json"); path != want {
		t.Errorf("Find = %q, want %q", path, want)
	}
}

func TestFindYAML(t *testing.T) {
	root := repoWith(t, map[string]string{"workflow.yaml": fullExampleYAML})
	path, err := Find(root)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if want := filepath.Join(root, ".jackstay", "workflow.yaml"); path != want {
		t.Errorf("Find = %q, want %q", path, want)
	}
}

func TestFindBothFilesNamesBoth(t *testing.T) {
	root := repoWith(t, map[string]string{"workflow.json": fullExample, "workflow.yaml": fullExampleYAML})
	path, err := Find(root)
	if err == nil {
		t.Fatalf("Find = %q, want an error", path)
	}
	if errors.Is(err, ErrNoWorkflow) {
		t.Errorf("two workflows are not the same as none: %v", err)
	}
	for _, name := range []string{"workflow.json", "workflow.yaml"} {
		if !strings.Contains(err.Error(), filepath.Join(root, ".jackstay", name)) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
	if !strings.Contains(err.Error(), "keep one") {
		t.Errorf("error %q does not say to keep one", err)
	}
}

func TestErrNoWorkflowNamesBothFiles(t *testing.T) {
	for _, name := range []string{".jackstay/workflow.yaml", ".jackstay/workflow.json"} {
		if !strings.Contains(ErrNoWorkflow.Error(), name) {
			t.Errorf("ErrNoWorkflow %q does not name %s", ErrNoWorkflow, name)
		}
	}
}

func TestLoadYAML(t *testing.T) {
	root := repoWith(t, map[string]string{"workflow.yaml": fullExampleYAML})
	wf, raw, path, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(root, ".jackstay", "workflow.yaml"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if string(raw) != fullExampleYAML {
		t.Errorf("raw is not the bytes of the file")
	}
	if want := fullExampleWant(); !reflect.DeepEqual(wf, want) {
		t.Errorf("workflow =\n%+v\nwant\n%+v", wf, want)
	}
	if Digest(raw) == Digest([]byte(fullExample)) {
		t.Errorf("the digest is not of the bytes")
	}
}

func TestFindDoesNotFollowASymlinkThatDangles(t *testing.T) {
	root := repoWith(t, map[string]string{})
	dir := filepath.Join(root, ".jackstay")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "workflow.json")
	if err := os.Symlink(filepath.Join(root, "missing.json"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The file is there as far as the directory is concerned, so Find says
	// so and Load reports why it cannot be read.
	if path, err := Find(root); err != nil || path != link {
		t.Errorf("Find = %q, %v; want %q", path, err, link)
	}
	if _, _, _, err := Load(root); err == nil || errors.Is(err, ErrNoWorkflow) {
		t.Errorf("Load of a dangling link = %v, want a read error", err)
	}
}

func TestFindStatError(t *testing.T) {
	root := t.TempDir()
	// .jackstay is a file, so nothing can be inside it.
	if err := os.WriteFile(filepath.Join(root, ".jackstay"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Find(root)
	if err == nil || errors.Is(err, ErrNoWorkflow) {
		t.Errorf("Find = %v, want an error that is not ErrNoWorkflow", err)
	}
	if err != nil && !strings.HasPrefix(err.Error(), "workflow: ") {
		t.Errorf("error %q is not prefixed with the package name", err)
	}
}

func TestLoad(t *testing.T) {
	root := repoWith(t, map[string]string{"workflow.json": fullExample})
	wf, raw, path, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(root, ".jackstay", "workflow.json"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if string(raw) != fullExample {
		t.Errorf("raw is not the bytes of the file")
	}
	if want := fullExampleWant(); !reflect.DeepEqual(wf, want) {
		t.Errorf("workflow =\n%+v\nwant\n%+v", wf, want)
	}
}

func TestLoadNoWorkflow(t *testing.T) {
	wf, raw, path, err := Load(t.TempDir())
	if !errors.Is(err, ErrNoWorkflow) {
		t.Fatalf("Load error = %v, want ErrNoWorkflow", err)
	}
	if wf != nil || raw != nil || path != "" {
		t.Errorf("Load returned %v, %q, %q with an error", wf, raw, path)
	}
}

func TestLoadInvalidNamesTheFile(t *testing.T) {
	const bad = "{\n  \"version\": 2,\n  \"stages\": [{\"id\": \"a\", \"type\": \"command\"}]\n}\n"
	root := repoWith(t, map[string]string{"workflow.json": bad})
	wf, raw, path, err := Load(root)
	if wf != nil {
		t.Errorf("Load returned a workflow with an error: %+v", wf)
	}
	var perr *Error
	if !errors.As(err, &perr) {
		t.Fatalf("Load error = %T %v, want *Error", err, err)
	}
	want := path + ":2:14: version must be 1"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if string(raw) != bad {
		t.Errorf("raw = %q, want the file's bytes so the caller can report on them", raw)
	}
	if !strings.HasPrefix(path, root) {
		t.Errorf("path %q is not under %q", path, root)
	}
}

func TestDigest(t *testing.T) {
	// SHA-256("abc"), the FIPS 180 test vector.
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Digest([]byte("abc")); got != abc {
		t.Errorf("Digest(abc) = %q, want %q", got, abc)
	}
	const empty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := Digest(nil); got != empty {
		t.Errorf("Digest(nil) = %q, want %q", got, empty)
	}
	if Digest([]byte("abc")) != Digest([]byte("abc")) {
		t.Errorf("Digest is not stable")
	}
}

func TestDigestIsOfTheBytesAsRead(t *testing.T) {
	// Two spellings of the same workflow have different digests: the digest
	// pins the file, not the meaning.
	compact := []byte(`{"version":1,"stages":[{"id":"a","type":"command"}]}`)
	spaced := []byte("{\n \"version\": 1,\n \"stages\": [{\"id\": \"a\", \"type\": \"command\"}]\n}\n")
	a, err := Parse("a.json", compact)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse("b.json", spaced)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("test bug: the two spellings parse differently")
	}
	if Digest(compact) == Digest(spaced) {
		t.Errorf("digests of different bytes are equal")
	}
	if d := Digest(compact); len(d) != 64 || strings.Trim(d, "0123456789abcdef") != "" {
		t.Errorf("Digest = %q, want 64 lowercase hex digits", d)
	}
}
