package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// mcpClient is the fake agent's side of `jackstay mcp`: a child process it
// talks JSON-RPC to over pipes, one request at a time.
type mcpClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	nextID int
}

// startMCP starts `<exe> mcp --attempt-dir dir`, with its stderr going to
// stderr, and does the initialize handshake.
func startMCP(dir string, stderr io.Writer) (*mcpClient, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("starting the tool server: %w", err)
	}
	cmd := exec.Command(exe, "mcp", "--attempt-dir", dir)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("starting the tool server: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("starting the tool server: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the tool server: %w", err)
	}
	c := &mcpClient{cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdout)}
	if _, err := c.request("initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "jackstay-fake-agent", "version": "1"},
	}); err != nil {
		c.close()
		return nil, err
	}
	if err := c.write(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *mcpClient) write(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("writing to the tool server: %w", err)
	}
	return nil
}

// rpcResponse is a JSON-RPC response.
type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// errRPC is a JSON-RPC error response, which a tools/call reports as a
// failed call rather than a failed step.
type errRPC struct {
	code int
	msg  string
}

func (e *errRPC) Error() string { return fmt.Sprintf("error %d: %s", e.code, e.msg) }

// request sends a request and returns its result.
func (c *mcpClient) request(method string, params any) (json.RawMessage, error) {
	id := c.nextID
	c.nextID++
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	want, _ := json.Marshal(id)
	for {
		line, err := c.stdout.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("reading from the tool server: %w", err)
		}
		var r rpcResponse
		if json.Unmarshal(line, &r) != nil || string(r.ID) != string(want) {
			continue // not the answer to this request
		}
		if r.Error != nil {
			return nil, &errRPC{r.Error.Code, r.Error.Message}
		}
		return r.Result, nil
	}
}

// toolResult is what a tools/call gives the fake agent.
type toolResult struct {
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// call calls a tool. A JSON-RPC error comes back as a failed call whose
// output is the error.
func (c *mcpClient) call(id, name string, args json.RawMessage) (toolResult, error) {
	res, err := c.request("tools/call", map[string]any{
		"name": name, "arguments": args,
		// As Claude Code does, so the spool records the call's ID.
		"_meta": map[string]any{"claudecode/toolUseId": id},
	})
	var rpc *errRPC
	if errors.As(err, &rpc) {
		out, _ := json.Marshal(rpc.Error())
		return toolResult{StructuredContent: out, IsError: true}, nil
	}
	if err != nil {
		return toolResult{}, err
	}
	var tr toolResult
	if err := json.Unmarshal(res, &tr); err != nil {
		return toolResult{}, fmt.Errorf("tools/call result %s: %w", res, err)
	}
	return tr, nil
}

// close ends the tool server's stdin and reaps it.
func (c *mcpClient) close() error {
	c.stdin.Close()
	if err := c.cmd.Wait(); err != nil {
		return fmt.Errorf("the tool server: %w", err)
	}
	return nil
}
