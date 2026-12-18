package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/montjeffrey/landfirst/internal/engine"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// serverHarness drives a Server over an in-memory pipe pair so tests can
// send frames and read responses/notifications without touching a real
// process's stdio.
type serverHarness struct {
	t      *testing.T
	inW    *io.PipeWriter
	frames chan []byte
	done   chan error
}

func newServerHarness(t *testing.T, fe *fakeEngine) *serverHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &serverHarness{t: t, inW: inW, frames: make(chan []byte, 16), done: make(chan error, 1)}

	srv := NewServer(fe, "test-version")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() {
		err := srv.Run(ctx, inR, outW)
		outW.Close()
		h.done <- err
	}()
	go func() {
		r := bufio.NewReader(outR)
		for {
			f, err := readFrame(r)
			if err != nil {
				close(h.frames)
				return
			}
			h.frames <- f
		}
	}()
	return h
}

func reqID(n int) json.RawMessage { return json.RawMessage(strconv.Itoa(n)) }

func (h *serverHarness) send(req rpcRequest) {
	h.t.Helper()
	req.JSONRPC = jsonrpcVersion
	b, err := json.Marshal(req)
	if err != nil {
		h.t.Fatalf("marshaling request: %v", err)
	}
	if err := writeFrame(h.inW, b); err != nil {
		h.t.Fatalf("writeFrame: %v", err)
	}
}

// sendRaw writes body as a frame verbatim - for cases (malformed JSON) a
// valid rpcRequest value could never produce.
func (h *serverHarness) sendRaw(body []byte) {
	h.t.Helper()
	if err := writeFrame(h.inW, body); err != nil {
		h.t.Fatalf("writeFrame: %v", err)
	}
}

func (h *serverHarness) closeIn() { h.inW.Close() }

func (h *serverHarness) nextFrame(timeout time.Duration) []byte {
	h.t.Helper()
	select {
	case f, ok := <-h.frames:
		if !ok {
			h.t.Fatal("frame stream closed before a frame arrived")
		}
		return f
	case <-time.After(timeout):
		h.t.Fatal("timed out waiting for a frame")
		return nil
	}
}

func (h *serverHarness) wait(timeout time.Duration) error {
	h.t.Helper()
	select {
	case err := <-h.done:
		return err
	case <-time.After(timeout):
		h.t.Fatal("Server.Run did not return in time")
		return nil
	}
}

// wireResponse mirrors rpcResponse but keeps Result as raw JSON instead of
// any - rpcResponse's own Result field is typed any because the *writing*
// side hands it a concrete Go value to marshal, but decoding into any
// yields a generic map/slice a test cannot re-unmarshal into a specific
// struct; RawMessage lets each test do exactly that.
type wireResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func decodeResponse(t *testing.T, frame []byte) wireResponse {
	t.Helper()
	var resp wireResponse
	if err := json.Unmarshal(frame, &resp); err != nil {
		t.Fatalf("decoding response frame: %v\n%s", err, frame)
	}
	return resp
}

// hasIDKey reports whether the top-level object in frame has an "id"
// member at all - rpcResponse's own ID field can't distinguish "no id key"
// from "id key present with value null" (both decode to a nil/empty
// RawMessage), but the two mean different things on the wire: only a
// genuine response (never a notification) may carry either.
func hasIDKey(t *testing.T, frame []byte) bool {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(frame, &m); err != nil {
		t.Fatalf("decoding frame as a generic object: %v\n%s", err, frame)
	}
	_, ok := m["id"]
	return ok
}

func TestServerSnapshotRoundTrip(t *testing.T) {
	want := &protocol.Snapshot{Revision: "rev-1", Stage: protocol.StageFull, Repo: protocol.RepoInfo{Name: "landfirst"}}
	fe := &fakeEngine{snapshotResult: want}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/snapshot", Params: json.RawMessage(`{"stage":"full"}`)})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var got protocol.Snapshot
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if got.Revision != want.Revision {
		t.Fatalf("Revision = %q, want %q", got.Revision, want.Revision)
	}
	if fe.snapshotOpts.Stage != protocol.StageFull {
		t.Fatalf("engine saw Stage = %q, want %q", fe.snapshotOpts.Stage, protocol.StageFull)
	}
}

// TestServerSnapshotDefaultsStageWhenOmitted covers the deliberate default
// this package adds beyond the plan's own {stage} params shape (dispatch.go).
func TestServerSnapshotDefaultsStageWhenOmitted(t *testing.T) {
	fe := &fakeEngine{snapshotResult: &protocol.Snapshot{Revision: "r"}}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/snapshot"})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if fe.snapshotOpts.Stage != protocol.StageFull {
		t.Fatalf("omitted stage defaulted to %q, want %q", fe.snapshotOpts.Stage, protocol.StageFull)
	}
}

func TestServerMethodNotFound(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/no-such-method"})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error == nil || resp.Error.Code != codeMethodNotFound {
		t.Fatalf("error = %+v, want code %d", resp.Error, codeMethodNotFound)
	}
}

