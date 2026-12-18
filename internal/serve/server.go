package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/montjeffrey/landfirst/internal/engine"
)

// maxInFlight caps concurrent requests on one connection.
const maxInFlight = 16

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

	subscribed atomic.Bool

	// writeSlots bounds the writes queued on this connection; writeLock runs
	// them one at a time, so each one's deadline starts when it begins.
	writeSlots chan struct{}
	writeLock  sync.Mutex
}

// maxQueuedWrites caps writes waiting or running on one connection. A write
// past it is answered at once with codeWritesBusy rather than blocking the
// read loop, so reads and shutdown are never stuck behind a slow push.
const maxQueuedWrites = 4

// codeWritesBusy answers a write refused because maxQueuedWrites are queued.
const codeWritesBusy = -32018

func NewServer(eng engine.Engine, version string) *Server {
	return &Server{eng: eng, version: version, disp: &dispatcher{eng: eng}, writeSlots: make(chan struct{}, maxQueuedWrites)}
}

// Run reads Content-Length-framed requests from in and writes framed
// responses (and, after a subscribe, landfirst/changed notifications) to
// out until in reaches a clean EOF, ctx is canceled, a landfirst/shutdown
// request arrives, or a write to out fails (a broken pipe is fatal to this
// connection - there is no one left to answer). ctx governs in-flight read
// calls and the subscribe stream.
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
//
// The exceptions: execute and worktree/* (writeMethods) run on a context of their own, with their own deadline, so a
// client that disconnects or shuts down, or a Ctrl-C, never kills a push, a
// merge or a worktree removal halfway through - git killed mid-hook leaves
// files staged with no MERGE_HEAD. Run waits for them before it returns.
// They run one at a time, at most maxQueuedWrites queued, apart from the
// maxInFlight cap on reads.
//
// The read loop itself runs in its own goroutine, so a canceled ctx (Ctrl-C)
// ends Run even while that goroutine is still blocked reading stdin.
func (s *Server) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	s.out = out
	s.cancel = cancel

	frames := make(chan frameOrErr)
	go readFrames(ctx, bufio.NewReader(in), frames)
	sem := make(chan struct{}, maxInFlight)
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
		var fr frameOrErr
		select {
		case <-ctx.Done():
			return nil
		case fr = <-frames:
		}
		if fr.err != nil {
			if errors.Is(fr.err, io.EOF) {
				return nil
			}
			return fr.err
		}

		req, rpcErr := parseRequest(fr.frame)
		if rpcErr != nil {
			s.writeResponse(req.ID, nil, rpcErr)
			continue
		}
		if req.Method == "landfirst/shutdown" {
			// Answered in-line, on the read loop itself, rather than in its
			// own goroutine: nothing after this request should be read or
			// started once it is acknowledged. Sent as a notification it
			// still shuts down; it just gets no reply.
			if !req.isNotification() {
				s.writeResponse(req.ID, struct{}{}, nil)
			}
			return nil
		}
		if req.isNotification() {
			// landfirst/* defines no other client-sent notifications, and per
			// JSON-RPC 2.0 §4.1 a Notification (no id) never gets a reply
			// regardless of method - so this is handled by doing nothing,
			// not by rejecting it.
			continue
		}

		// Writes have their own bounded queue and never wait here: one that
		// finds it full is refused at once, so a hung hook cannot fill the
		// read slots below and stall snapshot, decide or shutdown.
		slots := sem
		if writeMethods[req.Method] {
			select {
			case s.writeSlots <- struct{}{}:
			default:
				s.writeResponse(req.ID, nil, &rpcError{Code: codeWritesBusy, Message: fmt.Sprintf("%d writes already queued on this connection; retry when one finishes", maxQueuedWrites)})
				continue
			}
			slots = s.writeSlots
		} else {
			// At most maxInFlight reads at once: a client that floods the
			// pipe waits here, on its own reads, instead of growing
			// goroutines without bound.
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
		}
		wg.Add(1)
		go func(req rpcRequest) {
			defer wg.Done()
			defer func() { <-slots }()
			s.handle(ctx, req)
		}(req)
	}
}

// writeMethods change the repository. They run on writeContext, never on the
// connection's own context - see Run.
var writeMethods = map[string]bool{
	"landfirst/execute":         true,
	"landfirst/worktree/add":    true,
	"landfirst/worktree/remove": true,
	"landfirst/worktree/prune":  true,
}

// writeTimeout bounds one write method. It matches the TUI's own opTimeout
// (internal/tui/model.go): a push through a slow hook or a credential helper
// needs minutes, not git.DefaultTimeout's 30 seconds.
const writeTimeout = 5 * time.Minute

// writeContext detaches a write from ctx's cancellation - the client going
// away must not kill git halfway through - and gives it writeTimeout instead.
func writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
}

func (s *Server) handle(ctx context.Context, req rpcRequest) {
	defer func() {
		// One request's bug must not take down the connection, or the other
		// requests in flight with it.
		if p := recover(); p != nil {
			s.writeResponse(req.ID, nil, &rpcError{Code: codeInternalError, Message: fmt.Sprintf("internal error: %v", p)})
		}
	}()
	if writeMethods[req.Method] {
		// Taken before the deadline starts, so a write that waited behind
		// another still gets its whole writeTimeout for git.
		s.writeLock.Lock()
		defer s.writeLock.Unlock()
		var cancel context.CancelFunc
		ctx, cancel = writeContext(ctx)
		defer cancel()
	}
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
//
// One subscription per connection: a second would deliver every event twice.
func (s *Server) handleSubscribe(ctx context.Context, req rpcRequest) {
	if !s.subscribed.CompareAndSwap(false, true) {
		s.writeResponse(req.ID, nil, &rpcError{Code: codeInvalidRequest, Message: "already subscribed on this connection"})
		return
	}
	ch, err := s.eng.Watch(ctx)
	if err != nil {
		s.subscribed.Store(false) // nothing is subscribed; a retry may succeed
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
	b, err := encode(v)
	if err != nil {
		// Every value passed here is one of this package's own wire structs
		// or a protocol.* type filled in by dispatch.go from a live Engine
		// call - none of those can hold a channel/func/unsupported type.
		// handle's recover turns this into an internal-error reply.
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
