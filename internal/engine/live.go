package engine

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/montjeffrey/landfirst/internal/git"
	"github.com/montjeffrey/landfirst/internal/model"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// recheckWorktree re-reads a worktree from disk right before a command runs in
// it or removes it. The checks that allowed the command (it exists, it is
// clean, nothing is in progress, the expected branch is checked out) were made
// against the cached snapshot, which can be minutes old: a rebase started or a
// file edited since then would otherwise be run over or deleted with the
// worktree. A change is reported as a stale revision: the caller refreshes and
// looks again. Not being able to read the worktree is an error, never "clean".
func recheckWorktree(ctx context.Context, wt protocol.Worktree) error {
	if _, err := os.Stat(wt.Path); err != nil {
		return fmt.Errorf("%w: worktree %s is no longer there", ErrStaleRevision, wt.Path)
	}
	var readErr error
	try := func(dir string, args ...string) string {
		out, err := git.RunCtx(ctx, dir, nil, args...)
		if err != nil && readErr == nil {
			readErr = err
		}
		return out
	}
	dirty, op := model.ReadWorktreeState(try, wt.Path)
	head := strings.TrimSpace(try(wt.Path, "rev-parse", "--symbolic-full-name", "HEAD"))
	if readErr != nil {
		return fmt.Errorf("engine: cannot re-read worktree %s before running: %w", wt.Path, readErr)
	}

	live := wt
	live.Dirty = protocol.DirtyState{
		Staged: dirty.Staged, Unstaged: dirty.Unstaged,
		Untracked: dirty.Untracked, Conflicted: dirty.Conflicted,
	}
	live.Op = string(op)
	if blocked := blockedFor(live); len(blocked) > 0 {
		return fmt.Errorf("%w: worktree %s changed since it was shown: %s", ErrStaleRevision, wt.Path, strings.Join(blocked, "; "))
	}
	want := "HEAD" // what --symbolic-full-name prints for a detached HEAD
	if !wt.Detached && wt.Branch != "" {
		want = git.HeadRef(wt.Branch)
	}
	if head != want {
		return fmt.Errorf("%w: worktree %s has %s checked out now, not %s", ErrStaleRevision, wt.Path, head, want)
	}
	return nil
}

// worktreeAt finds the snapshot's worktree at path, the Cwd a worktree-based
// action carries.
func worktreeAt(snap *protocol.Snapshot, path string) *protocol.Worktree {
	for i := range snap.Worktrees {
		if snap.Worktrees[i].Path == path {
			return &snap.Worktrees[i]
		}
	}
	return nil
}
