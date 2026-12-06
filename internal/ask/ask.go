// Package ask lets a headless agent put a question to the person at the
// terminal. It has two halves:
//
//   - Serve is a minimal MCP server (JSON-RPC over stdio) offering one tool,
//     ask_user. The agent CLI starts it as `aflow ask-server`.
//   - Listener is the runner's side: a Unix socket the server forwards each
//     question to, so the answer is typed in the terminal aflow is running in.
package ask

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// Unattended is what an agent is told when nobody can answer.
const Unattended = "No one is available to answer right now. Decide yourself, and state the assumption you made in your final reply."

// Request is one question sent from the server to the runner.
type Request struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
}

// Response is the runner's reply.
type Response struct {
	Answer string `json:"answer"`
}

// Listener receives questions on a Unix socket.
type Listener struct {
	Path string
	dir  string
	ln   net.Listener
}

// Listen creates the socket in a fresh temporary directory (socket paths have
// a short length limit, so it cannot live deep inside the session folder).
func Listen() (*Listener, error) {
	dir, err := os.MkdirTemp("", "aflow-")
	if err == nil && len(dir) > 80 {
		os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "aflow-")
	}
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "ask.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &Listener{Path: path, dir: dir, ln: ln}, nil
}

// Serve answers questions with handle until the listener is closed.
func (l *Listener) Serve(handle func(Request) string) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			var req Request
			if json.NewDecoder(c).Decode(&req) != nil {
				return
			}
			json.NewEncoder(c).Encode(Response{Answer: handle(req)})
		}()
	}
}

// Close removes the socket.
func (l *Listener) Close() {
	l.ln.Close()
	os.RemoveAll(l.dir)
}

func registryFile(home, workspace string) string {
	if real, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = real
	}
	sum := sha256.Sum256([]byte(workspace))
	return filepath.Join(home, "active", hex.EncodeToString(sum[:8]))
}

// Register records which socket serves a workspace, so a server started
// without a socket argument can find it from its working directory.
func Register(home, workspace, socket string) error {
	f := registryFile(home, workspace)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return os.WriteFile(f, []byte(socket), 0o600)
}

// Unregister removes a workspace's entry.
func Unregister(home, workspace string) { os.Remove(registryFile(home, workspace)) }

// Lookup returns the socket registered for a working directory or the
// nearest registered folder above it (an agent may run in a sub-folder of the
// workspace), or "".
func Lookup(home, cwd string) string {
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if data, err := os.ReadFile(registryFile(home, dir)); err == nil {
			return strings.TrimSpace(string(data))
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var toolList = map[string]any{"tools": []any{map[string]any{
	"name": "ask_user",
	"description": "Ask the person running this workflow a question and wait for their typed answer. " +
		"Use it when you need a decision or a fact only they can provide.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string", "description": "The question, with enough context to answer it."},
			"options": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Optional short list of choices."},
		},
		"required": []string{"question"},
	},
}}}

// Serve runs the MCP server on in/out until in closes. Questions go to the
// runner listening on socket; if it cannot be reached the agent is told to
// decide for itself.
func Serve(in io.Reader, out io.Writer, socket string) error {
	r := bufio.NewReader(in)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req rpcRequest
			if json.Unmarshal(line, &req) == nil && len(req.ID) > 0 {
				resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
				resp.Result, resp.Error = handle(req, socket)
				if encErr := enc.Encode(resp); encErr != nil {
					return encErr
				}
			}
		}
		if err != nil {
			return nil
		}
	}
}

func handle(req rpcRequest, socket string) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "aflow", "version": "0.1.0"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return toolList, nil
	case "tools/call":
		var p struct {
			Name      string  `json:"name"`
			Arguments Request `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name != "ask_user" {
			return nil, &rpcError{Code: -32602, Message: "unknown tool; the only tool is ask_user"}
		}
		if strings.TrimSpace(p.Arguments.Question) == "" {
			return nil, &rpcError{Code: -32602, Message: "ask_user needs a non-empty `question`"}
		}
		return map[string]any{
			"content": []any{map[string]any{"type": "text", "text": forward(socket, p.Arguments)}},
			"isError": false,
		}, nil
	}
	return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}
}

func forward(socket string, req Request) string {
	if socket == "" {
		return Unattended
	}
	c, err := net.Dial("unix", socket)
	if err != nil {
		return Unattended
	}
	defer c.Close()
	if json.NewEncoder(c).Encode(req) != nil {
		return Unattended
	}
	var resp Response
	if json.NewDecoder(c).Decode(&resp) != nil || strings.TrimSpace(resp.Answer) == "" {
		return Unattended
	}
	return resp.Answer
}
