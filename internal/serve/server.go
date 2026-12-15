package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/montjeffrey/landfirst/internal/engine"
)

// Server is the plan's §2.6 landfirst/* JSON-RPC 2.0 protocol over
// LSP-style Content-Length framing (the P1-4 "serve --stdio" deliverable).
// Method table (params -> result; params/result types are this package's
// own request-scoped structs or the protocol.* wire types directly, per
// dispatch.go):
//
//	landfirst/initialize      {clientName, protocolVersion} -> {serverVersion, capabilities}
//	landfirst/snapshot        {stage, maxPairs?}             -> protocol.Snapshot
//	landfirst/subscribe       {}                             -> {}, then landfirst/changed notifications for the life of the connection
//	landfirst/graph           protocol.GraphOptions          -> protocol.Graph
//	landfirst/decide          {unitId}                       -> protocol.DecisionTree
//	landfirst/execute         protocol.ExecuteRequest        -> protocol.ExecuteResult
//	landfirst/worktree/add    protocol.WorktreeAddRequest    -> protocol.ExecuteResult
//	landfirst/worktree/remove protocol.WorktreeRemoveRequest -> protocol.ExecuteResult
//	landfirst/worktree/prune  {}                             -> protocol.ExecuteResult
//	landfirst/shutdown        {}                             -> {}, then Run returns
//
// landfirst/diff is not implemented: the plan's own method table marks it
// "P2", not P1.
//
// Error codes follow the plan's own §2.6 assignments where it makes one
// (-32010/-32011); every other Engine sentinel gets an adjacent code in the
// same reserved server-error range, since the plan does not itself assign
// one - see toRPCError.
type Server struct {
	eng     engine.Engine
	version string
	disp    *dispatcher

	wMu    sync.Mutex
	out    io.Writer
	cancel context.CancelFunc
}

func NewServer(eng engine.Engine, version string) *Server {
	return &Server{eng: eng, version: version, disp: &dispatcher{eng: eng}}
}

// Run reads Content-Length-framed requests from in and writes framed
// responses (and, after a subscribe, landfirst/changed notifications) to
// out until in reaches a clean EOF, ctx is canceled, a landfirst/shutdown
// request arrives, or a write to out fails (a broken pipe is fatal to this
// connection - there is no one left to answer). Reading in itself is not
// preemptible by ctx while blocked on a single Read: that is an inherent
// limit of Go's stdio, the same one every LSP-style stdio server has: ctx
// is checked between frames, and governs in-flight Engine calls and the
// subscribe stream, but a client that stops sending without closing stdin
// keeps this call blocked in readFrame until it does.
//
// Each request is dispatched in its own goroutine rather than handled
// in-line: engine.go's own doc is explicit that a shared *engine serving
// concurrent callers is exactly the scenario it is built for (mu guards
// last/snap precisely because two of Snapshot/Decide/Execute can already be
// in flight at once through the TUI's own bubbletea driver), so a slow
// full-stage Snapshot here should not stall a concurrent Decide the same
// way it does not stall the TUI. Responses may therefore arrive out of
// request order - correct per JSON-RPC 2.0, which correlates by id, not
// order - and all writes to out go through wMu so two goroutines' bytes can
// never interleave on the wire.
func (s *Server) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	s.out = out
	s.cancel = cancel

	r := bufio.NewReader(in)
	var wg sync.WaitGroup
	// Deliberately in this order, not the reverse: defers run LIFO, and a
	// landfirst/subscribe goroutine (handleSubscribe) blocks in `range ch`
	// until ctx is canceled - engine.Watch's own documented contract closes
	// the channel only then. cancel() must therefore fire *before* wg.Wait
	// blocks, or shutdown deadlocks forever waiting for a goroutine that is
	// itself waiting for this same cancel to run. Caught by an end-to-end
	// smoke test (subscribe, then shutdown) hanging; server_test.go's own
	// TestServerSubscribeThenShutdownReturnsPromptly pins it down.
	defer wg.Wait()
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		frame, err := readFrame(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		var req rpcRequest
		if err := json.Unmarshal(frame, &req); err != nil {
			s.writeResponse(nullID, nil, &rpcError{Code: codeParseError, Message: err.Error()})
			continue
		}
		if req.isNotification() {
			// landfirst/* defines no client-sent notifications today, but
			// per JSON-RPC 2.0 §4.1 a Notification (no id) never gets a
			// reply regardless of method - so this is handled by doing
			// nothing, not by rejecting it.
			continue
		}

		if req.Method == "landfirst/shutdown" {
			// Answered in-line, on the read loop itself, rather than in its
			// own goroutine: nothing after this request should be read or
			// started once it is acknowledged.
			s.writeResponse(req.ID, struct{}{}, nil)
			return nil
		}

		wg.Add(1)
		go func(req rpcRequest) {
			defer wg.Done()
			s.handle(ctx, req)
		}(req)
	}
}

