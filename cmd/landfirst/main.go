// Command landfirst answers two questions about a repository with a lot of
// parallel work: did everything that finished actually land, and what should
// merge next. Besides the panel and the one-shot reports it has three
// subcommands, checked before any flag is parsed: "serve" speaks the landfirst/*
// JSON-RPC protocol over stdio, "mcp" is a read-only MCP tools server (both in
// internal/serve), and "zed init" writes a repository's Zed editor integration
// (internal/zed).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/montjeffrey/landfirst/internal/engine"
	"github.com/montjeffrey/landfirst/internal/git"
	"github.com/montjeffrey/landfirst/internal/model"
	"github.com/montjeffrey/landfirst/internal/protocol"
	"github.com/montjeffrey/landfirst/internal/serve"
	"github.com/montjeffrey/landfirst/internal/tui"
	"github.com/montjeffrey/landfirst/internal/zed"
)

// version is injected by the release build (-X main.version=...). Left empty, the
// module's own build info answers instead; see resolveVersion.
var version = ""

// resolveVersion names the running build. An injected version wins; otherwise a
// binary made by `go install module@vX` carries that version in its build info;
// a build from a checkout reports itself as a development build plus the commit.
func resolveVersion(injected string, info *debug.BuildInfo) string {
	if injected != "" {
		return injected
	}
	if info == nil {
		return "(devel)"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return "(devel) " + s.Value[:12]
		}
	}
	return "(devel)"
}

// buildVersion is resolveVersion for the binary that is running.
func buildVersion() string {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(version, info)
}

// openExitCode is 2 when the answer is "fix the repository or where you ran
// this" (no repository, no commits, no base, ambiguous remote) and 1 when
// something went wrong inside landfirst or git.
func openExitCode(err error) int {
	for _, target := range []error{git.ErrNotARepo, git.ErrEmptyRepo, git.ErrNoBase, git.ErrNoRemote} {
		if errors.Is(err, target) {
			return 2
		}
	}
	return 1
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			os.Exit(runServe(os.Args[2:]))
		case "mcp":
			os.Exit(runMCP(os.Args[2:]))
		case "zed":
			os.Exit(runZed(os.Args[2:]))
		}
	}

	var (
		asJSON   = flag.Bool("json", false, "print the model as JSON and exit")
		plain    = flag.Bool("plain", false, "print a one-shot text report and exit")
		noProbe  = flag.Bool("no-probe", false, "skip conflict probing (faster, no merge plan conflicts)")
		maxPairs = flag.Int("max-pairs", 200, "cap on pairwise conflict probes")
		showVer  = flag.Bool("version", false, "print version and exit")
		density  = flag.String("density", "comfortable", "graph spacing: compact | comfortable | spacious")
		limit    = flag.Int("limit", 400, "commits to draw; -1 for the entire history")
		branches = flag.Int("branches", 10, "branches given their own lane; -1 for every branch")
		all      = flag.Bool("all", false, "draw the entire topology: every branch, every commit")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("landfirst " + buildVersion())
		return
	}

	eng, code := openEngine()
	if eng == nil {
		os.Exit(code)
	}
	defer eng.Close()

	stage := protocol.StageFull
	if *noProbe {
		stage = protocol.StageFast
	}
	snapOpt := engine.SnapshotOptions{Stage: stage, MaxPairs: *maxPairs}
	graphOpt := protocol.GraphOptions{Limit: *limit, Branches: *branches, All: *all}

	if *asJSON || *plain {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		snap, err := eng.Snapshot(ctx, snapOpt)
		if err != nil {
			fmt.Fprintln(os.Stderr, "landfirst:", tui.Sanitize(err.Error()))
			os.Exit(1)
		}
		if *asJSON {
			out, err := tui.EncodeJSON(snap)
			if err != nil {
				fmt.Fprintln(os.Stderr, "landfirst:", tui.Sanitize(err.Error()))
				os.Exit(1)
			}
			os.Stdout.Write(out)
			return
		}
		fmt.Print(tui.PlainReport(snap))
		return
	}

	// The panel takes the alternate screen so it behaves like a docked app and
	// leaves the shell scrollback untouched on exit.
	app := tui.New(eng)
	app.SetDensity(tui.ParseDensity(*density))
	app.SetGraphOptions(graphOpt)
	app.SetSnapshotOptions(snapOpt)
	p := tea.NewProgram(app, tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "landfirst:", err)
		os.Exit(1)
	}
}

