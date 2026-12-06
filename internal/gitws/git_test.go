package gitws

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testGitConfig is the throwaway global config every test runs under.
const testGitConfig = "[user]\n\tname = Ada Lovelace\n\temail = ada@example.com\n[init]\n\tdefaultBranch = main\n"

// scrubbedGitEnv is every variable that could make git behave differently on
// one machine than another, or act on a repository the test did not make.
var scrubbedGitEnv = []string{
	"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
	"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
}

// TestMain gives the whole test binary a hermetic git: a global config with
// the user's identity, no system config, and no inherited GIT_* variable.
// Tests that need to change any of that use isolatedEnv; every other test
// shares this environment and can run in parallel.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "gitws-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(cfg, []byte(testGitConfig), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, "xdg"),
		"GIT_CONFIG_GLOBAL":   cfg,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_OPTIONAL_LOCKS":  "0",
	} {
		os.Setenv(k, v)
	}
	for _, k := range scrubbedGitEnv {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// testEnv marks the test as safe to run in parallel under the shared hermetic
// git environment from TestMain. A test that must change that environment
// (set a variable, edit the global config) calls isolatedEnv instead.
func testEnv(t *testing.T) {
	t.Helper()
	t.Parallel()
}

// isolatedEnv gives the test its own copy of the global git config and the
// right to set environment variables, at the price of running serially. It
// returns the path of the config so a test can append to it.
func isolatedEnv(t *testing.T) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte(testGitConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	for _, k := range scrubbedGitEnv {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	return cfg
}

// gitT runs plain git (not the harness runner) in dir and returns trimmed
// stdout; tests use it to build fixtures and to inspect results independently.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitEnvT(t, dir, nil, args...)
}

// gitEnvT is gitT with extra KEY=VALUE environment for this one command.
func gitEnvT(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// initRepo makes a repository with one commit on main and returns its path.
func initRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main", "--template=")
	writeFile(t, repo, "README.md", "hello\n")
	writeFile(t, repo, "a.txt", "one\ntwo\nthree\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "initial")
	return repo
}

// run is a repository with a run worktree already created from its first commit.
type run struct {
	repo string
	base string
	wt   Worktree
	tmp  string // where private GIT_DIRs are made
	// inputs holds each commit effect's InputCommit: the run branch's tip
	// when the test first asked for that effect's spec, which is where its
	// stage visit started. Asking again (a retry) gives the same one.
	inputs map[string]string
}

func newRun(t *testing.T) run {
	t.Helper()
	repo := initRepo(t)
	base := gitT(t, repo, "rev-parse", "HEAD")
	wt := Worktree{Path: filepath.Join(t.TempDir(), "run_01"), Branch: "jackstay/test-ab12", Base: base}
	if _, _, err := EnsureWorktree(t.Context(), repo, wt); err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	return run{repo: repo, base: base, wt: wt, tmp: filepath.Join(t.TempDir(), "tmp", "git"), inputs: map[string]string{}}
}

func (r run) inputCommit(effect string) string {
	if c, ok := r.inputs[effect]; ok {
		return c
	}
	c := r.base
	if out, err := exec.Command("git", "-C", r.repo, "rev-parse", "--verify", "-q", "refs/heads/"+r.wt.Branch).Output(); err == nil {
		c = strings.TrimSpace(string(out))
	}
	if r.inputs != nil {
		r.inputs[effect] = c
	}
	return c
}

func (r run) spec(effect string) CommitSpec {
	return CommitSpec{
		Repo:        r.repo,
		Worktree:    r.wt.Path,
		Message:     "implement: add feature",
		InputCommit: r.inputCommit(effect),
		EffectID:    effect,
		Run:         "run_01",
		Stage:       "implement",
		Journals:    []string{"ab12cd34"},
		Branch:      r.wt.Branch,
		TempDir:     r.tmp,
	}
}

func TestRunPrependsHarnessOverrides(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	for key, want := range map[string]string{
		"core.hookspath": "/dev/null",
		"commit.gpgsign": "false",
		"gc.auto":        "0",
		"core.fsmonitor": "false",
	} {
		out, err := call{dir: repo}.run(t.Context(), "config", "--get", key)
		if err != nil {
			t.Fatalf("config --get %s: %v", key, err)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestRunDoesNotRunFsmonitor(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	// core.fsmonitor can name a program that git runs on status and add. It is
	// repository config, and the agent's sandbox may be able to write it.
	marker := filepath.Join(t.TempDir(), "fsmonitor-ran")
	script := filepath.Join(t.TempDir(), "fsmonitor.sh")
	body := "#!/bin/sh\necho ran >> '" + marker + "'\nprintf '\\0'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.repo, "config", "core.fsmonitor", script)

	gitT(t, r.wt.Path, "status", "--porcelain")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fixture: plain git did not run the fsmonitor program: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	writeFile(t, r.wt.Path, "f.txt", "x\n")
	if _, _, _, err := Commit(t.Context(), r.spec("implement.1.commit")); err != nil {
		t.Fatal(err)
	}
	if _, err := Dirty(r.repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("harness git ran the repository's core.fsmonitor program")
	}
}

func TestRunKeepsUserGlobalConfig(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	out, err := call{dir: repo}.run(t.Context(), "config", "--get", "user.email")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "ada@example.com" {
		t.Errorf("user.email = %q: the user's global config must stay visible", got)
	}
}

func TestRunEnvironment(t *testing.T) {
	isolatedEnv(t)
	repo := initRepo(t)
	other := initRepo(t)
	// A daemon started from inside a git hook inherits these; they must not
	// redirect harness git at some other repository.
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))

	out, err := call{dir: repo}.run(t.Context(), "-c", "alias.printenv=!env", "printenv")
	if err != nil {
		t.Fatal(err)
	}
	env := string(out)
	for _, want := range []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"} {
		if !strings.Contains(env, want) {
			t.Errorf("git environment lacks %s", want)
		}
	}
	for _, bad := range []string{"GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE="} {
		if strings.Contains(env, bad) {
			t.Errorf("git environment still has %s", bad)
		}
	}
	root, err := RepoRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !samePath(root, repo) {
		t.Errorf("RepoRoot = %s, want %s: inherited GIT_DIR leaked", root, repo)
	}
}

func TestRunErrorNamesCommandAndStderr(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	_, err := call{dir: repo}.run(t.Context(), "rev-parse", "--verify", "no-such-rev")
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"gitws:", "rev-parse --verify no-such-rev", "fatal:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if errors.Is(err, ErrRetryable) {
		t.Error("an unrelated failure must not be retryable")
	}
	var ge *Error
	if !errors.As(err, &ge) || ge.ExitCode != 128 {
		t.Errorf("want *Error with exit code 128, got %#v", ge)
	}
}

// What git prints to stderr is kept only up to maxStderr bytes, the end of
// it, so a git that prints without end (or a repository that makes it) cannot
// exhaust the daemon's memory.
func TestRunBoundsStderr(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	// ls-files reports every pathspec that matches nothing, each on a line
	// of its own: 3*maxStderr bytes of them, the last one marked.
	args := []string{"ls-files", "--error-unmatch", "--"}
	for i := 0; i < 3*maxStderr/1000; i++ {
		args = append(args, fmt.Sprintf("%04d-%s", i, strings.Repeat("x", 1000)))
	}
	args = append(args, "TAIL")
	_, err := call{dir: repo}.run(t.Context(), args...)
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("want *Error, got %v", err)
	}
	if len(ge.Stderr) > maxStderr || !strings.Contains(ge.Stderr, "TAIL") {
		t.Fatalf("stderr is %d bytes (cap %d), tail kept: %v", len(ge.Stderr), maxStderr, strings.Contains(ge.Stderr, "TAIL"))
	}
}

