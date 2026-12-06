// Command mcp-echo is the smallest MCP server over Streamable HTTP that an
// agent can use: one tool, echo, which returns its argument. It exists for the
// end-to-end scenario skills-and-mcp (deploy/k8s/e2e), which binds it to an
// agent in Multica and has fake-claude call it from inside a pod.
//
// Every request must carry "Authorization: Bearer <secret>"; the secret is the
// file MCP_ECHO_SECRET_FILE names. The server is stateless: a POST of one
// JSON-RPC message gets one application/json answer, a notification gets 202.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var echoTool = map[string]any{
	"name":        "echo",
	"description": "Returns its text argument unchanged.",
	"inputSchema": map[string]any{
		"type":       "object",
		"properties": map[string]any{"text": map[string]any{"type": "string"}},
		"required":   []string{"text"},
	},
}

// handler serves the MCP endpoint for clients that present secret.
func handler(sealed string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || subtle.ConstantTimeCompare([]byte(got), []byte(sealed)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req request
		if err != nil || json.Unmarshal(body, &req) != nil {
			http.Error(w, "not a JSON-RPC message", http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 { // a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		res, rerr := dispatch(req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
	})
}

func dispatch(req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mcp-echo", "version": "1.0.0"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{echoTool}}, nil
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Text string `json:"text"`
			} `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil || p.Name != "echo" {
			return nil, &rpcError{Code: -32602, Message: "unknown tool"}
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": p.Arguments.Text}}}, nil
	}
	return nil, &rpcError{Code: -32601, Message: "method not found"}
}

func run() error {
	file := os.Getenv("MCP_ECHO_SECRET_FILE")
	if file == "" {
		return errors.New("set MCP_ECHO_SECRET_FILE to a file holding the bearer secret")
	}
	secret, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return fmt.Errorf("read the secret from %s: %v", file, err)
	}
	addr := os.Getenv("MCP_ECHO_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8798"
	}
	log.Printf("mcp-echo listening on %s", addr)
	srv := &http.Server{Addr: addr, Handler: handler(strings.TrimSpace(string(secret))), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
