package zed

import (
	"encoding/json"
	"fmt"
)

// zedContextServer is Tier 1: an MCP context server entry under Zed
// settings.json's context_servers key, so Zed's Agent Panel can call
// landfirst's three read-only MCP tools (internal/serve/mcp.go) directly.
// Args/Env are non-nil empty values, not nil, so they marshal to []/{}
// rather than null.
type zedContextServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

var landfirstContextServer = zedContextServer{
	Command: "landfirst",
	Args:    []string{"mcp"},
	Env:     map[string]string{},
}

// mergeSettings writes path's context_servers.landfirst entry. Reports
// whether path already had content, same convention as mergeTasks.
//
// Every other top-level key and every other context_servers entry is
// round-tripped as json.RawMessage rather than decoded into a generic
// value, so an unrelated setting or a different MCP server's config
// survives with its own values and key order intact. The one visible
// side effect on the rest of the file is that Go's encoding/json sorts
// object keys alphabetically on the way back out, so re-running zed init
// may reorder (never remove or change the value of) unrelated top-level
// keys and context_servers entries.
func mergeSettings(path string) (out []byte, existed bool, err error) {
	data, existed, err := readIfExists(path)
	if err != nil {
		return nil, existed, err
	}

	settings := map[string]json.RawMessage{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil, existed, fmt.Errorf("zed: %s does not contain a JSON object: %w (note: Zed's own settings.json tolerates comments, but zed init's JSON parser does not - remove them, or add context_servers.landfirst by hand per docs/zed.md)", path, err)
		}
	}
	// A file holding only `null` decodes to a nil map; treat it as empty.
	if settings == nil {
		settings = map[string]json.RawMessage{}
	}

	contextServers := map[string]json.RawMessage{}
	if raw, ok := settings["context_servers"]; ok {
		if err := json.Unmarshal(raw, &contextServers); err != nil {
			return nil, existed, fmt.Errorf("zed: %s field \"context_servers\" is not a JSON object: %w", path, err)
		}
	}
	// "context_servers": null decodes to a nil map too.
	if contextServers == nil {
		contextServers = map[string]json.RawMessage{}
	}

	entry, err := json.Marshal(landfirstContextServer)
	if err != nil {
		panic(fmt.Sprintf("zed: landfirstContextServer is not JSON-encodable: %v", err))
	}
	contextServers["landfirst"] = entry

	csEncoded, err := json.Marshal(contextServers)
	if err != nil {
		panic(fmt.Sprintf("zed: context_servers is not JSON-encodable: %v", err))
	}
	settings["context_servers"] = csEncoded

	return indentedJSON(path, settings), existed, nil
}