// stream writes git's stdout to w as it comes, instead of collecting it.
func TestStreamWritesStdout(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	var b strings.Builder
	if err := (call{dir: repo}).stream(t.Context(), &b, "rev-parse", "--git-dir"); err != nil {
		t.Fatal(err)
	}
	if b.String() != ".git\n" {
		t.Fatalf("stdout %q", b.String())
	}
	boom := errors.New("boom")
	if err := (call{dir: repo}).stream(t.Context(), failWriter{boom}, "rev-parse", "--git-dir"); !errors.Is(err, boom) {
		t.Fatalf("a failing writer gave %v", err)
	}
}

type failWriter struct{ err error }

func (w failWriter) Write([]byte) (int, error) { return 0, w.err }

// With outDir set, git writes to regular files, not pipes. A git child that outlives a killed
// daemon (a worktree add, a commit) would otherwise die of SIGPIPE at its next
// message and, for an add, delete the worktree it was making after the
// restarted daemon had already found it.
func TestRunGivesGitFilesNotPipes(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	g := call{dir: repo, outDir: t.TempDir(), args: []string{"-c", "alias.probe=!test ! -p /dev/stdout && test ! -p /dev/stderr && echo files"}}
	out, err := g.run(t.Context(), "probe")
	if err != nil || strings.TrimSpace(string(out)) != "files" {
		t.Fatalf("out %q err %v: git's stdout or stderr is a pipe", out, err)
	}
}

