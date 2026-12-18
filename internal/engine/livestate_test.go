package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/montjeffrey/landfirst/internal/protocol"
)

// divergedForMerge builds feat/diverge, genuinely diverged from its upstream,
// with main checked out in the repo root: merge-into-base is offered and not
// blocked.
func divergedForMerge(t *testing.T) *efixture {
	t.Helper()
	f := newEfixture(t)
	f.run("checkout", "-q", "-b", "feat/diverge")
	f.commit("d.txt", "local", "local side")
	f.run("push", "-q", "-u", "origin", "feat/diverge")
	f.run("commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "another local commit")
	f.run("checkout", "-q", "main")
	clone := filepath.Join(filepath.Dir(f.dir), "clone-live")
	remote := filepath.Join(filepath.Dir(f.dir), "remote.git")
	f.git(filepath.Dir(f.dir), "clone", "-q", remote, clone)
	f.git(clone, "checkout", "-q", "feat/diverge")
	f.git(clone, "-c", "user.email=t@example.invalid", "-c", "user.name=Test", "commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "someone else's commit")
	f.git(clone, "push", "-q", "origin", "feat/diverge")
	f.run("fetch", "-q", "origin")
	return f
}

// mergeIntoBase returns the merge-into-base leaf, unblocked, with the request
// that would run it.
func mergeIntoBase(t *testing.T, eng Engine) (*protocol.Action, protocol.ExecuteRequest) {
	t.Helper()
	tree, err := eng.Decide(context.Background(), "branch:feat/diverge")
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	var a *protocol.Action
	walkActions(tree.Root, func(x *protocol.Action) {
		if x.Kind == "merge-into-base" {
			a = x
		}
	})
	if a == nil {
		t.Fatal("merge-into-base leaf not found")
	}
	if len(a.Blocked) > 0 {
		t.Fatalf("test setup: merge-into-base is blocked: %v", a.Blocked)
	}
	return a, protocol.ExecuteRequest{ActionID: a.ID, Revision: tree.Revision, Confirmation: confirmationOf(a.Argv)}
}

// Execute's preconditions were read from a cached snapshot. A main worktree that
// gained changes, started a rebase or switched branch since then must not be
// merged into: the merge would run over the work, or land on the wrong branch.
func TestExecuteRechecksTheWorktreeBeforeRunning(t *testing.T) {
	cases := []struct {
		name   string
		change func(f *efixture)
	}{
		{"uncommitted change", func(f *efixture) {
			if err := os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("edited\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"rebase in progress", func(f *efixture) {
			if err := os.Mkdir(filepath.Join(f.dir, ".git", "rebase-merge"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"other branch checked out", func(f *efixture) {
			f.run("checkout", "-q", "-b", "operator/errand")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := divergedForMerge(t)
			eng, err := Open(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			_, req := mergeIntoBase(t, eng)
			before := f.tip("main")

			c.change(f)

			_, err = eng.Execute(context.Background(), req)
			if !errors.Is(err, ErrStaleRevision) {
				t.Fatalf("Execute = %v, want ErrStaleRevision", err)
			}
			if got := f.tip("main"); got != before {
				t.Fatalf("main moved from %s to %s: the merge ran", before, got)
			}
		})
	}
}

// A merge was confirmed for one commit of the branch; if the branch moved since
// the snapshot, merging whatever it points at now is not what was confirmed.
func TestMergeRefusesWhenTheBranchMovedSinceTheSnapshot(t *testing.T) {
	f := divergedForMerge(t)
	eng, err := Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, req := mergeIntoBase(t, eng)
	before := f.tip("main")

	moved := filepath.Join(filepath.Dir(f.dir), "wt-mover")
	f.run("worktree", "add", "-q", moved, "feat/diverge")
	f.git(moved, "commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "landed after the snapshot")

	_, err = eng.Execute(context.Background(), req)
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("Execute = %v, want ErrBranchMoved", err)
	}
	if got := f.tip("main"); got != before {
		t.Fatalf("main moved from %s to %s: the merge ran", before, got)
	}
}

// Remove decided "clean and idle" on the cached snapshot. A rebase started in
// the worktree since then, or a switch to another branch, must not be deleted
// with it - `git worktree remove` itself does not refuse a clean rebase stop.
func TestWorktreeRemoveRechecksTheWorktreeBeforeDeleting(t *testing.T) {
	cases := []struct {
		name   string
		change func(f *efixture, wt string)
	}{
		{"rebase in progress", func(f *efixture, wt string) {
			gitDir := strings.TrimSpace(f.git(wt, "rev-parse", "--git-dir"))
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(wt, gitDir)
			}
			if err := os.Mkdir(filepath.Join(gitDir, "rebase-merge"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"other branch checked out", func(f *efixture, wt string) {
			f.git(wt, "checkout", "-q", "-b", "feat/elsewhere")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newEfixture(t)
			wt := filepath.Join(filepath.Dir(f.dir), "wt-live")
			f.run("worktree", "add", "-q", "-b", "feat/live", wt)

			eng, err := Open(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			ctx := context.Background()
			snap, err := eng.Snapshot(ctx, SnapshotOptions{Stage: protocol.StageFast})
			if err != nil {
				t.Fatal(err)
			}
			id := findWorktreeID(t, snap, wt)

			c.change(f, wt)

			_, err = eng.Worktrees().Remove(ctx, protocol.WorktreeRemoveRequest{WorktreeID: id, Revision: snap.Revision})
			if !errors.Is(err, ErrStaleRevision) {
				t.Fatalf("Remove = %v, want ErrStaleRevision", err)
			}
			if _, statErr := os.Stat(wt); statErr != nil {
				t.Fatalf("the worktree was deleted: %v", statErr)
			}
		})
	}
}

// Started from origin/main, `worktree add -b` used to make the new branch track
// origin/main: a later bare `git push` from it targets the base branch.
func TestWorktreeAddNewBranchTracksNothingUnlessAsked(t *testing.T) {
	f := newEfixture(t)
	eng, err := Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	ctx := context.Background()
	snap, err := eng.Snapshot(ctx, SnapshotOptions{Stage: protocol.StageFast})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(snap.Repo.BaseRef, "refs/remotes/") && !strings.HasPrefix(snap.Repo.BaseRef, "origin/") {
		t.Fatalf("test setup: BaseRef = %q, want the remote-tracking base", snap.Repo.BaseRef)
	}
	result, err := eng.Worktrees().Add(ctx, protocol.WorktreeAddRequest{Branch: "feat/fresh", NewBranch: true, Revision: snap.Revision})
	if err != nil || !result.Ran || result.ExitCode != 0 {
		t.Fatalf("Add = %+v, %v", result, err)
	}
	if got := f.tryGit(f.dir, "config", "--get", "branch.feat/fresh.merge"); got != "" {
		t.Fatalf("feat/fresh tracks %q; a new branch must track nothing until it is published", got)
	}
}

// Concurrent writes checked against one revision: exactly one may run, the
// rest must see the revision it left behind and refuse, and no half-made
// branch may be left over from the ones that refused.
func TestWorktreeWritesAreSerialized(t *testing.T) {
	f := newEfixture(t)
	eng, err := Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	ctx := context.Background()
	snap, err := eng.Snapshot(ctx, SnapshotOptions{Stage: protocol.StageFast})
	if err != nil {
		t.Fatal(err)
	}

	const n = 3
	var wg sync.WaitGroup
	results := make([]*protocol.ExecuteResult, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = eng.Worktrees().Add(ctx, protocol.WorktreeAddRequest{
				Branch: "feat/race-" + string(rune('a'+i)), NewBranch: true, Revision: snap.Revision,
			})
		}(i)
	}
	wg.Wait()

	ran := 0
	for i := 0; i < n; i++ {
		switch {
		case errs[i] == nil && results[i].Ran && results[i].ExitCode == 0:
			ran++
		case errors.Is(errs[i], ErrStaleRevision):
		default:
			t.Fatalf("Add %d = %+v, %v; want success or ErrStaleRevision", i, results[i], errs[i])
		}
	}
	if ran != 1 {
		t.Fatalf("%d adds ran against one revision, want exactly 1", ran)
	}
	branches := strings.Fields(f.run("for-each-ref", "--format=%(refname:short)", "refs/heads/feat/race-*"))
	if len(branches) != 1 {
		t.Fatalf("branches left behind: %v, want exactly the one that ran", branches)
	}
}
