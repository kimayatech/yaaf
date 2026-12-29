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

// ReadRPCResponse reads the JSON-RPC response to one request from resp, which
// is either a JSON body or an event stream. A stream can carry notifications
// and requests before the response, and can stay open after it, so reading
// stops at the response. More than limit bytes is an error; 0 is no limit.
func ReadRPCResponse(resp *http.Response, limit int64) ([]byte, error) {
	body := io.Reader(resp.Body)
	if limit > 0 {
		body = &cappedReader{r: body, left: limit}
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "text/event-stream" {
		return io.ReadAll(body)
	}
	lines := bufio.NewReader(body)
	var data []string
	for {
		line, err := lines.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(v, " "))
		}
		if line == "" || err == io.EOF { // the end of an event
			msg := []byte(strings.Join(data, "\n"))
			data = nil
			if isRPCResponse(msg) {
				return msg, nil
			}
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