func TestRunHonoursContext(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := call{dir: repo}.run(ctx, "status")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// When the context ends, git and everything it started are stopped, even a
// child that holds git's output pipes open: an alias's shell that does not
// exec its last command (dash, the /bin/sh of Debian and Ubuntu, never does
// here because of the "; true").
func TestRunStopsGitWhenContextEnds(t *testing.T) {
	testEnv(t)
	repo := initRepo(t)
	for name, alias := range map[string]string{
		"exec":     "!sleep 30",
		"no-exec":  "!sleep 30; true",
		"subshell": "!(sleep 30); true",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			// An alias that would run for half a minute.
			_, err := call{dir: repo}.run(ctx, "-c", "alias.slow="+alias, "slow")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want context.DeadlineExceeded", err)
			}
			if took := time.Since(start); took > 4*time.Second {
				t.Errorf("run returned after %v: git was not stopped when the context ended", took)
			}
		})
	}
}

func TestIsIndexLockBusy(t *testing.T) {
	for in, want := range map[string]bool{
		"fatal: Unable to create '/r/.git/index.lock': File exists.\n\nAnother git process seems to be running": true,
		"fatal: Unable to create '/r/.git/worktrees/run_01/index.lock': File exists.":                           true,
		"error: pathspec 'index.lock' did not match any file(s) known to git":                                   false,
		"fatal: unable to read index.lock":                                                                      false,
		"error: open(\"index.lock\"): Permission denied":                                                        false,
		"fatal: Unable to create '/r/index.lock': Permission denied":                                            false,
		"fatal: Unable to create '/r/.git/refs/heads/x.lock': File exists.":                                     false,
		// git's own error text echoes file names the agent chose; none of these
		// is git saying that another process holds the lock.
		"error: open(\"Unable to create 'index.lock': File exists\"): Permission denied":                                        false,
		"error: unable to index file 'Unable to create 'index.lock': File exists'":                                              false,
		"error: open(\"x/Unable to create '/r/.git/index.lock': File exists.\"): Permission denied\nfatal: adding files failed": false,
		"warning: Unable to create '/r/.git/index.lock': File exists.":                                                          false,
		"": false,
	} {
		if got := isIndexLockBusy(in); got != want {
			t.Errorf("isIndexLockBusy(%q) = %v, want %v", in, got, want)
		}
	}
}

// A file the agent names after git's lock complaint must not make a failing
// commit look like contention: a caller that retries ErrRetryable would loop
// for ever.
func TestCommitFileNamedLikeTheLockMessageIsNotRetryable(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	bait := "Unable to create 'index.lock': File exists"
	writeFile(t, r.wt.Path, bait, "x\n")
	if err := os.Chmod(filepath.Join(r.wt.Path, bait), 0o000); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(filepath.Join(r.wt.Path, bait)); err == nil {
		f.Close()
		t.Skip("file permissions do not stop this user from reading the file")
	}

	_, _, _, err := Commit(t.Context(), r.spec("implement.1.commit"))
	if err == nil {
		t.Fatal("Commit: want an error for an unreadable file")
	}
	if errors.Is(err, ErrRetryable) {
		t.Errorf("Commit: %v wraps ErrRetryable although no other git process holds a lock", err)
	}
	if !strings.Contains(err.Error(), bait) {
		t.Fatalf("fixture: git's error does not mention the file, so this test proves nothing: %v", err)
	}
}

func TestRunIndexLockIsRetryable(t *testing.T) {
	testEnv(t)
	r := newRun(t)
	lockPath := gitT(t, r.wt.Path, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := call{dir: r.wt.Path}.run(t.Context(), "add", "-A")
	if !errors.Is(err, ErrRetryable) {
		t.Fatalf("err = %v, want ErrRetryable", err)
	}
	if !strings.Contains(err.Error(), "index.lock") {
		t.Errorf("error should carry git's complaint, got %v", err)
	}
	// The harness never deletes someone else's lock.
	if _, statErr := os.Stat(lockPath); statErr != nil {
		t.Errorf("lock file was removed: %v", statErr)
	}
}

// testTmp is a fresh directory for private GIT_DIRs, as <home>/tmp/git is
// for the daemon.
func testTmp(t *testing.T) string { return filepath.Join(t.TempDir(), "tmp", "git") }
