package serve

// mcp.go is the P1-4 "landfirst mcp" deliverable: a minimal Model Context
// Protocol server exposing the Engine's read-only surface as MCP tools, for
// an MCP-speaking client (Claude Code, Claude Desktop, Zed's MCP support, ...).
// The plan's own §2.6 "MCP mapping" is explicit about the shape: "tools
// landfirst_snapshot, landfirst_decide, landfirst_graph, read-only. execute
// is deliberately not exposed to the agent." No resources, no execute, no
// worktree add/remove/prune - an agent must never be able to mutate the
// repo through this surface (plan §5: "MCP exposure. Read-only tools only.
// An agent must not be able to push or delete through the panel's
// credentials"); a human confirms an Execute at the TUI (or, later, the
// panel), never an LLM.
//
// Transport is newline-delimited JSON, not this package's own Content-Length
// framing (frame.go/server.go): the plan's Content-Length framing is this
// codebase's own choice for the landfirst/* protocol, but MCP's stdio
// transport is specified as one complete JSON-RPC message per line. The
// plan is silent on this specifically for the mcp shim, but getting it
// wrong makes this unusable by every real MCP client (Claude Code
// included), which is the entire point of the deliverable - so this follows
// MCP's actual spec here rather than the neighboring protocol's framing.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"github.com/montjeffrey/landfirst/internal/engine"
)

// mcpProtocolVersion is only ever used as a fallback for a client that
// omits protocolVersion from its own initialize params - handleInitialize
// otherwise just echoes back whatever the client requested. This server
// implements no version-specific MCP behavior (initialize/tools.list/
// tools.call/notifications.initialized have been stable across MCP
// revisions), so there is no real negotiation to do; echoing avoids
// hardcoding a version string this binary would otherwise need updating
// forever.
const mcpProtocolVersion = "2025-06-18"

type MCPServer struct {
	eng     engine.Engine
	version string
	disp    *dispatcher

	wMu    sync.Mutex
	out    io.Writer
	broken bool
}

func NewMCPServer(eng engine.Engine, version string) *MCPServer {
	return &MCPServer{eng: eng, version: version, disp: &dispatcher{eng: eng}}
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// mcpTools is exactly the plan's own list, in the plan's own order. Every
// entry is read-only by construction: each Name below routes (in
// handleToolsCall) to one of dispatcher's read methods, never execute or a
// WorktreeService method - there is no tool name that could reach those.
var mcpTools = []mcpTool{
	{
		Name:        "landfirst_snapshot",
		Description: "Repository state: every in-flight branch or detached unit with its landing verdict, worktrees, fork points, and file-level contentions between branches.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"stage": map[string]any{
					"type":        "string",
					"enum":        []string{"fast", "full"},
					"description": "fast skips contention probing; full (default) runs it.",
				},
			},
		},
	},
	{
		Name:        "landfirst_decide",
		Description: "The decision tree of possible next actions for one unit (branch or detached worktree) from landfirst_snapshot, with the engine's own suggested action.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"unitId": map[string]any{
					"type":        "string",
					"description": `A Unit.ID from landfirst_snapshot, e.g. "branch:feature-x" or "detached:abc1234".`,
				},
			},
			"required": []string{"unitId"},
		},
	},
	{
		Name:        "landfirst_graph",
		Description: "The laid-out commit graph window: commits with row/lane/color, and the edges between them.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit":    map[string]any{"type": "integer", "description": "Commits to draw; -1 for the entire history. Default 400."},
				"branches": map[string]any{"type": "integer", "description": "Branches given their own lane; -1 for every branch. Default 10."},
				"all":      map[string]any{"type": "boolean", "description": "Draw the entire topology: every branch, every commit."},
			},
		},
	},
}

// Run reads one JSON-RPC message per line from in and writes responses to
// out until in reaches EOF, ctx is canceled, or a write to out fails.
// Unlike server.go's Run, requests are handled synchronously, one at a
// time: a single MCP client calls one tool, waits for its result, then
// calls the next - there is no pipelining to exploit the way a batching LSP
// client might, so the extra goroutine-per-request machinery server.go
// carries for that reason has nothing to buy here.
func (s *MCPServer) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = out
	scanner := bufio.NewScanner(in)
	// A Snapshot/Graph result returned as a tool's own request is small
	// (unitId, stage, limit/branches/all), but bufio.Scanner's 64KiB default
	// token limit is easy to imagine a client exceeding with a large pasted
	// argument; raised defensively since the cost is one slice.
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		if s.isBroken() {
			return nil
		}

		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue // blank keep-alive line - nothing to do
		}

		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			s.writeResponse(nullID, nil, &rpcError{Code: codeParseError, Message: err.Error()})
			continue
		}
		if req.isNotification() {
			// notifications/initialized and any other client notification -
			// JSON-RPC 2.0 forbids a reply, and this server has nothing
			// stateful to do in response to one.
			continue
		}
		s.handle(ctx, req)
	}
	return scanner.Err()
}

