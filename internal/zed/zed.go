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
// repo root the caller ran `landfirst zed init` from), creating the .zed
// directory first if it does not exist yet.
func Init(root string) (*Result, error) {
	dir := filepath.Join(root, ".zed")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("zed: creating %s: %w", dir, err)
	}

	res := &Result{Dir: dir, TasksPath: filepath.Join(dir, "tasks.json"), SettingsPath: filepath.Join(dir, "settings.json")}

	existed, err := mergeTasks(res.TasksPath)
	if err != nil {
		return nil, err
	}
	res.TasksExisted = existed

	existed, err = mergeSettings(res.SettingsPath)
	if err != nil {
		return nil, err
	}
	res.SettingsExisted = existed

	return res, nil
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

// writeIndentedJSON is the one exit point both merge functions write
// through, so tasks.json and settings.json always end up with the same
// 2-space-indented, trailing-newline shape regardless of whether they were
// just created or merged.
func writeIndentedJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// v is always this package's own static struct value or a
		// map/slice assembled from json.RawMessage that already round-
		// tripped through json.Unmarshal - never something MarshalIndent
		// can fail on.
		panic(fmt.Sprintf("zed: %s value is not JSON-encodable: %v", path, err))
	}
	b = append(b, '\n')
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return fmt.Errorf("zed: writing %s: %w", path, err)
	}
	return nil
}
