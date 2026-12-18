package engine

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/montjeffrey/landfirst/internal/git"
	"github.com/montjeffrey/landfirst/internal/protocol"
)

// TestWorktreeAddRefusesTheRepositoryAndNetworkPaths: the repository root is
// not "nested" to LocationRisk, so a path of "." or the root itself reached
// git, which refused - but only after `-b` had left the new branch behind. A
// UNC path was accepted outright. Both are refused before git runs.
func TestWorktreeAddRefusesTheRepositoryAndNetworkPaths(t *testing.T) {
	f := newEfixture(t)
	eng, err := Open(f.dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer eng.Close()
	snap, err := eng.Snapshot(context.Background(), SnapshotOptions{Stage: protocol.StageFast})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	cases := []struct{ name, branch, path string }{
		{"root", "feat/root", f.dir},
		{"root-relative", "feat/dot", "."},
	}
	if runtime.GOOS == "windows" {
		// Both spell a folder inside this test's own temp directory, so a
		// regression creates nothing outside it.
		tmp := t.TempDir()
		vol := filepath.VolumeName(tmp) // "C:"
		cases = append(cases,
			struct{ name, branch, path string }{"unc", "feat/unc", `\\localhost\` + vol[:1] + `$` + tmp[len(vol):] + `\unc-wt`},
			struct{ name, branch, path string }{"device", "feat/device", `\\?\` + tmp + `\device-wt`},
		)
	}
	for _, c := range cases {
		_, err := eng.Worktrees().Add(context.Background(), protocol.WorktreeAddRequest{
			Branch: c.branch, NewBranch: true, Path: c.path, Revision: snap.Revision,
		})
		if !errors.Is(err, ErrUnsafeWorktreePath) {
			t.Errorf("%s: Add into %q: err = %v, want ErrUnsafeWorktreePath", c.name, c.path, err)
		}
		if git.Try(f.dir, "rev-parse", "--verify", "-q", "refs/heads/"+c.branch) != "" {
			t.Errorf("%s: a refused Add left branch %s behind", c.name, c.branch)
		}
	}
}
