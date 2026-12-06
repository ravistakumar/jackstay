package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravistakumar/jackstay/internal/fsread"
	"github.com/ravistakumar/jackstay/workflow"
)

// Bounds on the files a run.create carries: each prompt or script, and all
// of them together, so that the command (base64 in JSON, beside the
// workflow) stays under the inbox's 1 MiB.
const (
	maxSentFile  = 256 << 10
	maxSentTotal = 512 << 10
)

// collectFiles reads the files a run of wf needs from the repository at
// root, keyed by their slash-separated path under .jackstay/: every prompt
// file the agent stages name, and every *.json in each fake agent's scripts
// directory. Each must be a regular file under <root>/.jackstay/, reached
// without a symbolic link (.jackstay and the directories below it are
// links in a hostile repository as easily as the file is), and at most
// maxSentFile bytes; together at most maxSentTotal. Other entries of a
// scripts directory (subdirectories, files not named *.json) are left out.
// Built-in prompts are not files, and the daemon has them.
func collectFiles(root string, wf *workflow.Workflow) (map[string][]byte, error) {
	files := map[string][]byte{}
	total := 0
	add := func(rel string, b []byte) error {
		total += len(b)
		if total > maxSentTotal {
			return fmt.Errorf("the prompts and scripts are larger than %d KiB in all, the most a run can carry", maxSentTotal>>10)
		}
		files[rel] = b
		return nil
	}
	for _, p := range wf.PromptFiles() {
		stage := ""
		for _, s := range wf.Stages {
			if s.Type == workflow.TypeAgent && s.Prompt == p {
				stage = s.ID
				break
			}
		}
		b, err := readUnder(root, p)
		if err != nil {
			return nil, fmt.Errorf("stage %q: prompt %s: %w", stage, p, err)
		}
		if err := add(p, b); err != nil {
			return nil, err
		}
	}
	for _, dir := range wf.ScriptDirs() {
		var agent string
		for _, name := range sortedKeys(wf.Agents) {
			if wf.Agents[name].Scripts == dir {
				agent = name
				break
			}
		}
		names, err := scriptNames(root, dir)
		if err != nil {
			return nil, fmt.Errorf("agent %q: scripts %s: %w", agent, dir, err)
		}
		for _, name := range names {
			rel := path.Join(dir, name)
			b, err := readUnder(root, rel)
			if err != nil {
				return nil, fmt.Errorf("agent %q: scripts %s: %s: %w", agent, dir, name, err)
			}
			if err := add(rel, b); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// readUnder reads <root>/.jackstay/<rel>, a regular file reached without a
// symbolic link, of at most maxSentFile bytes.
func readUnder(root, rel string) ([]byte, error) {
	p := filepath.Join(root, ".jackstay", filepath.FromSlash(rel))
	if err := noLinkAbove(root, p); err != nil {
		return nil, err
	}
	b, err := fsread.Read(p, maxSentFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%s does not exist", p)
	case errors.Is(err, fsread.ErrTooLarge):
		return nil, fmt.Errorf("%s is larger than %d KiB, the most a run can carry", p, maxSentFile>>10)
	}
	return b, err
}

// scriptNames lists the *.json names in the scripts directory
// <root>/.jackstay/<dir>, which must be a directory reached without a
// symbolic link. Entries that are not regular files are refused only when
// they are named *.json.
func scriptNames(root, dir string) ([]string, error) {
	p := filepath.Join(root, ".jackstay", filepath.FromSlash(dir))
	// The directory itself must not be a link either: check as if it held
	// a file.
	if err := noLinkAbove(root, filepath.Join(p, "x")); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%s does not exist", p)
	case err != nil:
		return nil, err
	case !fi.IsDir():
		return nil, fmt.Errorf("%s is not a directory", p)
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			if e.IsDir() {
				continue
			}
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}
