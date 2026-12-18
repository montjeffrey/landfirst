package serve

import (
	"bytes"
	"encoding/json"

	"github.com/montjeffrey/landfirst/internal/tui"
)

// jsonrpcVersion is the one wire constant both server.go's landfirst/*
// protocol and mcp.go's MCP protocol share - both are JSON-RPC 2.0 (plan
// §2.6; MCP is JSON-RPC 2.0 by its own spec), only the framing and method
// names differ.
const jsonrpcVersion = "2.0"

// nullID is what a response carries in place of an echoed request id when
// there is no request to echo - a top-level parse failure, per JSON-RPC
// 2.0's own rule that such a response's id MUST be null rather than absent.
var nullID = json.RawMessage("null")

// rpcRequest is deliberately loose (Params as RawMessage, ID left
// unvalidated) because both servers need to inspect Method before they know
// which concrete params type to decode into.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// isNotification reports whether req carries no id - a JSON-RPC 2.0
// Notification, which must never receive a response (§4.1 of the spec:
// "The Server MUST NOT reply to a Notification").
func (req rpcRequest) isNotification() bool { return len(req.ID) == 0 }

// parseRequest decodes one message. When it reports an error, the returned
// request's ID is the one to answer with: the request's own when it could be
// read, null otherwise.
func parseRequest(b []byte) (rpcRequest, *rpcError) {
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) > 0 && t[0] == '[' {
		return rpcRequest{ID: nullID}, &rpcError{Code: codeInvalidRequest, Message: "batch requests are not supported"}
	}
	var req rpcRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return rpcRequest{ID: nullID}, &rpcError{Code: codeParseError, Message: err.Error()}
	}
	if req.JSONRPC != jsonrpcVersion || req.Method == "" {
		if req.isNotification() {
			req.ID = nullID
		}
		return req, &rpcError{Code: codeInvalidRequest, Message: `not a JSON-RPC 2.0 request: "jsonrpc" must be "2.0" and "method" must be set`}
	}
	return req, nil
}

// encode marshals a message for the wire with the characters tui.Sanitize keeps
// off a terminal (DEL, C1 controls, bidi overrides and other format characters)
// escaped as \uXXXX. Branch names, paths and commit subjects come from the
// repository, which anyone can write to; an editor panel or a model reading this
// stream must not meet them raw. Decoded, the values are unchanged.
func encode(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return tui.EscapeJSON(b), nil
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcError is the JSON-RPC 2.0 error object. Standard codes below follow
// the spec's own reserved range; landfirst's own codes (server.go) and
// invalidParamsError (dispatch.go) build on the same shape.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)
