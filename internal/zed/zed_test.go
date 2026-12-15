package zed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return b
}

func mustUnmarshalFile(t *testing.T, path string, v any) {
	t.Helper()
	b := readFile(t, path)
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("unmarshaling %s: %v\ncontent:\n%s", path, err, b)
	}
}

// TestInitFromScratch covers Init against a repo with no .zed directory at
// all, then runs it a second time against the exact output of the first -
// idempotence on the file Init itself just wrote, not merely "doesn't
// crash".
func TestInitFromScratch(t *testing.T) {
	dir := t.TempDir()

	res1, err := Init(dir)
	if err != nil {
		t.Fatalf("first Init: %v", err)
	}
	if res1.TasksExisted || res1.SettingsExisted {
		t.Fatalf("expected a fresh write on both files, got TasksExisted=%v SettingsExisted=%v", res1.TasksExisted, res1.SettingsExisted)
	}

	var task zedTask
	var tasks []zedTask
	mustUnmarshalFile(t, res1.TasksPath, &tasks)
	if len(tasks) != 1 {
		t.Fatalf("expected exactly one task, got %d: %v", len(tasks), tasks)
	}
	task = tasks[0]
	if !reflect.DeepEqual(task, landfirstTask) {
		t.Errorf("tasks.json entry = %+v, want %+v", task, landfirstTask)
	}

	var settings struct {
		ContextServers map[string]zedContextServer `json:"context_servers"`
	}
	mustUnmarshalFile(t, res1.SettingsPath, &settings)
	if got, want := settings.ContextServers["landfirst"], landfirstContextServer; !reflect.DeepEqual(got, want) {
		t.Errorf("settings.json context_servers.landfirst = %+v, want %+v", got, want)
	}

	tasksBefore := readFile(t, res1.TasksPath)
	settingsBefore := readFile(t, res1.SettingsPath)

	res2, err := Init(dir)
	if err != nil {
		t.Fatalf("second Init: %v", err)
	}
	if !res2.TasksExisted || !res2.SettingsExisted {
		t.Fatalf("expected the second call to see the first call's own files, got TasksExisted=%v SettingsExisted=%v", res2.TasksExisted, res2.SettingsExisted)
	}

	if got := readFile(t, res1.TasksPath); string(got) != string(tasksBefore) {
		t.Errorf("tasks.json changed on a no-op re-run:\nbefore:\n%s\nafter:\n%s", tasksBefore, got)
	}
	if got := readFile(t, res1.SettingsPath); string(got) != string(settingsBefore) {
		t.Errorf("settings.json changed on a no-op re-run:\nbefore:\n%s\nafter:\n%s", settingsBefore, got)
	}
}

// TestInitMergesExistingUnrelatedContent seeds both files with unrelated
// entries plus a stale, differently-configured "landfirst" entry (the exact
// scenario the plan calls out), then runs Init twice: once to perform the
// merge, once more to confirm the merge result is itself a stable fixed
// point.
func TestInitMergesExistingUnrelatedContent(t *testing.T) {
	dir := t.TempDir()
	zedDir := filepath.Join(dir, ".zed")
	if err := os.MkdirAll(zedDir, 0o755); err != nil {
		t.Fatalf("seeding .zed: %v", err)
	}

	const staleTasks = `[
  { "label": "build", "command": "make", "args": ["build"] },
  { "label": "landfirst", "command": "/old/path/landfirst", "args": ["--stale"], "reveal": "never" }
]`
	if err := os.WriteFile(filepath.Join(zedDir, "tasks.json"), []byte(staleTasks), 0o644); err != nil {
		t.Fatalf("seeding tasks.json: %v", err)
	}

	const staleSettings = `{
  "theme": "One Dark",
  "context_servers": {
    "other-server": { "command": "other", "args": [], "env": {} },
    "landfirst": { "command": "/old/path/landfirst", "args": ["--stale"], "env": {"FOO": "bar"} }
  }
}`
	if err := os.WriteFile(filepath.Join(zedDir, "settings.json"), []byte(staleSettings), 0o644); err != nil {
		t.Fatalf("seeding settings.json: %v", err)
	}

	res1, err := Init(dir)
	if err != nil {
		t.Fatalf("first Init (merge pass): %v", err)
	}
	if !res1.TasksExisted || !res1.SettingsExisted {
		t.Fatalf("expected Init to see the pre-seeded files, got TasksExisted=%v SettingsExisted=%v", res1.TasksExisted, res1.SettingsExisted)
	}

	var tasks []map[string]any
	mustUnmarshalFile(t, res1.TasksPath, &tasks)
	if len(tasks) != 2 {
		t.Fatalf("expected exactly 2 tasks (unrelated \"build\" + merged \"landfirst\"), got %d: %v", len(tasks), tasks)
	}
	if tasks[0]["label"] != "build" || tasks[0]["command"] != "make" {
		t.Errorf("unrelated \"build\" task was not preserved: %v", tasks[0])
	}
	if tasks[1]["label"] != "landfirst" {
		t.Fatalf("expected the landfirst entry to stay at its original index (1), got %v", tasks[1])
	}
	if tasks[1]["command"] != "landfirst" || tasks[1]["reveal"] != "always" {
		t.Errorf("stale landfirst task entry was not overwritten to the current spec: %v", tasks[1])
	}
	if args, ok := tasks[1]["args"].([]any); !ok || len(args) != 0 {
		t.Errorf("expected the landfirst task's args to be reset to [], got %v", tasks[1]["args"])
	}

	var settings map[string]any
	mustUnmarshalFile(t, res1.SettingsPath, &settings)
	if settings["theme"] != "One Dark" {
		t.Errorf("unrelated top-level setting \"theme\" was not preserved: %v", settings["theme"])
	}
	cs, ok := settings["context_servers"].(map[string]any)
	if !ok {
		t.Fatalf("context_servers is not an object: %v", settings["context_servers"])
	}
	other, ok := cs["other-server"].(map[string]any)
	if !ok || other["command"] != "other" {
		t.Errorf("unrelated context_servers entry was not preserved: %v", cs["other-server"])
	}
	lf, ok := cs["landfirst"].(map[string]any)
	if !ok || lf["command"] != "landfirst" {
		t.Fatalf("landfirst context_servers entry was not overwritten to the current spec: %v", cs["landfirst"])
	}
	if args, ok := lf["args"].([]any); !ok || len(args) != 1 || args[0] != "mcp" {
		t.Errorf(`expected landfirst context server args to be ["mcp"], got %v`, lf["args"])
	}
	if env, ok := lf["env"].(map[string]any); !ok || len(env) != 0 {
		t.Errorf("expected landfirst context server env to be reset to {}, got %v", lf["env"])
	}

	// Re-running against Init's own freshly-merged output must not move
	// anything further - idempotence for the "already has a differently-
	// configured landfirst entry" case specifically, not just the
	// from-scratch case TestInitFromScratch already covers.
	tasksBefore := readFile(t, res1.TasksPath)
	settingsBefore := readFile(t, res1.SettingsPath)
	if _, err := Init(dir); err != nil {
		t.Fatalf("second Init: %v", err)
	}
	if got := readFile(t, res1.TasksPath); string(got) != string(tasksBefore) {
		t.Errorf("tasks.json changed on a re-run after merging, expected a no-op:\nbefore:\n%s\nafter:\n%s", tasksBefore, got)
	}
	if got := readFile(t, res1.SettingsPath); string(got) != string(settingsBefore) {
		t.Errorf("settings.json changed on a re-run after merging, expected a no-op:\nbefore:\n%s\nafter:\n%s", settingsBefore, got)
	}
}

