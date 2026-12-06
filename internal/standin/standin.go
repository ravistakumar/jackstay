// Package standin holds what the stand-ins for the agents' binaries
// (claudestandin, codexstandin) share: a one-call MCP client for the tool
// server a launch names, and a JSON file writer; and, for the tests that
// start runs, a PATH that holds no agent CLI. Tests only.
package standin

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// WriteJSON writes v as JSON to the file name, mode 0600.
func WriteJSON(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(name, b, 0o600)
}

// CallTool starts the tool server command args, does the MCP handshake as
// the client named client and calls tool once with input, returning the
// result's text. meta, when not nil, is the call's _meta.
func CallTool(command string, args []string, client string, meta map[string]any, tool string, input any) (string, error) {
	cmd := exec.Command(command, args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() {
		in.Close()
		cmd.Wait()
	}()
	r := bufio.NewReader(pipe)
	id := 0
	request := func(method string, params any) (json.RawMessage, error) {
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := in.Write(append(b, '\n')); err != nil {
			return nil, err
		}
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return nil, fmt.Errorf("reading from the tool server: %w", err)
			}
			var resp struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(line, &resp) != nil || resp.ID != id {
				continue
			}
			if resp.Error != nil {
				return nil, fmt.Errorf("%s: %s", method, resp.Error)
			}
			return resp.Result, nil
		}
	}
	if _, err := request("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": client, "version": "1"}}); err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if _, err := in.Write(append(b, '\n')); err != nil {
		return "", err
	}
	params := map[string]any{"name": tool, "arguments": input}
	if meta != nil {
		params["_meta"] = meta
	}
	res, err := request("tools/call", params)
	if err != nil {
		return "", err
	}
	var tr struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &tr); err != nil {
		return "", err
	}
	if tr.IsError {
		return "", fmt.Errorf("%s failed: %s", tool, res)
	}
	var text []string
	for _, c := range tr.Content {
		text = append(text, c.Text)
	}
	return strings.Join(text, "\n"), nil
}

// PathWithoutAgents is this process's PATH without the directories that
// hold a claude or a codex: no test's run may find, let alone start, an
// agent CLI installed on the machine. A test that wants one puts a
// stand-in on a PATH of its own.
//
// What else such a directory holds (git, often, beside a claude installed
// by the same package manager) stays reachable: in its place comes a
// directory of links to each of its entries but the agents' (linksWithout).
func PathWithoutAgents() string {
	var keep []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		agent := false
		for _, name := range agentNames {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				agent = true
			}
		}
		if !agent {
			keep = append(keep, dir)
			continue
		}
		if links, err := linksWithout(dir); err == nil {
			keep = append(keep, links)
		}
	}
	return strings.Join(keep, string(os.PathListSeparator))
}

// agentNames are the agent CLIs PathWithoutAgents keeps off the PATH.
var agentNames = []string{"claude", "codex"}

// linksWithout returns a directory of symbolic links to each entry of dir
// except the agent CLIs, made once per dir and user under the temporary
// directory: built in a directory of its own, then renamed into place, so
// processes that race share one and never see it half made.
func linksWithout(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	final := filepath.Join(os.TempDir(), fmt.Sprintf("jackstay-path-%d-%s", os.Getuid(), hex.EncodeToString(sum[:8])))
	if ok, err := usableLinks(final); err != nil || ok {
		return final, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(os.TempDir(), "jackstay-path-new-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp) // left only if the rename failed
	for _, e := range entries {
		if slices.Contains(agentNames, e.Name()) {
			continue
		}
		if err := os.Symlink(filepath.Join(abs, e.Name()), filepath.Join(tmp, e.Name())); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		if ok, uerr := usableLinks(final); ok && uerr == nil {
			return final, nil // another process made it first
		}
		return "", err
	}
	return final, nil
}

// usableLinks reports whether the links directory path exists, as a
// directory of this user's holding no agent CLI; an error means it exists
// and is not that.
func usableLinks(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return false, fmt.Errorf("standin: %s is not a directory of this user's", path)
	}
	for _, name := range agentNames {
		if _, err := os.Lstat(filepath.Join(path, name)); err == nil {
			return false, fmt.Errorf("standin: %s holds %s", path, name)
		}
	}
	return true, nil
}

// Install puts this process's executable in dir as name, a hard link to it
// or else a copy, and returns dir resolved: a stand-in an agent stage
// launches by its real path, which must still be called name (a symbolic
// link would resolve to the test binary's own name).
func Install(dir, name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	if err := os.Link(exe, dst); err != nil {
		if err := copyFile(exe, dst); err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(dir)
}

// copyFile copies the executable src to dst, mode 0755.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