// openEngine opens the engine at the current directory, or prints why it could
// not and returns the exit status. Shared by the panel and the subcommands, so
// what openExitCode means is decided in one place.
func openEngine() (engine.Engine, int) {
	cwd, _ := os.Getwd()
	eng, err := engine.Open(cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "landfirst:", tui.Sanitize(err.Error()))
		// engine.Open passes git.Open's error through unwrapped, so git's own
		// sentinels still apply here.
		return nil, openExitCode(err)
	}
	// An earlier run killed mid-probe leaves its temp object store behind.
	model.SweepStaleObjectStores(24 * time.Hour)
	return eng, 0
}

// parseArgs parses a subcommand's flags. -h is a request, not a mistake: the
// usage is printed and the exit code is 0. None of these subcommands takes a
// positional argument, so one is refused rather than ignored.
func parseArgs(fs *flag.FlagSet, args []string) (code int, ok bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "landfirst %s: unexpected argument %q\n", fs.Name(), tui.Sanitize(fs.Arg(0)))
		fs.Usage()
		return 2, false
	}
	return 0, true
}

// interruptContext is canceled by the first Ctrl-C, which asks the server to
// stop once anything already running has finished. The second Ctrl-C is not
// caught: it ends the process at once, as it would any other.
func interruptContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx, stop
}

// runServe backs `landfirst serve`. Only -stdio exists; naming no transport is a
// usage error rather than a guess.
func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	stdio := fs.Bool("stdio", false, "speak the landfirst/* JSON-RPC 2.0 protocol over stdin/stdout")
	if code, ok := parseArgs(fs, args); !ok {
		return code
	}
	if !*stdio {
		fmt.Fprintln(os.Stderr, "landfirst serve: -stdio is required")
		return 2
	}

	eng, code := openEngine()
	if eng == nil {
		return code
	}
	defer eng.Close()

	ctx, stop := interruptContext()
	defer stop()

	if err := serve.NewServer(eng, buildVersion()).Run(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "landfirst serve:", tui.Sanitize(err.Error()))
		return 1
	}
	return 0
}

// runMCP backs `landfirst mcp`: an MCP tools server over stdio. See
// internal/serve/mcp.go for why its framing differs from serve's.
func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	if code, ok := parseArgs(fs, args); !ok {
		return code
	}

	eng, code := openEngine()
	if eng == nil {
		return code
	}
	defer eng.Close()

	ctx, stop := interruptContext()
	defer stop()

	if err := serve.NewMCPServer(eng, buildVersion()).Run(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "landfirst mcp:", tui.Sanitize(err.Error()))
		return 1
	}
	return 0
}

// runZed backs `landfirst zed <subcommand>`. Only "init" exists; anything else is
// a usage error.
func runZed(args []string) int {
	if len(args) == 0 || args[0] != "init" {
		fmt.Fprintln(os.Stderr, `landfirst zed: expected a subcommand, e.g. "landfirst zed init"`)
		return 2
	}
	return runZedInit(args[1:])
}

// runZedInit writes or merges .zed/tasks.json and .zed/settings.json under the
// current directory, then prints a suggested keybinding. The keybinding is not
// written: Zed keymaps are one user-level file, not a per-project one.
func runZedInit(args []string) int {
	fs := flag.NewFlagSet("zed init", flag.ContinueOnError)
	if code, ok := parseArgs(fs, args); !ok {
		return code
	}

	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "landfirst zed init:", tui.Sanitize(err.Error()))
		return 1
	}
	res, err := zed.Init(cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "landfirst zed init:", tui.Sanitize(err.Error()))
		return 1
	}

	fmt.Println(zedInitVerb(res.TasksExisted), tui.Sanitize(res.TasksPath))
	fmt.Println(zedInitVerb(res.SettingsExisted), tui.Sanitize(res.SettingsPath))
	fmt.Println()
	fmt.Println("Zed keybindings are user-level (keymap.json), not project-level, so zed init")
	fmt.Println("never touches yours automatically. Open it from Zed's command palette")
	fmt.Println(`("zed: open keymap") and add this binding:`)
	fmt.Println()
	fmt.Println(zed.KeymapBinding())
	return 0
}

func zedInitVerb(existed bool) string {
	if existed {
		return "updated"
	}
	return "wrote"
}
