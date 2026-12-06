package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/engine"
	"github.com/ravistakumar/jackstay/internal/blob"
	"github.com/ravistakumar/jackstay/internal/gitws"
	"github.com/ravistakumar/jackstay/internal/journal"
	"github.com/ravistakumar/jackstay/internal/shim"
	"github.com/ravistakumar/jackstay/workflow"
)

// CreateArgs are the arguments of a run.create command as the CLI sends
// them. The daemon turns them into the engine's RunCreated.
type CreateArgs struct {
	// Repo is an absolute path inside the user's repository, which must have
	// at least one commit. The run starts from its HEAD.
	Repo string `json:"repo"`
	// Intent is what the run is for, as given to `jackstay run`.
	Intent string `json:"intent"`
	// Workflow is the exact bytes of the workflow file (base64 in JSON, so
	// they survive unchanged; the workflow digest is taken of them).
	Workflow []byte `json:"workflow"`
	// Format is how Workflow is written: [FormatYAML], or empty (or
	// [FormatJSON]) for JSON. The bytes alone do not say, and the daemon
	// does not guess.
	Format string `json:"format,omitempty"`
	// Env is the environment the CLI captured for the run's children.
	Env CreateEnv `json:"env"`
	// Files are the prompt files and fake agent scripts the workflow
	// names, by their slash-separated path under .jackstay/, as the CLI
	// read them (base64 in JSON). The daemon stores each as a blob: a run
	// never reads them from the repository again.
	Files map[string][]byte `json:"files,omitempty"`
}

// CreateEnv is the environment captured for a run.
type CreateEnv struct {
	// Vars is the children's whole base environment, secrets included. It
	// is written to runs/<run>/env.json (0600) and nowhere else.
	Vars map[string]string `json:"vars"`
	// Secret names the variables in Vars whose values are kept out of the
	// journal and every blob. The workflow's env.secret is added to it: the
	// daemon does not rely on the CLI alone.
	Secret []string `json:"secret,omitempty"`
}

// Workflow formats a run.create may name.
const (
	// FormatJSON is a JSON workflow file, the default.
	FormatJSON = "json"
	// FormatYAML is a YAML workflow file.
	FormatYAML = "yaml"
)

// EnvFile is the name of a run's captured environment under runs/<run>/.
const EnvFile = "env.json"

// errInvalid marks a run.create that can never be made as sent: it is
// rejected, not retried.
var errInvalid = errors.New("daemon: invalid run.create")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errInvalid, fmt.Sprintf(format, args...))
}