// TestInitFailsLoudlyOnMalformedJSON pins down the "fail loudly rather than
// silently clobbering" contract: a parse failure on either file must leave
// both files exactly as they were, not partially rewritten.
func TestInitFailsLoudlyOnMalformedJSON(t *testing.T) {
	t.Run("tasks.json", func(t *testing.T) {
		dir := t.TempDir()
		zedDir := filepath.Join(dir, ".zed")
		if err := os.MkdirAll(zedDir, 0o755); err != nil {
			t.Fatalf("seeding .zed: %v", err)
		}
		const garbageTasks = `{ this is not valid JSON `
		const validSettings = `{ "theme": "One Dark" }`
		tasksPath := filepath.Join(zedDir, "tasks.json")
		settingsPath := filepath.Join(zedDir, "settings.json")
		if err := os.WriteFile(tasksPath, []byte(garbageTasks), 0o644); err != nil {
			t.Fatalf("seeding tasks.json: %v", err)
		}
		if err := os.WriteFile(settingsPath, []byte(validSettings), 0o644); err != nil {
			t.Fatalf("seeding settings.json: %v", err)
		}

		if _, err := Init(dir); err == nil {
			t.Fatal("expected Init to fail on malformed tasks.json, got a nil error")
		}

		if got := readFile(t, tasksPath); string(got) != garbageTasks {
			t.Errorf("Init modified malformed tasks.json instead of leaving it alone:\nwant:\n%s\ngot:\n%s", garbageTasks, got)
		}
		if got := readFile(t, settingsPath); string(got) != validSettings {
			t.Errorf("Init touched settings.json even though it failed on tasks.json first:\nwant:\n%s\ngot:\n%s", validSettings, got)
		}
	})

	t.Run("settings.json", func(t *testing.T) {
		dir := t.TempDir()
		zedDir := filepath.Join(dir, ".zed")
		if err := os.MkdirAll(zedDir, 0o755); err != nil {
			t.Fatalf("seeding .zed: %v", err)
		}
		const garbageSettings = "{\n  \"theme\": \"One Dark\", // a comment Zed tolerates but encoding/json does not\n}\n"
		settingsPath := filepath.Join(zedDir, "settings.json")
		if err := os.WriteFile(settingsPath, []byte(garbageSettings), 0o644); err != nil {
			t.Fatalf("seeding settings.json: %v", err)
		}

		if _, err := Init(dir); err == nil {
			t.Fatal("expected Init to fail on malformed settings.json, got a nil error")
		}

		if got := readFile(t, settingsPath); string(got) != garbageSettings {
			t.Errorf("Init modified malformed settings.json instead of leaving it alone:\nwant:\n%s\ngot:\n%s", garbageSettings, got)
		}
	})
}

func TestKeymapBindingIsValidJSON(t *testing.T) {
	var v struct {
		Bindings map[string][]any `json:"bindings"`
	}
	s := KeymapBinding()
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("KeymapBinding() is not valid JSON: %v\n%s", err, s)
	}
	spawn, ok := v.Bindings["ctrl-shift-g"]
	if !ok || len(spawn) != 2 || spawn[0] != "task::Spawn" {
		t.Fatalf("unexpected keymap binding shape: %v", v.Bindings)
	}
	args, ok := spawn[1].(map[string]any)
	if !ok || args["task_name"] != landfirstLabel {
		t.Fatalf("unexpected task::Spawn args: %v", spawn[1])
	}
}
