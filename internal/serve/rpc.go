package serve

import "encoding/json"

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
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)