func (s *Server) handle(ctx context.Context, req rpcRequest) {
	switch req.Method {
	case "landfirst/initialize":
		s.handleInitialize(req)
	case "landfirst/subscribe":
		s.handleSubscribe(ctx, req)
	case "landfirst/snapshot":
		s.call(ctx, req, s.disp.snapshot)
	case "landfirst/graph":
		s.call(ctx, req, s.disp.graph)
	case "landfirst/decide":
		s.call(ctx, req, s.disp.decide)
	case "landfirst/execute":
		s.call(ctx, req, s.disp.execute)
	case "landfirst/worktree/add":
		s.call(ctx, req, s.disp.worktreeAdd)
	case "landfirst/worktree/remove":
		s.call(ctx, req, s.disp.worktreeRemove)
	case "landfirst/worktree/prune":
		s.call(ctx, req, s.disp.worktreePrune)
	default:
		s.writeResponse(req.ID, nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method})
	}
}

func (s *Server) call(ctx context.Context, req rpcRequest, fn func(context.Context, json.RawMessage) (any, error)) {
	result, err := fn(ctx, req.Params)
	if err != nil {
		s.writeResponse(req.ID, nil, toRPCError(err))
		return
	}
	s.writeResponse(req.ID, result, nil)
}

type initializeCapabilities struct {
	Watch bool `json:"watch"`
	Probe bool `json:"probe"`
	Graph bool `json:"graph"`
}

type initializeResult struct {
	ServerVersion string                 `json:"serverVersion"`
	Capabilities  initializeCapabilities `json:"capabilities"`
}

// handleInitialize does not gate on ClientName/ProtocolVersion - there is
// exactly one protocol version this server speaks, so there is nothing yet
// to negotiate. Capabilities are static (true, true, true): this Engine
// implementation always supports watch/probe/graph; the plan's own table
// leaves unstated what would ever make one false.
func (s *Server) handleInitialize(req rpcRequest) {
	s.writeResponse(req.ID, initializeResult{
		ServerVersion: s.version,
		Capabilities:  initializeCapabilities{Watch: true, Probe: true, Graph: true},
	}, nil)
}

// handleSubscribe acknowledges once, then forwards every engine.Watch event
// as a landfirst/changed notification until the channel closes (ctx
// canceled, per Engine.Watch's own documented contract) - "for the life of
// the connection", per the plan's own subscribe row. This blocks its
// goroutine for that whole lifetime, which Run's WaitGroup already accounts
// for.
func (s *Server) handleSubscribe(ctx context.Context, req rpcRequest) {
	ch, err := s.eng.Watch(ctx)
	if err != nil {
		s.writeResponse(req.ID, nil, toRPCError(err))
		return
	}
	s.writeResponse(req.ID, struct{}{}, nil)
	for ev := range ch {
		s.writeNotification("landfirst/changed", ev)
	}
}

func (s *Server) writeResponse(id json.RawMessage, result any, rpcErr *rpcError) {
	resp := rpcResponse{JSONRPC: jsonrpcVersion, ID: id, Error: rpcErr}
	if rpcErr == nil {
		resp.Result = result
	}
	s.write(resp)
}

func (s *Server) writeNotification(method string, params any) {
	s.write(rpcNotification{JSONRPC: jsonrpcVersion, Method: method, Params: params})
}

func (s *Server) write(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		// Every value passed here is one of this package's own wire structs
		// or a protocol.* type filled in by dispatch.go from a live Engine
		// call - none of those can hold a channel/func/unsupported type.
		// Mirrors engine.go's own revisionOf panic for the same reason.
		panic(fmt.Sprintf("serve: value is not JSON-encodable: %v", err))
	}
	s.wMu.Lock()
	werr := writeFrame(s.out, b)
	s.wMu.Unlock()
	if werr != nil {
		// The client's pipe is gone - nothing further can be delivered, so
		// stop the whole connection rather than let other goroutines keep
		// computing responses no one will ever read.
		s.cancel()
	}
}

// toRPCError maps an Engine sentinel error to the plan's own §2.6 codes
// where it assigns one, and to an adjacent reserved-range code otherwise.
// -32012 ("manual class") is the plan's own assignment for attempting to
// execute a ClassManual action, but is never produced here: engine.Execute's
// actual, already-reviewed contract (execute.go) returns a successful
// ExecuteResult{Ran:false, Argv:...} for that case, not an error - printed
// for the operator, never treated as a failure. Reintroducing an error here
// would misrepresent that success as a JSON-RPC failure and contradict the
// Engine this package is a thin adapter over.
func toRPCError(err error) *rpcError {
	var ip *invalidParamsError
	switch {
	case errors.As(err, &ip):
		return &rpcError{Code: codeInvalidParams, Message: ip.msg}
	case errors.Is(err, engine.ErrStaleRevision):
		return &rpcError{Code: -32010, Message: err.Error()}
	case errors.Is(err, engine.ErrBlocked):
		return &rpcError{Code: -32011, Message: err.Error()}
	case errors.Is(err, engine.ErrActionNotFound):
		return &rpcError{Code: -32013, Message: err.Error()}
	case errors.Is(err, engine.ErrConfirmationMismatch):
		return &rpcError{Code: -32014, Message: err.Error()}
	case errors.Is(err, engine.ErrWorktreeNotFound):
		return &rpcError{Code: -32015, Message: err.Error()}
	case errors.Is(err, engine.ErrUnsafeWorktreePath):
		return &rpcError{Code: -32016, Message: err.Error()}
	case errors.Is(err, engine.ErrInvalidBranchName):
		return &rpcError{Code: -32017, Message: err.Error()}
	default:
		return &rpcError{Code: codeInternalError, Message: err.Error()}
	}
}
