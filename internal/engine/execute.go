package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/montjeffrey/landfirst/internal/git"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// Sentinel errors so a caller can distinguish why Execute refused to run,
// via errors.Is. The JSON-RPC code for staleness (-32010 in the protocol
// doc) is serve's problem, not this package's - serve does not exist yet;
// here these only need to be distinguishable at the Go level.
var (
	// ErrActionNotFound means no leaf in the action ID's owning unit's
	// current decision tree has this ID.
	ErrActionNotFound = errors.New("engine: no such action")
	// ErrStaleRevision means the caller's Revision does not match the
	// engine's current snapshot - something changed since they last looked.
	ErrStaleRevision = errors.New("engine: stale revision")
	// ErrConfirmationMismatch means Confirmation does not equal
	// sha256(argv joined by \x00) - the proof, per protocol.ExecuteRequest's
	// own doc, that the caller actually displayed the exact argv about to run.
	ErrConfirmationMismatch = errors.New("engine: confirmation does not match this action's argv")
	// ErrBlocked means the action's own preconditions currently fail.
	ErrBlocked = errors.New("engine: action is blocked")
	// ErrBranchMoved means a branch the action would push is no longer at the
	// commit the snapshot (and the user's confirmation) was about.
	ErrBranchMoved = errors.New("engine: the branch moved since it was shown; refresh and look again")
)

// Execute runs exactly one leaf action, after re-deriving and re-checking
// everything that makes it safe to run: that the action still exists, that
// the caller's revision is the engine's current one (not stale), that the
// caller's confirmation proves it displayed this exact argv, and - for
// anything but ClassManual - that none of the action's preconditions
// currently fail.
func (e *engine) Execute(ctx context.Context, req protocol.ExecuteRequest) (*protocol.ExecuteResult, error) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	unitID, ok := ownerUnit(req.ActionID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrActionNotFound, req.ActionID)
	}
	// Re-deriving via Decide rather than trusting a caller-supplied Action is
	// the whole point: the argv that runs is the argv this engine just built
	// from current state, never one the wire carried in.
	tree, err := e.Decide(ctx, unitID)
	if err != nil {
		return nil, err
	}
	action := findAction(tree.Root, req.ActionID)
	if action == nil {
		// An action that vanished because the repository changed since the
		// caller looked (a concurrent push already landed it) is a stale
		// view, the more useful answer: refresh and look again.
		if req.Revision != tree.Revision {
			return nil, fmt.Errorf("%w: %q is gone; have %q, current is %q", ErrStaleRevision, req.ActionID, req.Revision, tree.Revision)
		}
		return nil, fmt.Errorf("%w: %q", ErrActionNotFound, req.ActionID)
	}

	// Decide (above) guarantees e.snap is non-nil by the time it returns
	// successfully - it either found one already set or just set one itself.
	// Another goroutine could still have written a newer snapshot since, so
	// this re-reads rather than assumes "the snapshot Decide used" - and
	// takes one local copy so the rest of this call sees a single consistent
	// revision instead of re-touching (and re-racing on) e.snap below.
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	if snap == nil {
		// Unreachable today - Decide's guarantee above means this is never
		// nil here - but checked explicitly, with its own message, rather
		// than assumed: dereferencing snap.Revision in this branch (instead
		// of guarding it separately, as this used to) is exactly the
		// nil-pointer panic a future change to Decide could reintroduce.
		return nil, fmt.Errorf("%w: no snapshot available", ErrStaleRevision)
	}
	if req.Revision != snap.Revision {
		return nil, fmt.Errorf("%w: have %q, current is %q", ErrStaleRevision, req.Revision, snap.Revision)
	}
	if req.Confirmation != confirmationOf(action.Argv) {
		return nil, ErrConfirmationMismatch
	}

	if action.Class == protocol.ClassManual {
		// By design, not an error: rewrites history or discards work, so it
		// is printed for the operator to run themselves, never executed here.
		return &protocol.ExecuteResult{Ran: false, Argv: action.Argv, Cwd: action.Cwd, Revision: req.Revision}, nil
	}
	if len(action.Blocked) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrBlocked, strings.Join(action.Blocked, "; "))
	}

	// Blocked above was read from the cached snapshot. A leaf that runs in a
	// worktree (every one attachWorktree covers carries Preconditions) is only
	// safe while that worktree is still as the snapshot showed it.
	if len(action.Preconditions) > 0 {
		wt := worktreeAt(snap, action.Cwd)
		if wt == nil {
			// Fail closed: a guarded leaf whose worktree cannot be found
			// would otherwise run with no live check at all.
			return nil, fmt.Errorf("%w: worktree %s is no longer in the snapshot", ErrStaleRevision, action.Cwd)
		}
		if err := recheckWorktree(ctx, *wt); err != nil {
			return nil, err
		}
	}
	if err := checkPinnedTip(ctx, action, snap); err != nil {
		return nil, err
	}

	out, runErr := git.RunCtx(ctx, action.Cwd, nil, action.Argv...)
	result := &protocol.ExecuteResult{Ran: true, Argv: action.Argv, Cwd: action.Cwd, Stdout: out}
	if runErr != nil {
		result.ExitCode = git.ExitCode(runErr)
		var gerr *git.Error
		if errors.As(runErr, &gerr) {
			result.Stderr = gerr.Stderr
		}
	}
	// A failed run is still a real outcome (ExitCode/Stderr carry it) -
	// Execute's own error return is for "we could not attempt or account for
	// this", not "git declined".

	// Re-snapshot whether or not the command succeeded: even a rejected push
	// is a no-op, but a rebase/merge that started and then conflicted leaves
	// the worktree mid-operation - itself a state change (Verdict flips to
	// InProgress) the caller needs reflected. This is also what keeps
	// e.snap current for the next Execute's revision check, instead of
	// silently serving pre-action data.
	e.refreshInto(ctx, result)
	return result, nil
}

