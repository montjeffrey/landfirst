// Package zed implements the plan's P1-7 Zed adapter: `landfirst zed init`
// writes/merges the two project-level Zed config files that give a repo two
// tiers of landfirst integration inside Zed for zero extra dependencies -
// Tier 0 (.zed/tasks.json: a task that runs the landfirst TUI docked in
// Zed's own terminal panel) and Tier 1 (.zed/settings.json's
// context_servers: an MCP entry so Zed's Agent Panel can query landfirst
// directly through `landfirst mcp` - see internal/serve/mcp.go's own doc for
// exactly what that read-only surface exposes). A compiled Zed extension
// (the plan's original P1-8) and a native GUI panel (Tier 2) are
// deliberately not here - see docs/zed.md for why.
//
// Both files are merged, not overwritten: an existing file's own content -
// other tasks, other settings, other context_servers entries - is preserved
// by decoding only as far as needed to find (or add) the "landfirst" entry,
// leaving everything else as json.RawMessage rather than a fully generic
// value. Malformed existing JSON is a hard error rather than something this
// package silently replaces - see mergeTasks and mergeSettings.
package zed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Result reports what Init did, so the CLI can summarize it to the user.
type Result struct {
	Dir string // the .zed directory Init wrote into

	TasksPath    string
	TasksExisted bool // tasks.json already had content before this call

	SettingsPath    string
	SettingsExisted bool // settings.json already had content before this call
}

// Init writes/merges .zed/tasks.json and .zed/settings.json under root (the
// directory the caller ran `landfirst zed init` from), creating the .zed
// directory first if it does not exist yet.
//
// Both files are read and merged before either is written, so a malformed
// settings.json leaves tasks.json untouched too. Each file is replaced in
// one rename, so an interrupted run never leaves half a file. A .zed
// directory or a file in it that is a link (or a junction) is refused, not
// followed: zed init writes only inside the directory it was run from.
func Init(root string) (*Result, error) {
	dir := filepath.Join(root, ".zed")
	res := &Result{Dir: dir, TasksPath: filepath.Join(dir, "tasks.json"), SettingsPath: filepath.Join(dir, "settings.json")}

	if err := refuseUnlessPlain(dir, os.ModeDir); err != nil {
		return nil, err
	}
	for _, p := range []string{res.TasksPath, res.SettingsPath} {
		if err := refuseUnlessPlain(p, 0); err != nil {
			return nil, err
		}
	}

	tasks, existed, err := mergeTasks(res.TasksPath)
	if err != nil {
		return nil, err
	}
	res.TasksExisted = existed

	settings, existed, err := mergeSettings(res.SettingsPath)
	if err != nil {
		return nil, err
	}
	res.SettingsExisted = existed

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("zed: creating %s: %w", dir, err)
	}
	if err := writeFileAtomic(res.TasksPath, tasks); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(res.SettingsPath, settings); err != nil {
		return nil, err
	}
	return res, nil
}

// refuseUnlessPlain returns nil when path does not exist or is exactly the
// wanted type: a plain directory (os.ModeDir) or a regular file (0). A
// symbolic link, a Windows junction or anything else is an error, so zed
// init never writes through a link to somewhere outside the repository.
func refuseUnlessPlain(path string, want os.FileMode) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("zed: checking %s: %w", path, err)
	}
	if fi.Mode().Type() != want {
		kind := "file"
		if want == os.ModeDir {
			kind = "directory"
		}
		return fmt.Errorf("zed: %s is a link or not a plain %s; zed init does not write through it", path, kind)
	}
	return nil
}

// readIfExists reads path, reporting whether it already had content. A
// missing file reports existed=false with no error. A present-but-empty (or
// whitespace-only) file is treated the same as missing: a placeholder no one
// has put JSON into yet is not "malformed JSON" for mergeTasks/mergeSettings
// to reject, and treating it as absent lets Init fill it in exactly as it
// would a file that was never created. Any other read error (permissions, a
// directory sitting where the file should be, ...) is returned as-is.
func readIfExists(path string) (data []byte, existed bool, err error) {
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		trimmed := bytes.TrimSpace(raw)
		return trimmed, len(trimmed) > 0, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("zed: reading %s: %w", path, err)
	}
}

// indentedJSON is the one encoder both merge functions go through, so
// tasks.json and settings.json always end up with the same
// 2-space-indented, trailing-newline shape regardless of whether they were
// just created or merged.
func indentedJSON(path string, v any) []byte {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// v is always this package's own static struct value or a
		// map/slice assembled from json.RawMessage that already round-
		// tripped through json.Unmarshal - never something MarshalIndent
		// can fail on.
		panic(fmt.Sprintf("zed: %s value is not JSON-encodable: %v", path, err))
	}
	return append(b, '\n')
}

// writeFileAtomic writes b to a temporary file beside path and renames it
// over path, so a reader (or a crash) sees either the old file or the new
// one, never a partial write. The rename replaces path itself; Init has
// already refused a path that is a link.
func writeFileAtomic(path string, b []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	// Flushed before the rename, so a crash cannot leave an empty file
	// where the old one was.
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	// CreateTemp makes the file 0600; keep the mode of the file being
	// replaced, or 0644 for a new one.
	mode := os.FileMode(0o644)
	if fi, statErr := os.Stat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}
	if err = os.Chmod(tmp.Name(), mode); err != nil {
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	return nil
}
