package serve

// fakeEngine/fakeWorktrees mirror internal/tui/model_test.go's own fakes:
// implement engine.Engine/engine.WorktreeService directly (no git, no real
// repository) so this package's framing and JSON-RPC/MCP routing can be
// tested as what they actually are - independent of internal/engine, which
// already has its own real-git fixture tests for Snapshot/Decide/Execute
// correctness. Each test wires up only the fields it needs.

import (
	"context"

	"github.com/montjeffrey/landfirst/internal/engine"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

type fakeWorktrees struct {
	addReq    protocol.WorktreeAddRequest
	addResult *protocol.ExecuteResult
	addErr    error

	removeReq    protocol.WorktreeRemoveRequest
	removeResult *protocol.ExecuteResult
	removeErr    error

	pruneResult *protocol.ExecuteResult
	pruneErr    error
}

func (f *fakeWorktrees) Add(ctx context.Context, req protocol.WorktreeAddRequest) (*protocol.ExecuteResult, error) {
	f.addReq = req
	return f.addResult, f.addErr
}
func (f *fakeWorktrees) Remove(ctx context.Context, req protocol.WorktreeRemoveRequest) (*protocol.ExecuteResult, error) {
	f.removeReq = req
	return f.removeResult, f.removeErr
}
func (f *fakeWorktrees) Prune(ctx context.Context) (*protocol.ExecuteResult, error) {
	return f.pruneResult, f.pruneErr
}

type fakeEngine struct {
	wt *fakeWorktrees

	snapshotOpts   engine.SnapshotOptions
	snapshotResult *protocol.Snapshot
	snapshotErr    error
	snapshotBlock  chan struct{} // if non-nil, Snapshot waits for a receive before returning - lets a test prove two requests are in flight at once

	graphOpts   protocol.GraphOptions
	graphResult *protocol.Graph
	graphErr    error

	decideUnitID string
	decideTree   *protocol.DecisionTree
	decideErr    error

	executeReq    protocol.ExecuteRequest
	executeResult *protocol.ExecuteResult
	executeErr    error

	watchCh  chan protocol.ChangeEvent
	watchErr error

	closed bool
}

func (f *fakeEngine) Snapshot(ctx context.Context, o engine.SnapshotOptions) (*protocol.Snapshot, error) {
	f.snapshotOpts = o
	if f.snapshotBlock != nil {
		<-f.snapshotBlock
	}
	return f.snapshotResult, f.snapshotErr
}
func (f *fakeEngine) Graph(ctx context.Context, o protocol.GraphOptions) (*protocol.Graph, error) {
	f.graphOpts = o
	return f.graphResult, f.graphErr
}
func (f *fakeEngine) Decide(ctx context.Context, unitID string) (*protocol.DecisionTree, error) {
	f.decideUnitID = unitID
	return f.decideTree, f.decideErr
}
func (f *fakeEngine) Execute(ctx context.Context, req protocol.ExecuteRequest) (*protocol.ExecuteResult, error) {
	f.executeReq = req
	return f.executeResult, f.executeErr
}

// Watch mirrors the real engine's documented contract (internal/engine/watch.go):
// canceling ctx closes the returned channel. A test that never sends on
// watchCh and never checks for its closing does not need this; a test of
// shutdown/cancellation behavior while a subscribe is active does.
func (f *fakeEngine) Watch(ctx context.Context) (<-chan protocol.ChangeEvent, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	if f.watchCh == nil {
		f.watchCh = make(chan protocol.ChangeEvent)
	}
	go func() {
		<-ctx.Done()
		close(f.watchCh)
	}()
	return f.watchCh, nil
}
func (f *fakeEngine) WatchFallback() bool { return false }
func (f *fakeEngine) Worktrees() engine.WorktreeService {
	if f.wt == nil {
		f.wt = &fakeWorktrees{}
	}
	return f.wt
}
func (f *fakeEngine) Close() error { f.closed = true; return nil }
