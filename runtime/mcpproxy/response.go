package mcpproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

// AcceptMCP is the Accept header a Streamable HTTP client has to send. The
// server picks which of the two it answers with.
const AcceptMCP = "application/json, text/event-stream"

// The most yaaf reads of one answer, after decompression. Agents' owners pick
// the servers, so without a limit one could use up the process's memory. A
// tool's result can hold files or images, so it gets more room than a list.
const (
	MaxToolListBytes   = 2 << 20
	maxToolResultBytes = 16 << 20
)

// ReadRPCResponse reads the JSON-RPC response to one request from resp, which
// is either a JSON body or an event stream. A stream can carry notifications
// and requests before the response, and can stay open after it, so reading
// stops at the response. More than limit bytes is an error.
func ReadRPCResponse(resp *http.Response, limit int64) ([]byte, error) {
	body := &cappedReader{r: resp.Body, left: limit}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		raw, err := io.ReadAll(body)
		if err != nil && !errors.Is(err, errResponseTooLarge) && json.Valid(raw) {
			err = nil // the whole answer came before the connection broke
		}
		return raw, err
	}
	lines := bufio.NewReader(body)
	var data []byte
	for {
		line, err := lines.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(append(data, strings.TrimPrefix(v, " ")...), '\n')
		}
		if line == "" || err == io.EOF { // the end of an event
			if isRPCResponse(data) {
				return data, nil
			}
			data = data[:0]
		}
		if err == io.EOF {
			return nil, errors.New("the MCP server's event stream ended without a response")
		}
	}
}

func isRPCResponse(msg []byte) bool {
	if len(bytes.TrimSpace(msg)) == 0 {
		return false
	}
	var m struct {
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	return json.Unmarshal(msg, &m) == nil && m.Method == "" && (m.Result != nil || m.Error != nil)
}

var errResponseTooLarge = errors.New("the MCP server's response is too large")

type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, errResponseTooLarge
	}
	return n, err
}