func (s *MCPServer) handle(ctx context.Context, req rpcRequest) {
	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "ping":
		s.writeResponse(req.ID, struct{}{}, nil)
	case "tools/list":
		s.writeResponse(req.ID, mcpToolsListResult{Tools: mcpTools}, nil)
	case "tools/call":
		s.handleToolsCall(ctx, req)
	default:
		s.writeResponse(req.ID, nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method})
	}
}

type mcpToolsListResult struct {
	Tools []mcpTool `json:"tools"`
}

type mcpInitializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpInitializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      mcpServerInfo  `json:"serverInfo"`
}

func (s *MCPServer) handleInitialize(req rpcRequest) {
	var p mcpInitializeParams
	_ = json.Unmarshal(req.Params, &p) // best-effort: an unparsable/absent params falls through to the default below
	version := p.ProtocolVersion
	if version == "" {
		version = mcpProtocolVersion
	}
	s.writeResponse(req.ID, mcpInitializeResult{
		ProtocolVersion: version,
		Capabilities:    map[string]any{"tools": map[string]any{}},
		ServerInfo:      mcpServerInfo{Name: "landfirst", Version: s.version},
	}, nil)
}

type mcpCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

// handleToolsCall routes to the one dispatcher method mcpTools above names,
// then draws a line the rest of this package does not have to: a bad tool
// name or unparsable params is a protocol-level problem (JSON-RPC error,
// same as server.go's toRPCError for invalidParamsError), but an Engine
// error from a *valid* call (no such unitId, a git failure) is reported
// inside a successful result with isError:true instead - the MCP
// convention for a tool that ran but failed, so the calling model sees the
// failure text and can react to it instead of the call simply erroring out
// from underneath it.
func (s *MCPServer) handleToolsCall(ctx context.Context, req rpcRequest) {
	var p mcpCallParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeResponse(req.ID, nil, &rpcError{Code: codeInvalidParams, Message: err.Error()})
		return
	}

	var (
		result any
		err    error
	)
	switch p.Name {
	case "landfirst_snapshot":
		result, err = s.disp.snapshot(ctx, p.Arguments)
	case "landfirst_decide":
		result, err = s.disp.decide(ctx, p.Arguments)
	case "landfirst_graph":
		result, err = s.disp.graph(ctx, p.Arguments)
	default:
		s.writeResponse(req.ID, nil, &rpcError{Code: codeInvalidParams, Message: "unknown tool: " + p.Name})
		return
	}
	if err != nil {
		s.writeResponse(req.ID, mcpCallResult{Content: []mcpContent{{Type: "text", Text: err.Error()}}, IsError: true}, nil)
		return
	}

	text, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		// result is always a protocol.* type built by dispatch.go from a
		// live Engine call - none of those can hold anything JSON can't
		// encode. Mirrors engine.go's own revisionOf panic for the same
		// reason.
		panic(fmt.Sprintf("serve: mcp tool result is not JSON-encodable: %v", err))
	}
	s.writeResponse(req.ID, mcpCallResult{Content: []mcpContent{{Type: "text", Text: string(text)}}}, nil)
}

func (s *MCPServer) writeResponse(id json.RawMessage, result any, rpcErr *rpcError) {
	resp := rpcResponse{JSONRPC: jsonrpcVersion, ID: id, Error: rpcErr}
	if rpcErr == nil {
		resp.Result = result
	}
	b, err := json.Marshal(resp)
	if err != nil {
		panic(fmt.Sprintf("serve: mcp response is not JSON-encodable: %v", err))
	}

	s.wMu.Lock()
	defer s.wMu.Unlock()
	if _, werr := s.out.Write(append(b, '\n')); werr != nil {
		// The client's pipe is gone - stop trying to write further
		// responses; Run's loop notices via isBroken on its next iteration
		// (or simply exits once scanner.Scan reflects the same closed pipe).
		s.broken = true
	}
}

func (s *MCPServer) isBroken() bool {
	s.wMu.Lock()
	defer s.wMu.Unlock()
	return s.broken
}
