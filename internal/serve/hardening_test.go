package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/montjeffrey/landfirst/internal/engine"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// rawHarness runs a Server over pipes on any Engine, with a ctx the test
// cancels itself (Ctrl-C), and keeps every frame's raw bytes.
type rawHarness struct {
	t      *testing.T
	inW    *io.PipeWriter
	frames chan []byte
	done   chan error
	cancel context.CancelFunc
}

func newRawHarness(t *testing.T, eng engine.Engine) *rawHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(func() { inW.Close() })
	h := &rawHarness{t: t, inW: inW, frames: make(chan []byte, 16), done: make(chan error, 1), cancel: cancel}
	go func() {
		err := NewServer(eng, "test").Run(ctx, inR, outW)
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

func (h *rawHarness) sendRaw(body string) {
	h.t.Helper()
	if err := writeFrame(h.inW, []byte(body)); err != nil {
		h.t.Fatalf("writeFrame: %v", err)
	}
}

func (h *rawHarness) next() []byte {
	h.t.Helper()
	select {
	case f, ok := <-h.frames:
		if !ok {
			h.t.Fatal("stream closed before a frame arrived")
		}
		return f
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for a frame")
		return nil
	}
}

func (h *rawHarness) returned(within time.Duration) bool {
	select {
	case <-h.done:
		return true
	case <-time.After(within):
		return false
	}
}

// slowExecute is an Engine whose Execute runs until released, then reports
// what its context looked like at the end - what git would have seen.
type slowExecute struct {
	fakeEngine
	started  chan struct{}
	release  chan struct{}
	ctxErr   chan error
	deadline chan time.Duration
}

func newSlowExecute() *slowExecute {
	return &slowExecute{started: make(chan struct{}), release: make(chan struct{}),
		ctxErr: make(chan error, 1), deadline: make(chan time.Duration, 1)}
}

func (s *slowExecute) Execute(ctx context.Context, req protocol.ExecuteRequest) (*protocol.ExecuteResult, error) {
	close(s.started)
	<-s.release
	s.ctxErr <- ctx.Err()
	d, ok := ctx.Deadline()
	if !ok {
		s.deadline <- 0
	} else {
		s.deadline <- time.Until(d)
	}
	return &protocol.ExecuteResult{Ran: true, Argv: []string{"push"}}, nil
}

// A push or merge must not be killed halfway because the client shut down or
// went away, or the user pressed Ctrl-C: git killed mid-hook leaves files
// staged with no MERGE_HEAD. Run waits for it, and it runs with the TUI's
// five-minute deadline rather than git's 30-second default.
func TestServerWritesOutliveTheConnection(t *testing.T) {
	cases := []struct {
		name string
		stop func(h *rawHarness)
	}{
		{"shutdown", func(h *rawHarness) {
			h.sendRaw(`{"jsonrpc":"2.0","id":2,"method":"landfirst/shutdown"}`)
			if resp := decodeResponse(h.t, h.next()); string(resp.ID) != "2" {
				h.t.Fatalf("expected the shutdown reply first, got %+v", resp)
			}
		}},
		{"ctrl-c", func(h *rawHarness) { h.cancel() }},
		{"stdin closed", func(h *rawHarness) { h.inW.Close() }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			eng := newSlowExecute()
			h := newRawHarness(t, eng)
			h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/execute","params":{"actionId":"branch:x/push","revision":"r","confirmation":"c"}}`)
			<-eng.started

			c.stop(h)
			if h.returned(200 * time.Millisecond) {
				t.Fatal("Run returned while the execute was still running")
			}
			close(eng.release)
			if err := <-eng.ctxErr; err != nil {
				t.Fatalf("the execute's context was %v; it must not be canceled by the client going away", err)
			}
			if d := <-eng.deadline; d < 4*time.Minute || d > writeTimeout {
				t.Fatalf("execute deadline %v from now, want about %v", d, writeTimeout)
			}
			if !h.returned(5 * time.Second) {
				t.Fatal("Run did not return after the execute finished")
			}
		})
	}
}

// Ctrl-C must stop the server even when nothing is in flight and stdin stays
// open: the read of stdin itself cannot be interrupted.
func TestServerCtrlCStopsWhileReadIsBlocked(t *testing.T) {
	h := newRawHarness(t, &fakeEngine{})
	// One reply first, so the loop is past its start and blocked reading.
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/initialize"}`)
	h.next()
	h.cancel()
	if !h.returned(2 * time.Second) {
		t.Fatal("Run did not return on ctx cancel while blocked reading")
	}
}