// prepareCreate does the daemon's part of a run.create with ID cmdID and the
// CLI's arguments raw: it checks the repository and takes its HEAD as the
// base, parses the workflow, stores the workflow file and the non-secret
// environment as blobs, writes runs/<run>/env.json, and returns the
// RunCreated JSON for the engine. An error matching errInvalid means the
// command must be rejected; any other error is worth a retry. Everything it
// does can be done again with the same result, as on redelivery.
//
// With writeEnvFile false env.json is not written: the command was handled
// before (its run exists, or the ledger answered it), so the file is either
// there already or removed on purpose.
func prepareCreate(home string, blobs *blob.Store, cmdID string, raw json.RawMessage, writeEnvFile bool) (json.RawMessage, error) {
	run, err := engine.RunIDFor(cmdID)
	if err != nil {
		return nil, invalidf("%v", err)
	}
	var a CreateArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, invalidf("arguments: %v", err)
	}
	if dec.More() {
		return nil, invalidf("arguments: trailing data")
	}

	switch {
	case a.Repo == "":
		return nil, invalidf("no repo given")
	case !filepath.IsAbs(a.Repo):
		return nil, invalidf("repo %q is not an absolute path", a.Repo)
	}
	if fi, err := os.Stat(a.Repo); err != nil || !fi.IsDir() {
		return nil, invalidf("repo %s is not a directory", a.Repo)
	}
	root, err := gitws.RepoRoot(a.Repo)
	if errors.Is(err, gitws.ErrNotRepo) {
		return nil, invalidf("%v", err)
	} else if err != nil {
		return nil, fmt.Errorf("daemon: run.create: %w", err)
	}
	base, err := gitws.HeadCommit(root)
	if errors.Is(err, gitws.ErrNotRepo) || errors.Is(err, gitws.ErrNoCommits) {
		return nil, invalidf("%v", err)
	} else if err != nil {
		return nil, fmt.Errorf("daemon: run.create: %w", err)
	}

	// The name only chooses the reader (workflow.Parse goes by extension)
	// and names the file in messages.
	wfName, wfType := "workflow", "application/json"
	switch a.Format {
	case "", FormatJSON:
	case FormatYAML:
		wfName, wfType = "workflow.yaml", "application/yaml"
	default:
		return nil, invalidf("unknown workflow format %q (want %q or %q)", a.Format, FormatJSON, FormatYAML)
	}
	wf, err := workflow.Parse(wfName, a.Workflow)
	if err != nil {
		return nil, invalidf("the workflow: %v", err)
	}
	vars := maps.Clone(a.Env.Vars)
	if vars == nil {
		vars = map[string]string{}
	}
	if p, ok := vars["PATH"]; ok {
		vars["PATH"] = absolutePath(p)
	}
	runners, runnerPaths, err := chooseRunners(wf, vars["PATH"], vars["TMPDIR"], home)
	if err != nil {
		return nil, err
	}
	if err := checkFiles(wf, a.Files); err != nil {
		return nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(vars[k], "\x00") {
			return nil, invalidf("bad environment variable %q", k)
		}
	}

	wfRef, err := blobs.PutBytes(a.Workflow, wfType)
	if err != nil {
		return nil, fmt.Errorf("daemon: run.create: storing the workflow: %w", err)
	}
	public := maps.Clone(vars)
	// The workflow's own list counts as much as the CLI's: a value it
	// calls secret never reaches a blob.
	for _, k := range slices.Concat(a.Env.Secret, wf.Env.Secret) {
		delete(public, k)
	}
	pub, err := json.Marshal(public) // keys sorted: the same bytes every time
	if err != nil {
		return nil, fmt.Errorf("daemon: run.create: %w", err)
	}
	envRef, err := blobs.PutBytes(pub, "application/json")
	if err != nil {
		return nil, fmt.Errorf("daemon: run.create: storing the environment: %w", err)
	}
	files, err := storeFiles(blobs, wf, a.Files)
	if err != nil {
		return nil, err
	}
	if writeEnvFile {
		if err := writeEnv(home, run, vars); err != nil {
			return nil, err
		}
	}

	ulid := cmdID[strings.IndexByte(cmdID, '_')+1:]
	rc := engine.RunCreated{
		Workflow:       wf,
		WorkflowDigest: workflow.Digest(a.Workflow),
		WorkflowBlob:   wfRef,
		Repo:           root,
		BaseCommit:     base,
		Branch:         "jackstay/" + gitws.Slug(a.Intent) + "-" + strings.ToLower(ulid[len(ulid)-4:]),
		Worktree:       filepath.Join(home, "worktrees", run),
		Intent:         a.Intent,
		EnvDigest:      envRef.SHA256,
		Files:          files,
		Runners:        runners,
		RunnerPaths:    runnerPaths,
	}
	out, err := json.Marshal(rc)
	if err != nil {
		return nil, fmt.Errorf("daemon: run.create: %w", err)
	}
	return out, nil
}

// writeEnv writes runs/<run>/env.json (0600) atomically and durably.
func writeEnv(home, run string, vars map[string]string) error {
	runs := filepath.Join(home, "runs")
	dir := filepath.Join(runs, run)
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("daemon: run.create: %w", err)
		}
		if err := journal.SyncDir(runs); err != nil {
			return fmt.Errorf("daemon: run.create: %w", err)
		}
	}
	if err := shim.WriteJSONAtomic(dir, EnvFile, vars); err != nil {
		return fmt.Errorf("daemon: run.create: %w", err)
	}
	return nil
}
