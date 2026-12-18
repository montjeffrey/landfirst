package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/montjeffrey/landfirst/internal/protocol"
)

// mcpHarness drives an MCPServer over an in-memory pipe pair, one
// newline-delimited JSON message at a time - mirroring serverHarness but
// for mcp.go's own framing.
type mcpHarness struct {
	t     *testing.T
	inW   *io.PipeWriter
	lines chan []byte
	done  chan error
}

func newMCPHarness(t *testing.T, fe *fakeEngine) *mcpHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &mcpHarness{t: t, inW: inW, lines: make(chan []byte, 16), done: make(chan error, 1)}

	srv := NewMCPServer(fe, "test-version")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() {
		err := srv.Run(ctx, inR, outW)
		outW.Close()
		h.done <- err
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...) // Scan reuses its buffer; copy before handing it off
			h.lines <- line
		}
		close(h.lines)
	}()
	return h
}

func (h *mcpHarness) send(req rpcRequest) {
	h.t.Helper()
	req.JSONRPC = jsonrpcVersion
	b, err := json.Marshal(req)
	if err != nil {
		h.t.Fatalf("marshaling request: %v", err)
	}
	if _, err := h.inW.Write(append(b, '\n')); err != nil {
		h.t.Fatalf("writing request line: %v", err)
	}
}

func (h *mcpHarness) sendRaw(line string) {
	h.t.Helper()
	if _, err := h.inW.Write([]byte(line + "\n")); err != nil {
		h.t.Fatalf("writing raw line: %v", err)
	}
}

func (h *mcpHarness) closeIn() { h.inW.Close() }

func (h *mcpHarness) nextLine(timeout time.Duration) []byte {
	h.t.Helper()
	select {
	case l, ok := <-h.lines:
		if !ok {
			h.t.Fatal("output stream closed before a line arrived")
		}
		return l
	case <-time.After(timeout):
		h.t.Fatal("timed out waiting for a line")
		return nil
	}
}

// expectNoLine asserts nothing arrives within a short window - used to
// prove a notification (no id) gets no reply at all, not just "not yet".
func (h *mcpHarness) expectNoLine(within time.Duration) {
	h.t.Helper()
	select {
	case l, ok := <-h.lines:
		if ok {
			h.t.Fatalf("expected no output, got: %s", l)
		}
	case <-time.After(within):
		// correct: nothing arrived
	}
}

func (h *mcpHarness) wait(timeout time.Duration) error {
	h.t.Helper()
	select {
	case err := <-h.done:
		return err
	case <-time.After(timeout):
		h.t.Fatal("MCPServer.Run did not return in time")
		return nil
	}
}

func decodeMCPResponse(t *testing.T, line []byte) wireResponse {
	t.Helper()
	var resp wireResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("decoding response line: %v\n%s", err, line)
	}
	return resp
}

func TestMCPInitialize(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "initialize", Params: json.RawMessage(`{"protocolVersion":"2025-06-18"}`)})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var got mcpInitializeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if got.ServerInfo.Name != "landfirst" {
		t.Fatalf("ServerInfo.Name = %q, want landfirst", got.ServerInfo.Name)
	}
	if got.ServerInfo.Version != "test-version" {
		t.Fatalf("ServerInfo.Version = %q, want test-version", got.ServerInfo.Version)
	}
	if got.ProtocolVersion != "2025-06-18" {
		t.Fatalf("ProtocolVersion = %q, want the echoed client version", got.ProtocolVersion)
	}
	if _, ok := got.Capabilities["tools"]; !ok {
		t.Fatalf("Capabilities = %+v, want a tools entry", got.Capabilities)
	}
}

func TestMCPInitializeFallsBackToDefaultVersionWhenOmitted(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "initialize"})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	var got mcpInitializeResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if got.ProtocolVersion != mcpProtocolVersion {
		t.Fatalf("ProtocolVersion = %q, want fallback %q", got.ProtocolVersion, mcpProtocolVersion)
	}
}

// TestMCPToolsListIsReadOnly is the plan's own §2.6 MCP-mapping and §5
// risk-notes requirement, checked directly: exactly the three named tools,
// and specifically no execute/worktree tool that could mutate the repo.
func TestMCPToolsListIsReadOnly(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "tools/list"})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var got mcpToolsListResult
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	want := map[string]bool{"landfirst_snapshot": false, "landfirst_decide": false, "landfirst_graph": false}
	if len(got.Tools) != len(want) {
		t.Fatalf("got %d tools, want %d: %+v", len(got.Tools), len(want), got.Tools)
	}
	for _, tool := range got.Tools {
		if _, ok := want[tool.Name]; !ok {
			t.Fatalf("unexpected tool %q exposed over MCP - only read-only snapshot/decide/graph may be", tool.Name)
		}
		want[tool.Name] = true
		if tool.InputSchema == nil {
			t.Fatalf("tool %q has no inputSchema", tool.Name)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("expected tool %q missing from tools/list", name)
		}
	}
}

