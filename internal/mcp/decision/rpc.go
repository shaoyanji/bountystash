package decision

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// JSON-RPC 2.0 and MCP error codes.
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
	CodeNotFound       = -32002 // MCP: resource not found
	CodeRateLimited    = -32029 // implementation-defined: rate limit or daily quota exceeded
)

// Latest protocol version this server speaks; older ones are accepted.
const (
	ProtocolVersion = "2025-06-18"
	ServerName      = "bountystash-decision"
)

var supportedVersions = map[string]bool{"2025-06-18": true, "2025-03-26": true, "2024-11-05": true}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Server is the JSON-RPC 2.0 MCP handler.
type Server struct {
	Engine  *Engine
	Version string
}

var nullID = json.RawMessage("null")

func errResp(id json.RawMessage, code int, msg string) rpcResponse {
	if len(id) == 0 {
		id = nullID
	}
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

// Handle processes one JSON-RPC payload (single or batch) for tenant. ok is
// false when nothing should be sent back (notifications only).
func (s *Server) Handle(tenant string, body []byte) (resp []byte, ok bool) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return mustJSON(errResp(nil, CodeInvalidRequest, "empty request")), true
	}
	if body[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(body, &items); err != nil {
			return mustJSON(errResp(nil, CodeParse, "parse error")), true
		}
		if len(items) == 0 {
			return mustJSON(errResp(nil, CodeInvalidRequest, "empty batch")), true
		}
		if len(items) > 50 {
			return mustJSON(errResp(nil, CodeInvalidRequest, "batch too large")), true
		}
		out := []rpcResponse{}
		for _, it := range items {
			if r, has := s.one(tenant, it); has {
				out = append(out, r)
			}
		}
		if len(out) == 0 {
			return nil, false
		}
		return mustJSON(out), true
	}
	r, has := s.one(tenant, body)
	if !has {
		return nil, false
	}
	return mustJSON(r), true
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(errResp(nil, CodeInternal, "encode error"))
	}
	return b
}

func (s *Server) one(tenant string, raw json.RawMessage) (rpcResponse, bool) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return errResp(nil, CodeParse, "parse error"), true
		}
		return errResp(nil, CodeInvalidRequest, "invalid request"), true
	}
	isNotification := len(req.ID) == 0
	if !isNotification {
		t := bytes.TrimSpace(req.ID)
		if !(len(t) > 0 && (t[0] == '"' || t[0] == '-' || (t[0] >= '0' && t[0] <= '9') || string(t) == "null")) {
			return errResp(nil, CodeInvalidRequest, "id must be string, number or null"), true
		}
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return errResp(req.ID, CodeInvalidRequest, "invalid request"), true
	}
	result, rerr := s.dispatch(tenant, req)
	if isNotification {
		return rpcResponse{}, false
	}
	if rerr != nil {
		return errResp(req.ID, rerr.Code, rerr.Message), true
	}
	return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}, true
}

func (s *Server) dispatch(tenant string, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := ProtocolVersion
		if supportedVersions[p.ProtocolVersion] {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}, "resources": map[string]any{"listChanged": false, "subscribe": false}},
			"serverInfo":      map[string]any{"name": ServerName, "version": s.Version},
			"instructions":    "Tenant identity is taken from the transport. Never pass tenant_id in tool arguments.",
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolDefs()}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		dec := json.NewDecoder(bytes.NewReader(req.Params))
		if err := dec.Decode(&p); err != nil || p.Name == "" {
			return nil, &rpcError{Code: CodeInvalidParams, Message: "tools/call requires params.name"}
		}
		out, err := s.Engine.CallTool(tenant, p.Name, p.Arguments)
		switch {
		case err == nil:
			b, _ := json.Marshal(out)
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}, "structuredContent": json.RawMessage(b), "isError": false}, nil
		case errors.Is(err, ErrUnknown):
			return nil, &rpcError{Code: CodeInvalidParams, Message: "unknown tool"}
		case errors.Is(err, ErrBadParams):
			return nil, &rpcError{Code: CodeInvalidParams, Message: err.Error()}
		case errors.Is(err, ErrNotFound):
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": "not found"}}, "isError": true}, nil
		default:
			return nil, &rpcError{Code: CodeInternal, Message: "internal error"}
		}
	case "resources/list":
		ids, err := s.Engine.ContextIDs(tenant)
		if err != nil {
			return nil, &rpcError{Code: CodeInternal, Message: "internal error"}
		}
		list := []any{resDesc("bountystash://agents/capacity", "Agent capacity", "Live SNR table per agent and task class")}
		for _, id := range ids {
			list = append(list, map[string]any{"uri": "bountystash://contexts/" + id, "name": "Context " + id, "mimeType": "application/json"})
			list = append(list, map[string]any{"uri": "bountystash://models/" + id + "/latest", "name": "Latest model " + id, "mimeType": "application/json"})
		}
		return map[string]any{"resources": list}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{
			map[string]any{"uriTemplate": "bountystash://contexts/{id}", "name": "Workflow context", "mimeType": "application/json"},
			map[string]any{"uriTemplate": "bountystash://models/{id}/latest", "name": "Latest decision model", "mimeType": "application/json"},
		}}, nil
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.URI == "" {
			return nil, &rpcError{Code: CodeInvalidParams, Message: "resources/read requires params.uri"}
		}
		return s.readResource(tenant, p.URI)
	}
	return nil, &rpcError{Code: CodeMethodNotFound, Message: "method not found"}
}

func resDesc(uri, name, desc string) map[string]any {
	return map[string]any{"uri": uri, "name": name, "description": desc, "mimeType": "application/json"}
}

func (s *Server) readResource(tenant, uri string) (any, *rpcError) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "bountystash" {
		return nil, &rpcError{Code: CodeInvalidParams, Message: "unsupported uri"}
	}
	parts := strings.Split(strings.Trim(u.Host+u.Path, "/"), "/")
	var data any
	switch {
	case len(parts) == 2 && parts[0] == "contexts":
		data, err = s.Engine.Context(tenant, parts[1])
	case len(parts) == 3 && parts[0] == "models" && parts[2] == "latest":
		data, err = s.Engine.LatestModel(tenant, parts[1])
	case len(parts) == 2 && parts[0] == "agents" && parts[1] == "capacity":
		data, err = s.Engine.Capacity(tenant)
	default:
		return nil, &rpcError{Code: CodeInvalidParams, Message: "unsupported uri"}
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, &rpcError{Code: CodeNotFound, Message: "resource not found"}
	case err != nil:
		return nil, &rpcError{Code: CodeInternal, Message: "internal error"}
	}
	b, _ := json.Marshal(data)
	return map[string]any{"contents": []any{map[string]any{"uri": uri, "mimeType": "application/json", "text": string(b)}}}, nil
}

// ServeStdio runs newline-delimited JSON-RPC until r is exhausted.
func (s *Server) ServeStdio(r io.Reader, w io.Writer, tenant string) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if resp, ok := s.Handle(tenant, line); ok {
			if _, err := fmt.Fprintf(w, "%s\n", resp); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}
