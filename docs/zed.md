# Zed integration

`landfirst zed init` wires landfirst into a [Zed](https://zed.dev) project
with zero extra dependencies: no compiled extension, nothing to build,
nothing to install beyond `landfirst` itself. Run it from the root of the
repo you want to wire up:

```
landfirst zed init
```

It writes/merges two files under `.zed/` (creating the directory if it
doesn't exist yet) and prints one suggested keybinding it deliberately does
not write anywhere. Running it again later is safe - see "Merging, not
overwriting" below.

## What it writes

### Tier 0 - a docked terminal task (`.zed/tasks.json`)

```json
[
  {
    "label": "landfirst",
    "command": "landfirst",
    "args": [],
    "reveal": "always",
    "use_new_terminal": true,
    "allow_concurrent_runs": false,
    "hide": "never"
  }
]
```

This is a Zed task that runs the landfirst TUI itself, docked in Zed's own
terminal panel instead of a scratch shell tab. `reveal: "always"` brings the
panel forward when you spawn it; `allow_concurrent_runs: false` means
spawning it again while it's already running waits for that run to finish
instead of starting a second landfirst against the same repo alongside it.

### Tier 1 - an MCP context server (`.zed/settings.json`)

```json
{
  "context_servers": {
    "landfirst": {
      "command": "landfirst",
      "args": ["mcp"],
      "env": {}
    }
  }
}
```

This registers `landfirst mcp` as a context server Zed's Agent Panel can
call directly, so an agent working in Zed can ask landfirst about the
repo's state as part of its own reasoning - not by shelling out, but through
the same MCP tool-calling path the panel already uses for every other
context server.

**PATH requirement:** the `command` above is bare (`"landfirst"`), so Zed
resolves it by searching `PATH` at the time it launches the context server.
If `landfirst` isn't on `PATH` in the environment Zed itself runs in (which,
depending on platform and how Zed was launched, is not always the same
`PATH` your shell has), edit `command` in `.zed/settings.json` to an
absolute path to the `landfirst` binary instead.

**Read-only by design:** the MCP surface `landfirst mcp` exposes is exactly
three tools - `landfirst_snapshot`, `landfirst_decide`, `landfirst_graph` -
and nothing else. There is no `execute` tool and no worktree add/remove/
prune exposed through MCP; that boundary is deliberate (see
`internal/serve/mcp.go`'s own doc). An agent using this context server can
query landfirst's view of the repo - branches, landing verdicts, fork
points, file-level contentions, the commit graph - but it cannot push,
delete, or otherwise mutate the repo through this path. Execute stays a
human-confirmed action at the TUI.

**Before you commit `.zed/`:** a committed `.zed/settings.json` registers
this context server for everyone who opens the repository in Zed, and Zed
starts whatever `command` it names. Review changes to that file the way you
would review a script in the repository, or keep `.zed/` out of version
control.

## Merging, not overwriting

If `.zed/tasks.json` or `.zed/settings.json` already exist, `zed init`
merges into them rather than replacing them:

- **tasks.json:** the one array entry with `"label": "landfirst"` is added
  or, if a differently-configured one already exists, overwritten in place
  (same position in the array). Every other task is left alone.
- **settings.json:** only the `context_servers.landfirst` key is added or
  overwritten. Every other top-level setting and every other
  `context_servers` entry is left alone.

Re-running `zed init` is idempotent: running it again against its own
output produces byte-identical files. The one cosmetic side effect of a
merge is that both files are rewritten with 2-space indentation and
(because of how Go's JSON encoder handles object keys) alphabetically
sorted keys - values are never dropped or changed for anything landfirst
doesn't own, only formatting and top-level key order can shift.

If either file already exists but fails to parse as JSON, `zed init` stops
and reports the error rather than silently overwriting it - including the
common case of a `settings.json` that has comments in it, since Zed's own
settings file tolerates them but `zed init`'s JSON parser does not. Remove
the comments (or add `context_servers.landfirst` by hand, per the snippet
above) and run it again. Both files are checked before either is written,
so a failure leaves both as they were. `zed init` also refuses a `.zed`
directory, `tasks.json` or `settings.json` that is a symbolic link or a
junction rather than writing through it.

## Suggested keymap binding (printed, not written)

`zed init` prints a suggested keybinding for spawning the landfirst task:

```json
[
  {
    "bindings": {
      "ctrl-shift-g": ["task::Spawn", { "task_name": "landfirst" }]
    },
    "context": "Workspace"
  }
]
```

This is printed to your terminal, not written to any file. Zed keymaps live
in one user-level `keymap.json`, not a project-level file, so a per-repo
`zed init` has no file of its own it could safely put this in without
risking one repo's `zed init` silently rewriting bindings that every other
Zed project also relies on. To use it, open your keymap from Zed's command
palette (`Cmd/Ctrl-Shift-P` -> "zed: open keymap") and add the section
above to its array (or paste the whole array into an empty keymap) - change
`"ctrl-shift-g"` to whatever key you'd rather use if it's already taken.

## What's not here

Two other integration tiers were considered and are deliberately not
implemented:

- **A compiled Zed extension** (the realignment plan's original P1-8) -
  skipped in favor of this zero-dependency `settings.json`-based approach,
  since Zed's own docs mark MCP-extension support as being phased out in
  favor of context servers configured directly in `settings.json`, which is
  exactly what Tier 1 above does.
- **Tier 2, a native GUI panel inside Zed** - blocked on a Zed RFC for
  first-party panel extensibility that does not exist yet, so there is
  nothing to build against.

## Try it

Run `landfirst zed init` in the repo you want to wire up (verified against
this very repo - see its own `.zed/tasks.json` and `.zed/settings.json`).
Then, in Zed: open the command palette (`Cmd/Ctrl-Shift-P`), run `task:
spawn`, and choose **landfirst**. Zed docks a terminal panel running the
landfirst TUI - `reveal: "always"` brings it forward automatically, exactly
like spawning any other configured task.