func TestReadFrameRefusesOversizedFrames(t *testing.T) {
	cases := map[string]string{
		"length overflows int": "Content-Length: 9223372036854775807\r\n\r\n",
		"length over the cap":  "Content-Length: 2097152\r\n\r\n",
		"header line too long": "X-Pad: " + strings.Repeat("a", 10000) + "\r\nContent-Length: 2\r\n\r\n{}",
		"too many headers":     strings.Repeat("X: y\r\n", 40) + "Content-Length: 2\r\n\r\n{}",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := readFrame(bufio.NewReader(strings.NewReader(in))); err == nil {
				t.Fatal("readFrame accepted it")
			}
		})
	}
}

type panickingSnapshot struct{ fakeEngine }

func (p *panickingSnapshot) Snapshot(context.Context, engine.SnapshotOptions) (*protocol.Snapshot, error) {
	panic("boom")
}

// One request's bug answers that request with an internal error; the
// connection and the requests after it carry on.
func TestServerPanicIsAnsweredNotFatal(t *testing.T) {
	h := newRawHarness(t, &panickingSnapshot{})
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/snapshot"}`)
	resp := decodeResponse(t, h.next())
	if resp.Error == nil || resp.Error.Code != codeInternalError || string(resp.ID) != "1" {
		t.Fatalf("got %+v, want an internal error for id 1", resp)
	}
	h.sendRaw(`{"jsonrpc":"2.0","id":2,"method":"landfirst/initialize"}`)
	if resp := decodeResponse(t, h.next()); resp.Error != nil || string(resp.ID) != "2" {
		t.Fatalf("got %+v after the panic, want a normal reply", resp)
	}
}

// A branch name is whatever anyone pushed. Its bidi override and C1 control
// characters must cross the wire as \u escapes, never raw, and decode back to
// the same string.
func TestServerEscapesUnsafeCharacters(t *testing.T) {
	const evil = "feat/\u202egnp.exe\u0085\u007f"
	h := newRawHarness(t, &fakeEngine{snapshotResult: &protocol.Snapshot{Units: []protocol.Unit{{ID: "branch:" + evil, Branch: evil}}}})
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/snapshot"}`)
	frame := h.next()
	for _, raw := range []string{"\u202e", "\u0085", "\u007f"} {
		if bytes.Contains(frame, []byte(raw)) {
			t.Fatalf("raw %q on the wire: %s", raw, frame)
		}
	}
	var snap protocol.Snapshot
	if err := json.Unmarshal(decodeResponse(t, frame).Result, &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Units) != 1 || snap.Units[0].Branch != evil {
		t.Fatalf("decoded %+v, want the branch name unchanged", snap.Units)
	}
}

// A misspelled field must not silently become a zero value in a request that
// changes the repository.
func TestServerRefusesUnknownParams(t *testing.T) {
	fe := &fakeEngine{executeResult: &protocol.ExecuteResult{}}
	h := newRawHarness(t, fe)
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/execute","params":{"actionId":"branch:x/push","revison":"r"}}`)
	resp := decodeResponse(t, h.next())
	if resp.Error == nil || resp.Error.Code != codeInvalidParams {
		t.Fatalf("got %+v, want invalid params", resp)
	}
	if fe.executeReq.ActionID != "" {
		t.Fatal("Execute was called")
	}
}

func TestServerRefusesASecondSubscribe(t *testing.T) {
	h := newRawHarness(t, &fakeEngine{})
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"landfirst/subscribe"}`)
	if resp := decodeResponse(t, h.next()); resp.Error != nil {
		t.Fatalf("first subscribe: %+v", resp)
	}
	h.sendRaw(`{"jsonrpc":"2.0","id":2,"method":"landfirst/subscribe"}`)
	if resp := decodeResponse(t, h.next()); resp.Error == nil || resp.Error.Code != codeInvalidRequest {
		t.Fatalf("second subscribe: %+v, want invalid request", resp)
	}
}

func TestServerInvalidRequests(t *testing.T) {
	h := newRawHarness(t, &fakeEngine{})
	h.sendRaw(`[{"jsonrpc":"2.0","id":1,"method":"landfirst/initialize"}]`)
	if resp := decodeResponse(t, h.next()); resp.Error == nil || resp.Error.Code != codeInvalidRequest {
		t.Fatalf("batch: %+v, want invalid request", resp)
	}
	h.sendRaw(`{"jsonrpc":"1.0","id":3,"method":"landfirst/initialize"}`)
	if resp := decodeResponse(t, h.next()); resp.Error == nil || resp.Error.Code != codeInvalidRequest || string(resp.ID) != "3" {
		t.Fatalf("wrong version: %+v, want invalid request for id 3", resp)
	}
}

func TestServerShutdownNotificationStops(t *testing.T) {
	h := newRawHarness(t, &fakeEngine{})
	h.sendRaw(`{"jsonrpc":"2.0","method":"landfirst/shutdown"}`)
	if !h.returned(2 * time.Second) {
		t.Fatal("Run kept going after a shutdown notification")
	}
}

// The spec: a server that does not support the requested version answers with
// one it does, and the client decides.
func TestMCPInitializeAnswersOnlySupportedVersions(t *testing.T) {
	for requested, want := range map[string]string{
		"2099-01-01": mcpProtocolVersion,
		"2025-03-26": "2025-03-26",
	} {
		h := newMCPHarness(t, &fakeEngine{})
		h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + requested + `"}}`)
		var res mcpInitializeResult
		if err := json.Unmarshal(decodeMCPResponse(t, h.nextLine(5*time.Second)).Result, &res); err != nil {
			t.Fatal(err)
		}
		if res.ProtocolVersion != want {
			t.Fatalf("requested %s, answered %s, want %s", requested, res.ProtocolVersion, want)
		}
	}
}