// refreshInto re-snapshots after an action that already ran and records the new
// revision on result. A failed refresh must not turn a push or delete that
// happened into an error return: the outcome is reported as it is and the
// refresh failure travels beside it.
//
// The refresh runs on its own context: the write's context may be the very
// thing that just expired. If it still fails, the cached snapshot no longer
// describes the repository, so it is dropped: the next Decide or write takes
// a fresh one, and a request carrying the pre-action revision is refused as
// stale instead of passing a check against the old cache.
func (e *engine) refreshInto(ctx context.Context, result *protocol.ExecuteResult) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	newSnap, err := e.Snapshot(rctx, SnapshotOptions{Stage: protocol.StageFull})
	if err == nil {
		result.Revision = newSnap.Revision
		return
	}
	result.RefreshError = err.Error()
	e.mu.Lock()
	if e.snap != nil {
		result.Revision = e.snap.Revision
	}
	e.snap = nil
	e.mu.Unlock()
}

// refreshTimeout bounds the snapshot taken after a write.
const refreshTimeout = 2 * time.Minute

// ownerUnit recovers the unit ID an action ID was minted from. Action IDs
// are always "<unitID>/<kind>" (protocol.Action's own doc), and a unit ID
// can itself contain "/" (a branch name can), so this splits on the last
// one, not the first.
func ownerUnit(actionID string) (string, bool) {
	i := strings.LastIndex(actionID, "/")
	if i < 0 {
		return "", false
	}
	return actionID[:i], true
}

// confirmationOf is the protocol doc's own spec for ExecuteRequest.Confirmation:
// sha256 of argv joined by NUL, hex-encoded.
func confirmationOf(argv []string) string {
	sum := sha256.Sum256([]byte(strings.Join(argv, "\x00")))
	return hex.EncodeToString(sum[:])
}

// pushedBranch matches the "refs/heads/<b>:refs/heads/<b>" refspec pushAction builds.
var pushedBranch = regexp.MustCompile(`^(refs/heads/.+):(refs/heads/.+)$`)

// checkPinnedTip re-reads a pushed or merged branch right before the command
// runs and refuses when it is no longer at the commit the snapshot showed - the
// one the user confirmed. The cached snapshot can be minutes old. (The refspec
// itself stays "branch:branch" rather than "<commit>:branch": git push -u only
// records an upstream when the source is a branch name. A merge names the
// branch as refs/heads/<b> for the same readability in its commit message.)
func checkPinnedTip(ctx context.Context, action *protocol.Action, snap *protocol.Snapshot) error {
	if len(action.Argv) == 0 {
		return nil
	}
	var refs []string
	switch action.Argv[0] {
	case "push":
		for _, arg := range action.Argv {
			if m := pushedBranch.FindStringSubmatch(arg); m != nil && m[1] == m[2] {
				refs = append(refs, m[1])
			}
		}
	case "merge":
		for _, arg := range action.Argv[1:] {
			if strings.HasPrefix(arg, "refs/heads/") {
				refs = append(refs, arg)
			}
		}
	default:
		return nil
	}
	for _, ref := range refs {
		var want string
		for _, u := range snap.Units {
			if u.Branch != "" && git.HeadRef(u.Branch) == ref {
				want = u.HeadFull
			}
		}
		if want == "" {
			continue
		}
		out, err := git.RunCtx(ctx, action.Cwd, nil, "rev-parse", "--verify", "--quiet", ref)
		if err != nil || strings.TrimSpace(out) != want {
			return fmt.Errorf("%w: %s", ErrBranchMoved, ref)
		}
	}
	return nil
}
