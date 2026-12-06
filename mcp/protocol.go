package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// MaxLine is the longest message line the server reads, newline excluded:
// 8 MiB. A longer line is answered with a parse error and the rest of it
// is discarded as it arrives, so the server never buffers more than this.
const MaxLine = 8 << 20

// JSON-RPC error codes the server uses.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// lineReader reads newline-delimited lines of at most max bytes.
type lineReader struct {
	r   *bufio.Reader
	max int
}

func newLineReader(r io.Reader, max int) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10), max: max}
}

// next returns the next line without its line ending ("\n" or "\r\n").
// tooLong reports a line over the limit, whose content is dropped. A last
// line without a newline is returned before io.EOF.
func (lr *lineReader) next() (line []byte, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, err := lr.r.ReadSlice('\n')
		if !tooLong {
			// One byte of slack for the newline itself.
			if len(buf)+len(chunk) > lr.max+2 {
				tooLong, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(buf) == 0 && !tooLong {
				return nil, false, io.EOF
			}
		default:
			return nil, false, err
		}
		buf = bytes.TrimSuffix(buf, []byte("\n"))
		buf = bytes.TrimSuffix(buf, []byte("\r"))
		if tooLong || len(buf) > lr.max {
			return nil, true, nil
		}
		return buf, false, nil
	}
}

// message is one JSON-RPC message as read: a request (ID set), or a
// notification (no ID).
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  *string         `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcError is a JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// response is a JSON-RPC response. Exactly one of Result and Error is set.
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var nullID = json.RawMessage("null")

// parseMessage reads one line as a JSON-RPC message. On failure it returns
// the error to answer with, and the ID to answer to (null when the message
// has none that can be used).
func parseMessage(line []byte) (message, json.RawMessage, *rpcError) {
	trimmed := bytes.TrimLeft(line, " \t\r\n")
	if !json.Valid(line) {
		return message{}, nullID, &rpcError{codeParseError, "parse error: the line is not valid JSON"}
	}
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return message{}, nullID, &rpcError{codeInvalidRequest, "invalid request: batches are not supported"}
	}
	var m message
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(line, &m) != nil {
		return message{}, nullID, &rpcError{codeInvalidRequest, "invalid request: a message must be a JSON-RPC 2.0 object"}
	}
	if m.ID != nil {
		var b bytes.Buffer
		json.Compact(&b, m.ID) // m.ID is valid JSON
		m.ID = b.Bytes()
		if !validID(m.ID) {
			return message{}, nullID, &rpcError{codeInvalidRequest, "invalid request: id must be a string, a number or null"}
		}
	}
	if m.Method == nil {
		id := m.ID
		if id == nil {
			id = nullID
		}
		return message{}, id, &rpcError{codeInvalidRequest, "invalid request: no method"}
	}
	return m, nil, nil
}

// validID reports whether a compact JSON value can be a request ID.
func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return false
	}
	switch c := id[0]; {
	case c == '"', c == '-', c >= '0' && c <= '9':
		return true
	}
	return string(id) == "null"
}
