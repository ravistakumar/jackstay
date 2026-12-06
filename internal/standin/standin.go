// Package standin holds what the stand-ins for the agents' binaries
// (claudestandin, codexstandin) share: a one-call MCP client for the tool
// server a launch names, and a JSON file writer. Tests only.
package standin

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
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