func TestServerInvalidParams(t *testing.T) {
	cases := map[string]struct {
		method string
		params string
	}{
		"malformed params shape":  {"landfirst/decide", `123`},
		"missing required unitId": {"landfirst/decide", `{}`},
		"bad stage enum value":    {"landfirst/snapshot", `{"stage":"medium"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newServerHarness(t, &fakeEngine{})
			defer h.closeIn()

			h.send(rpcRequest{ID: reqID(1), Method: tc.method, Params: json.RawMessage(tc.params)})
			resp := decodeResponse(t, h.nextFrame(2*time.Second))
			if resp.Error == nil || resp.Error.Code != codeInvalidParams {
				t.Fatalf("error = %+v, want code %d", resp.Error, codeInvalidParams)
			}
		})
	}
}

func TestServerParseErrorOnMalformedJSONBody(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.sendRaw([]byte(`{"jsonrpc":"2.0","id":1,"method":`)) // truncated/invalid JSON
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error == nil || resp.Error.Code != codeParseError {
		t.Fatalf("error = %+v, want code %d", resp.Error, codeParseError)
	}
	if string(resp.ID) != "null" {
		t.Fatalf("id = %s, want null (request id unknowable for a parse error)", resp.ID)
	}
}

func TestServerEngineSentinelErrorCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"stale revision", engine.ErrStaleRevision, -32010},
		{"blocked precondition", engine.ErrBlocked, -32011},
		{"action not found", engine.ErrActionNotFound, -32013},
		{"confirmation mismatch", engine.ErrConfirmationMismatch, -32014},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fe := &fakeEngine{executeErr: tc.err}
			h := newServerHarness(t, fe)
			defer h.closeIn()

			h.send(rpcRequest{ID: reqID(1), Method: "landfirst/execute", Params: json.RawMessage(`{"actionId":"branch:x/push","revision":"r1","confirmation":"abc"}`)})
			resp := decodeResponse(t, h.nextFrame(2*time.Second))
			if resp.Error == nil || resp.Error.Code != tc.code {
				t.Fatalf("error = %+v, want code %d", resp.Error, tc.code)
			}
		})
	}
}

// TestServerManualClassExecuteIsNotAnError is the flagged deviation from
// the plan's own §2.6 table (-32012 "manual class"): engine.Execute's real
// contract returns a successful ExecuteResult{Ran:false} for a ClassManual
// action, never an error, so this package never manufactures one either.
func TestServerManualClassExecuteIsNotAnError(t *testing.T) {
	fe := &fakeEngine{executeResult: &protocol.ExecuteResult{Ran: false, Argv: []string{"rebase", "origin/main"}, Revision: "r2"}}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/execute", Params: json.RawMessage(`{"actionId":"branch:x/rebase-onto-base","revision":"r1","confirmation":"abc"}`)})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error for a ClassManual result: %+v", resp.Error)
	}
	var got protocol.ExecuteResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if got.Ran {
		t.Fatal("Ran = true, want false (manual class is printed, not executed)")
	}
}

func TestServerWorktreePrune(t *testing.T) {
	fe := &fakeEngine{}
	fe.wt = &fakeWorktrees{pruneResult: &protocol.ExecuteResult{Ran: true, Argv: []string{"worktree", "prune"}}}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/worktree/prune"})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var got protocol.ExecuteResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if len(got.Argv) != 2 || got.Argv[0] != "worktree" || got.Argv[1] != "prune" {
		t.Fatalf("Argv = %v, want [worktree prune]", got.Argv)
	}
}

func TestServerInitialize(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/initialize", Params: json.RawMessage(`{"clientName":"test","protocolVersion":"1"}`)})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var got initializeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if got.ServerVersion != "test-version" {
		t.Fatalf("ServerVersion = %q, want %q", got.ServerVersion, "test-version")
	}
	if !got.Capabilities.Watch || !got.Capabilities.Probe || !got.Capabilities.Graph {
		t.Fatalf("Capabilities = %+v, want all true", got.Capabilities)
	}
}

// TestServerSubscribeNotifications is the P1-4 acceptance-criteria round
// trip: initialize/subscribe ack, then landfirst/changed notifications (no
// id) for every ChangeEvent the engine's Watch channel yields, for the life
// of the connection.
func TestServerSubscribeNotifications(t *testing.T) {
	fe := &fakeEngine{watchCh: make(chan protocol.ChangeEvent, 2)}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/subscribe"})
	ack := decodeResponse(t, h.nextFrame(2*time.Second))
	if ack.Error != nil {
		t.Fatalf("unexpected error acking subscribe: %+v", ack.Error)
	}
	if string(ack.ID) != "1" {
		t.Fatalf("ack id = %s, want 1", ack.ID)
	}

	fe.watchCh <- protocol.ChangeEvent{Revision: "r2", Stage: protocol.StageFast, Changed: []string{"branch:x"}}
	frame := h.nextFrame(2 * time.Second)
	if hasIDKey(t, frame) {
		t.Fatalf("landfirst/changed notification carries an id key: %s", frame)
	}
	var notif struct {
		Method string               `json:"method"`
		Params protocol.ChangeEvent `json:"params"`
	}
	if err := json.Unmarshal(frame, &notif); err != nil {
		t.Fatalf("decoding notification: %v\n%s", err, frame)
	}
	if notif.Method != "landfirst/changed" {
		t.Fatalf("Method = %q, want landfirst/changed", notif.Method)
	}
	if notif.Params.Revision != "r2" {
		t.Fatalf("Params.Revision = %q, want %q", notif.Params.Revision, "r2")
	}

	fe.watchCh <- protocol.ChangeEvent{Revision: "r3", Stage: protocol.StageFull}
	frame2 := h.nextFrame(2 * time.Second)
	var notif2 struct {
		Params protocol.ChangeEvent `json:"params"`
	}
	if err := json.Unmarshal(frame2, &notif2); err != nil {
		t.Fatalf("decoding second notification: %v", err)
	}
	if notif2.Params.Revision != "r3" {
		t.Fatalf("second notification Revision = %q, want %q", notif2.Params.Revision, "r3")
	}
}

func TestServerShutdownStopsTheLoop(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(9), Method: "landfirst/shutdown"})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if err := h.wait(2 * time.Second); err != nil {
		t.Fatalf("Run returned %v after shutdown, want nil", err)
	}
}

func TestServerCleanEOFStopsTheLoop(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	h.closeIn()
	if err := h.wait(2 * time.Second); err != nil {
		t.Fatalf("Run returned %v on a clean EOF with no requests sent, want nil", err)
	}
}

// TestServerSubscribeThenShutdownReturnsPromptly pins down a real deadlock
// caught by an end-to-end smoke test against the built binary (unit tests
// alone missed it because the old fakeEngine.Watch ignored ctx entirely):
// Run's own cancel() must fire before its WaitGroup wait blocks, or the
// subscribe goroutine - parked in `range ch` until ctx is canceled, per
// engine.Watch's documented contract - and the shutdown path wait on each
// other forever. See Run's own comment on the defer order for the fix.
func TestServerSubscribeThenShutdownReturnsPromptly(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/subscribe"})
	ack := decodeResponse(t, h.nextFrame(2*time.Second))
	if ack.Error != nil {
		t.Fatalf("unexpected error acking subscribe: %+v", ack.Error)
	}

	h.send(rpcRequest{ID: reqID(2), Method: "landfirst/shutdown"})
	resp := decodeResponse(t, h.nextFrame(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if err := h.wait(2 * time.Second); err != nil {
		t.Fatalf("Run returned %v after shutdown with an active subscribe, want nil", err)
	}
}

// TestServerSubscribeThenEOFReturnsPromptly is the same deadlock's other
// trigger: a client that simply closes its input (no explicit shutdown)
// while a subscribe is active.
func TestServerSubscribeThenEOFReturnsPromptly(t *testing.T) {
	h := newServerHarness(t, &fakeEngine{})

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/subscribe"})
	ack := decodeResponse(t, h.nextFrame(2*time.Second))
	if ack.Error != nil {
		t.Fatalf("unexpected error acking subscribe: %+v", ack.Error)
	}

	h.closeIn()
	if err := h.wait(2 * time.Second); err != nil {
		t.Fatalf("Run returned %v after EOF with an active subscribe, want nil", err)
	}
}

// TestServerHandlesRequestsConcurrently exercises the design this package
// leans on directly from engine.go's own doc comment: a shared *engine
// serving concurrent callers is the scenario it is built for, so a slow
// Snapshot must not stall a concurrent Decide. Proven here by making the
// fake Snapshot block until released and confirming the unrelated Decide's
// response arrives first.
func TestServerHandlesRequestsConcurrently(t *testing.T) {
	fe := &fakeEngine{
		snapshotBlock:  make(chan struct{}),
		snapshotResult: &protocol.Snapshot{Revision: "slow"},
		decideTree:     &protocol.DecisionTree{UnitID: "branch:x", Revision: "r1"},
	}
	h := newServerHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "landfirst/snapshot", Params: json.RawMessage(`{"stage":"full"}`)})
	// Give the slow request's own goroutine a moment to actually start and
	// block inside fakeEngine.Snapshot before the fast one is sent.
	time.Sleep(50 * time.Millisecond)
	h.send(rpcRequest{ID: reqID(2), Method: "landfirst/decide", Params: json.RawMessage(`{"unitId":"branch:x"}`)})

	first := decodeResponse(t, h.nextFrame(2*time.Second))
	if string(first.ID) != "2" {
		t.Fatalf("first response back had id %s, want 2 (the fast request) - requests are not being dispatched concurrently", first.ID)
	}

	close(fe.snapshotBlock)
	second := decodeResponse(t, h.nextFrame(2*time.Second))
	if string(second.ID) != "1" {
		t.Fatalf("second response had id %s, want 1", second.ID)
	}
}
