package zed

import (
	"encoding/json"
	"fmt"
)

// KeymapBinding is the suggested Zed keybinding for the landfirst task,
// pretty-printed exactly as the user would paste it. Init deliberately
// never writes this anywhere: Zed keymaps live in one user-level file
// (keymap.json), not a project-level one, so a per-repo `zed init` has no
// file it can safely own here - writing it would mean one repo's zed init
// silently rewriting bindings that every other Zed project also uses.
func KeymapBinding() string {
	v := map[string]any{
		"bindings": map[string]any{
			"ctrl-shift-g": []any{"task::Spawn", map[string]any{"task_name": landfirstLabel}},
		},
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("zed: keymap binding is not JSON-encodable: %v", err))
	}
	return string(b)
}
