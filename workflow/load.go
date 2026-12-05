package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNoWorkflow is returned by [Find] and [Load] when the repository has no
// workflow file.
var ErrNoWorkflow = errors.New("workflow: no workflow file (looked for .jackstay/workflow.json)")

const (
	dirName  = ".jackstay"
	jsonName = "workflow.json"
	yamlName = "workflow.yaml"
)

// Find returns the path of the workflow file of the repository at repoRoot,
// which is .jackstay/workflow.json.
//
// If there is no workflow file it returns [ErrNoWorkflow]. A YAML workflow,
// .jackstay/workflow.yaml, is an error for now, whether or not a JSON one is
// there too: a repository with both has two answers to which workflow it uses.
func Find(repoRoot string) (string, error) {
	jsonPath := filepath.Join(repoRoot, dirName, jsonName)
	yamlPath := filepath.Join(repoRoot, dirName, yamlName)
	hasJSON, err := exists(jsonPath)
	if err != nil {
		return "", err
	}
	hasYAML, err := exists(yamlPath)
	if err != nil {
		return "", err
	}
	switch {
	case hasJSON && hasYAML:
		return "", fmt.Errorf("workflow: both %s and %s exist; YAML workflows are not supported yet; use .jackstay/workflow.json and remove the YAML file", jsonPath, yamlPath)
	case hasYAML:
		return "", fmt.Errorf("workflow: YAML workflows are not supported yet; use .jackstay/workflow.json (found %s)", yamlPath)
	case hasJSON:
		return jsonPath, nil
	}
	return "", ErrNoWorkflow
}

// exists reports whether something is at path. A symbolic link counts even if
// it points nowhere, so that reading it can say why it cannot be read.
func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, fmt.Errorf("workflow: %w", err)
}

// Load finds, reads and parses the workflow file of the repository at
// repoRoot. It returns the workflow, the bytes of the file exactly as read
// (what [Digest] is taken of), and the file's path. If the file cannot be
// parsed the workflow is nil, the error is an *[Error] whose problems name the
// file's path, and the bytes and path are still returned.
func Load(repoRoot string) (wf *Workflow, raw []byte, path string, err error) {
	path, err = Find(repoRoot)
	if err != nil {
		return nil, nil, "", err
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, path, fmt.Errorf("workflow: %w", err)
	}
	wf, err = Parse(path, raw)
	if err != nil {
		return nil, raw, path, err
	}
	return wf, raw, path, nil
}

// Digest names the exact bytes of a workflow file: the SHA-256 of raw in bare
// lowercase hexadecimal, as every digest jackstay writes is. It is taken of the file as read, not of
// the parsed workflow, so reformatting a file changes it.
func Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
