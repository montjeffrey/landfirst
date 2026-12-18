package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/montjeffrey/landfirst/internal/engine"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// dispatcher turns a method's raw JSON params into an Engine call and back
// into a wire result - one method per RPC method that is a plain read or
// write against the Engine. landfirst/initialize, /subscribe and /shutdown
// are not here: they touch server-loop state (capabilities, the
// notification stream, telling Run to stop) rather than the Engine, so
// server.go handles those three directly. mcp.go calls snapshot/decide/graph
// straight off the same dispatcher - both surfaces want the identical
// "decode, call Engine, return" for those three, so it is shared rather
// than copied.
type dispatcher struct {
	eng engine.Engine
}

// invalidParamsError marks a params problem (missing required field, wrong
// JSON shape, an out-of-range value) as distinct from every other error a
// dispatch method can return - toRPCError (server.go) maps it to -32602
// instead of -32603, and mcp.go's tools/call handler maps it the same way.
type invalidParamsError struct{ msg string }

func (e *invalidParamsError) Error() string { return e.msg }

// unmarshalParams decodes raw into v, treating an absent/empty params
// member as "leave v at its zero value" (every params struct below has a
// zero value that is a valid "nothing specified") rather than an error -
// json.Unmarshal itself would reject a zero-length input.
//
// Unknown fields and trailing data are refused: these params drive commands
// that change the repository, and a misspelled field ("revison") silently
// left at its zero value is a request that means something other than what
// the client sent.
func unmarshalParams(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &invalidParamsError{err.Error()}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return &invalidParamsError{"params: unexpected data after the object"}
	}
	return nil
}

type snapshotParams struct {
	Stage    protocol.Stage `json:"stage"`
	MaxPairs int            `json:"maxPairs,omitempty"`
}

// snapshot defaults an omitted/empty stage to protocol.StageFull - the same
// default cmd/landfirst/main.go's own flags produce (-no-probe defaults to
// false), so a client that never mentions stage sees the same behavior the
// CLI's own default invocation gives a human.
func (d *dispatcher) snapshot(ctx context.Context, raw json.RawMessage) (any, error) {
	var p snapshotParams
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	switch p.Stage {
	case "":
		p.Stage = protocol.StageFull
	case protocol.StageFast, protocol.StageFull:
		// ok
	default:
		return nil, &invalidParamsError{fmt.Sprintf("stage must be %q or %q, got %q", protocol.StageFast, protocol.StageFull, p.Stage)}
	}
	if p.MaxPairs < 0 {
		return nil, &invalidParamsError{fmt.Sprintf("maxPairs must not be negative, got %d", p.MaxPairs)}
	}
	return d.eng.Snapshot(ctx, engine.SnapshotOptions{Stage: p.Stage, MaxPairs: p.MaxPairs})
}

// graph decodes straight into protocol.GraphOptions - its json tags
// (limit/branches/all) already match the plan's own params shape exactly,
// and engine.Graph already defaults a zero Limit/Branches (400/10), so
// there is nothing left for this method to add.
func (d *dispatcher) graph(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.GraphOptions
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	return d.eng.Graph(ctx, p)
}

type decideParams struct {
	UnitID string `json:"unitId"`
}

func (d *dispatcher) decide(ctx context.Context, raw json.RawMessage) (any, error) {
	var p decideParams
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	if p.UnitID == "" {
		return nil, &invalidParamsError{"unitId is required"}
	}
	return d.eng.Decide(ctx, p.UnitID)
}

func (d *dispatcher) execute(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ExecuteRequest
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	return d.eng.Execute(ctx, p)
}

func (d *dispatcher) worktreeAdd(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.WorktreeAddRequest
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	return d.eng.Worktrees().Add(ctx, p)
}

func (d *dispatcher) worktreeRemove(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.WorktreeRemoveRequest
	if err := unmarshalParams(raw, &p); err != nil {
		return nil, err
	}
	return d.eng.Worktrees().Remove(ctx, p)
}

// worktreePrune takes no parameters; any it is sent are refused like any other
// unknown field. Not in the plan's
// own method table (only worktree/add and worktree/remove are listed there)
// but WorktreeService exports it alongside Add/Remove and the task this
// package was built against asked for it explicitly - see server.go's
// method table comment.
func (d *dispatcher) worktreePrune(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := unmarshalParams(raw, &struct{}{}); err != nil {
		return nil, err
	}
	return d.eng.Worktrees().Prune(ctx)
}