func TestMCPInvalidArgumentsAreInvalidParams(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"landfirst_decide","arguments":{}}}`)
	if resp := decodeMCPResponse(t, h.nextLine(5*time.Second)); resp.Error == nil || resp.Error.Code != codeInvalidParams {
		t.Fatalf("got %+v, want -32602", resp)
	}
}

// The tool's text is what a model reads: a bidi override in a branch name must
// reach it as the six characters \u202e, not as the character.
func TestMCPToolTextEscapesUnsafeCharacters(t *testing.T) {
	const evil = "feat/\u202egnp.exe"
	h := newMCPHarness(t, &fakeEngine{snapshotResult: &protocol.Snapshot{Units: []protocol.Unit{{Branch: evil}}}})
	h.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"landfirst_snapshot","arguments":{}}}`)
	line := h.nextLine(5 * time.Second)
	if bytes.Contains(line, []byte("\u202e")) {
		t.Fatalf("raw RLO on the wire: %s", line)
	}
	var res mcpCallResult
	if err := json.Unmarshal(decodeMCPResponse(t, line).Result, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 1 || strings.Contains(res.Content[0].Text, "\u202e") || !strings.Contains(res.Content[0].Text, `\u202e`) {
		t.Fatalf("tool text %q, want the override escaped", res.Content)
	}
}

func TestMCPCtrlCStopsWhileReadIsBlocked(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewMCPServer(&fakeEngine{}, "test").Run(ctx, inR, outW) }()
	// One reply first, so the loop is past its start and blocked reading.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(outR).ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MCP Run did not return on ctx cancel while blocked reading")
	}
}

// queuedWrites is an Engine whose Execute blocks until release is closed and
// records how much of its deadline is left when it starts.
type queuedWrites struct {
	fakeEngine
	release chan struct{}
	left    chan time.Duration
}

func (q *queuedWrites) Execute(ctx context.Context, req protocol.ExecuteRequest) (*protocol.ExecuteResult, error) {
	d, _ := ctx.Deadline()
	q.left <- time.Until(d)
	<-q.release
	return &protocol.ExecuteResult{Ran: true}, nil
}

// Writes queued behind a hung one must not take the read slots: reads are
// still answered, a write past the queue is refused at once, and a write
// that waited still gets its whole deadline once it starts.
func TestServerQueuedWritesDoNotBlockReads(t *testing.T) {
	eng := &queuedWrites{release: make(chan struct{}), left: make(chan time.Duration, maxQueuedWrites+1)}
	h := newRawHarness(t, eng)
	execute := func(id int) {
		h.sendRaw(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"landfirst/execute","params":{"actionId":"branch:x/push","revision":"r","confirmation":"c"}}`, id))
	}
	for id := 1; id <= maxQueuedWrites+1; id++ {
		execute(id)
	}
	busy := decodeResponse(t, h.next())
	if string(busy.ID) != fmt.Sprint(maxQueuedWrites+1) || busy.Error == nil || busy.Error.Code != codeWritesBusy {
		t.Fatalf("want write %d refused with %d, got %+v", maxQueuedWrites+1, codeWritesBusy, busy)
	}

	h.sendRaw(`{"jsonrpc":"2.0","id":100,"method":"landfirst/snapshot","params":{}}`)
	if resp := decodeResponse(t, h.next()); string(resp.ID) != "100" || resp.Error != nil {
		t.Fatalf("snapshot behind queued writes: got %+v", resp)
	}

	time.Sleep(300 * time.Millisecond) // the queued writes wait this long
	close(eng.release)
	for i := 0; i < maxQueuedWrites; i++ {
		if left := <-eng.left; left < writeTimeout-200*time.Millisecond {
			t.Fatalf("a queued write started with %v of its %v left", left, writeTimeout)
		}
	}
	for i := 0; i < maxQueuedWrites; i++ {
		if resp := decodeResponse(t, h.next()); resp.Error != nil {
			t.Fatalf("queued write failed: %+v", resp)
		}
	}
}
