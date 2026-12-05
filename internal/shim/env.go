package shim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// AgentVar is set to 1 in every child's environment.
const AgentVar = "JACKSTAY_AGENT"

// childEnv builds the child's environment: the base from l.EnvFile (or PATH
// alone, from the shim's environment, when there is none), then l.EnvSet,
// then JACKSTAY_ATTEMPT_DIR and JACKSTAY_AGENT=1, which neither can
// override: JACKSTAY_AGENT=1 is how the CLI knows to refuse a gate decision
// from anything an attempt runs. Nothing else of the shim's environment reaches
// the child. The result is sorted by name.
func childEnv(l Launch, attemptDir string) ([]string, error) {
	env := map[string]string{}
	if l.EnvFile != "" {
		if !filepath.IsAbs(l.EnvFile) {
			return nil, fmt.Errorf("shim: env_file %q is not an absolute path", l.EnvFile)
		}
		if err := ReadJSON(l.EnvFile, &env); err != nil {
			return nil, err
		}
	} else if p, ok := os.LookupEnv("PATH"); ok {
		env["PATH"] = p
	}
	for k, v := range l.EnvSet {
		env[k] = v
	}
	env["JACKSTAY_ATTEMPT_DIR"] = attemptDir
	env[AgentVar] = "1"
	out := make([]string, 0, len(env))
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(v, "\x00") {
			return nil, fmt.Errorf("shim: bad environment variable %q", k)
		}
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out, nil
}

// lookPath finds the program name in the child's environment env: a name
// with a slash is used as it is (relative to cwd), any other name is
// searched for on the child's PATH, not the shim's.
func lookPath(name string, env []string, cwd string) (string, error) {
	if strings.Contains(name, "/") {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		if err := executable(path); err != nil {
			return "", fmt.Errorf("shim: %s: %w", name, err)
		}
		return path, nil
	}
	var pathVar string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVar = v
		}
	}
	for _, dir := range filepath.SplitList(pathVar) {
		if dir == "" {
			dir = "."
		}
		path := filepath.Join(dir, name)
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		if executable(path) == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("shim: %s: not found on the child's PATH %q", name, pathVar)
}

// executable checks that path is a regular file with an execute bit set.
func executable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return errors.New("not an executable file")
	}
	return nil
}