func TestMCPToolsCallSnapshot(t *testing.T) {
	want := &protocol.Snapshot{Revision: "rev-9", Repo: protocol.RepoInfo{Name: "landfirst"}}
	fe := &fakeEngine{snapshotResult: want}
	h := newMCPHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "tools/call", Params: json.RawMessage(`{"name":"landfirst_snapshot","arguments":{"stage":"fast"}}`)})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var result mcpCallResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if result.IsError {
		t.Fatalf("IsError = true, want false: %+v", result.Content)
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("Content = %+v, want one text block", result.Content)
	}
	var snap protocol.Snapshot
	if err := json.Unmarshal([]byte(result.Content[0].Text), &snap); err != nil {
		t.Fatalf("tool content is not the JSON-encoded Snapshot: %v\n%s", err, result.Content[0].Text)
	}
	if snap.Revision != want.Revision {
		t.Fatalf("Revision = %q, want %q", snap.Revision, want.Revision)
	}
	if fe.snapshotOpts.Stage != protocol.StageFast {
		t.Fatalf("engine saw Stage = %q, want %q", fe.snapshotOpts.Stage, protocol.StageFast)
	}
}

func TestMCPToolsCallUnknownToolIsProtocolError(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "tools/call", Params: json.RawMessage(`{"name":"landfirst_execute","arguments":{}}`)})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error == nil {
		t.Fatal("expected a JSON-RPC error for an unknown/unexposed tool name, got a result")
	}
	if resp.Error.Code != codeInvalidParams {
		t.Fatalf("error code = %d, want %d", resp.Error.Code, codeInvalidParams)
	}
}

// TestMCPToolsCallEngineErrorIsReportedInResult is the MCP convention this
// package follows deliberately (mcp.go's own doc on handleToolsCall): a
// tool that ran but failed reports isError:true inside a normal result, not
// a JSON-RPC-level error, so the calling model sees the failure text.
func TestMCPToolsCallEngineErrorIsReportedInResult(t *testing.T) {
	fe := &fakeEngine{decideErr: errors.New("engine: no unit \"branch:ghost\" in snapshot revision r1")}
	h := newMCPHarness(t, fe)
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "tools/call", Params: json.RawMessage(`{"name":"landfirst_decide","arguments":{"unitId":"branch:ghost"}}`)})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("expected a successful envelope with isError:true, got a JSON-RPC error: %+v", resp.Error)
	}
	var result mcpCallResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("decoding result: %v", err)
	}
	if !result.IsError {
		t.Fatal("IsError = false, want true")
	}
	if len(result.Content) != 1 || result.Content[0].Text == "" {
		t.Fatalf("Content = %+v, want the engine error text", result.Content)
	}
}

func TestMCPNotificationGetsNoResponse(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.sendRaw(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	h.expectNoLine(300 * time.Millisecond)

	// The connection must still be alive and processing afterward.
	h.send(rpcRequest{ID: reqID(1), Method: "tools/list"})
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error != nil {
		t.Fatalf("unexpected error after a notification: %+v", resp.Error)
	}
}

func TestMCPParseErrorOnMalformedJSON(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.sendRaw(`{not valid json`)
	resp := decodeMCPResponse(t, h.nextLine(2*time.Second))
	if resp.Error == nil || resp.Error.Code != codeParseError {
		t.Fatalf("error = %+v, want code %d", resp.Error, codeParseError)
	}
	if string(resp.ID) != "null" {
		t.Fatalf("id = %s, want null", resp.ID)
	}
}

// TestMCPFramingIsNewlineDelimitedNotContentLength is the framing
// distinction mcp.go's own doc calls out: this is not server.go's
// Content-Length framing - each message is exactly one line.
func TestMCPFramingIsNewlineDelimitedNotContentLength(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	defer h.closeIn()

	h.send(rpcRequest{ID: reqID(1), Method: "tools/list"})
	line := h.nextLine(2 * time.Second)
	if len(line) == 0 {
		t.Fatal("empty line")
	}
	for _, b := range line {
		if b == '\n' {
			t.Fatalf("response line contains an embedded newline: %q", line)
		}
	}
	// A bare JSON value with no Content-Length header - if this parses as
	// JSON on its own, the framing is newline-delimited, not header-framed.
	var v map[string]json.RawMessage
	if err := json.Unmarshal(line, &v); err != nil {
		t.Fatalf("line is not a standalone JSON object: %v", err)
	}
}

func TestMCPCleanEOFStopsTheLoop(t *testing.T) {
	h := newMCPHarness(t, &fakeEngine{})
	h.closeIn()
	if err := h.wait(2 * time.Second); err != nil {
		t.Fatalf("Run returned %v on clean EOF, want nil", err)
	}
}
