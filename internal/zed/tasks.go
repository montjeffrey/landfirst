package zed

import (
	"encoding/json"
	"fmt"
)

// zedTask is Tier 0: a Zed task definition (.zed/tasks.json) that runs the
// landfirst TUI docked in Zed's own terminal panel instead of a scratch
// terminal tab. Field values below are exactly the plan's own P1-7 spec,
// not defaults arrived at here.
type zedTask struct {
	Label               string   `json:"label"`
	Command             string   `json:"command"`
	Args                []string `json:"args"`
	Reveal              string   `json:"reveal"`
	UseNewTerminal      bool     `json:"use_new_terminal"`
	AllowConcurrentRuns bool     `json:"allow_concurrent_runs"`
	Hide                string   `json:"hide"`
}

// landfirstLabel is the "label" mergeTasks matches an existing tasks.json
// array entry on, and doubles as the task::Spawn task_name in
// KeymapBinding - the two must agree for the printed keybinding to actually
// spawn this task.
const landfirstLabel = "landfirst"

var landfirstTask = zedTask{
	Label:               landfirstLabel,
	Command:             "landfirst",
	Args:                []string{},
	Reveal:              "always",
	UseNewTerminal:      true,
	AllowConcurrentRuns: false,
	Hide:                "never",
}

// mergeTasks writes path's "landfirst" entry, replacing an existing one in
// place (same array index - re-running zed init must be idempotent, per the
// plan, even against a differently-configured stale entry) or appending a
// new one if none matches. Reports whether path already had content.
//
// Every other array element is round-tripped as json.RawMessage, decoded
// only as far as reading its own "label" field, so its other fields and key
// order survive unchanged.
func mergeTasks(path string) (out []byte, existed bool, err error) {
	data, existed, err := readIfExists(path)
	if err != nil {
		return nil, existed, err
	}

	var tasks []json.RawMessage
	if len(data) > 0 {
		if err := json.Unmarshal(data, &tasks); err != nil {
			return nil, existed, fmt.Errorf("zed: %s does not contain a JSON array of tasks: %w (fix or delete it, then run zed init again)", path, err)
		}
	}

	entry, err := json.Marshal(landfirstTask)
	if err != nil {
		panic(fmt.Sprintf("zed: landfirstTask is not JSON-encodable: %v", err))
	}

	found := false
	for i, raw := range tasks {
		var peek struct {
			Label string `json:"label"`
		}
		if err := json.Unmarshal(raw, &peek); err != nil {
			return nil, existed, fmt.Errorf("zed: %s entry %d is not a JSON object with a \"label\" field: %w", path, i, err)
		}
		if peek.Label == landfirstLabel {
			tasks[i] = entry
			found = true
			break
		}
	}
	if !found {
		tasks = append(tasks, entry)
	}

	return indentedJSON(path, tasks), existed, nil
}
