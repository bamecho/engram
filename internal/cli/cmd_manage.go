package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

func (a *App) runDelete(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	var (
		detachChildren  bool
		cascadeChildren bool
		noPrune         bool
		immediate       bool
	)
	fs.BoolVar(&detachChildren, "detach-children", false, "delete only this session and keep child subagents detached")
	fs.BoolVar(&cascadeChildren, "cascade-children", false, "recursively delete this session and all descendant subagents")
	fs.BoolVar(&noPrune, "no-prune", false, "skip orphan attachment pruning after deletion")
	fs.BoolVar(&immediate, "immediate", false, "reclaim unreferenced blobs immediately without waiting for protection window")

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printDeleteHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(a.Stderr, "error: delete requires exactly one <session-id> argument")
		return 1
	}
	if detachChildren && cascadeChildren {
		fmt.Fprintln(a.Stderr, "error: --detach-children and --cascade-children are mutually exclusive")
		return 1
	}

	policy := domain.SubagentDeleteRequireDecision
	if detachChildren {
		policy = domain.SubagentDeleteDetachChildren
	} else if cascadeChildren {
		policy = domain.SubagentDeleteCascadeChildren
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	store, _, err := a.openArchive(home, immediate)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	sessionID := domain.SessionID(strings.TrimSpace(pos[0]))
	cmd := domain.DeleteSessionCommand{
		SessionID:      sessionID,
		SubagentPolicy: policy,
		PruneOrphans:   !noPrune,
	}

	outcome, err := store.Delete(ctx, cmd)
	if err != nil {
		var hasChildren *domain.HasChildSubagentsError
		if errors.As(err, &hasChildren) {
			if !opts.interactive || opts.jsonOut {
				fmt.Fprintf(a.Stderr,
					"error: session %s has %d child subagent(s); re-run with --detach-children (keep children as independent sessions) or --cascade-children (delete session and all descendants)\n",
					hasChildren.SessionID, len(hasChildren.ChildIDs),
				)
				return 1
			}
			chosen, ok := a.promptSubagentDeletePolicy(hasChildren)
			if !ok {
				fmt.Fprintln(a.Stderr, "Aborted.")
				return 1
			}
			cmd.SubagentPolicy = chosen
			outcome, err = store.Delete(ctx, cmd)
			if err != nil {
				return a.failErr(err)
			}
		} else {
			return a.failErr(err)
		}
	}

	if opts.jsonOut {
		return a.writeJSON(outcome)
	}

	fmt.Fprintf(a.Stdout, "Deleted sessions (%d): %s\n", len(outcome.DeletedSessionIDs), joinSessionIDs(outcome.DeletedSessionIDs))
	if len(outcome.DetachedChildIDs) > 0 {
		fmt.Fprintf(a.Stdout, "Detached children (%d): %s\n", len(outcome.DetachedChildIDs), joinSessionIDs(outcome.DetachedChildIDs))
	}
	fmt.Fprintf(a.Stdout, "Reclaimed blobs: %d\n", outcome.ReclaimedBlobCount)
	return 0
}

func (a *App) promptSubagentDeletePolicy(err *domain.HasChildSubagentsError) (domain.SubagentDeletePolicy, bool) {
	fmt.Fprintf(a.Stderr, "Session %s has %d child subagent(s).\n", err.SessionID, len(err.ChildIDs))
	fmt.Fprint(a.Stderr, "Choose action: [d]etach children / [c]ascade delete / [a]bort: ")

	reader := bufio.NewReader(a.Stdin)
	line, readErr := reader.ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "d", "detach":
		return domain.SubagentDeleteDetachChildren, true
	case "c", "cascade":
		return domain.SubagentDeleteCascadeChildren, true
	default:
		return "", false
	}
}

func joinSessionIDs(ids []domain.SessionID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ", ")
}

func (a *App) runPrune(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	var immediate bool
	fs.BoolVar(&immediate, "immediate", false, "reclaim unreferenced blobs immediately (protection window = 0)")

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printPruneHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) > 0 {
		fmt.Fprintf(a.Stderr, "error: prune does not accept positional arguments (got %q)\n", pos[0])
		return 1
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	store, _, err := a.openArchive(home, immediate)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	outcome, err := store.PruneOrphans(ctx)
	if err != nil {
		return a.failErr(err)
	}

	if opts.jsonOut {
		return a.writeJSON(outcome)
	}
	fmt.Fprintf(a.Stdout, "Reclaimed blobs: %d\nReclaimed bytes: %d\n", outcome.ReclaimedBlobCount, outcome.ReclaimedBytes)
	return 0
}

type configShowOutput struct {
	Home           string                         `json:"home"`
	ConfigPath     string                         `json:"config_path"`
	Config         domain.SourceConfig            `json:"config"`
	EffectiveRoots map[domain.SourceKind][]string `json:"effective_roots"`
}

func (a *App) runConfig(ctx context.Context, opts globalOpts, args []string) int {
	_ = ctx
	sub, rest, showHelp, err := splitGlobalArgs(args, &opts)
	if err != nil {
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if showHelp || sub == "" {
		a.printConfigHelp(a.Stdout)
		return 0
	}

	fs := flag.NewFlagSet("config "+sub, flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)
	pos, err := parseFlagsPermissive(fs, rest)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printConfigHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}

	switch sub {
	case "show":
		if len(pos) > 0 {
			fmt.Fprintf(a.Stderr, "error: config show does not accept positional arguments (got %q)\n", pos[0])
			return 1
		}
		return a.runConfigShow(home, opts)
	case "add-root":
		if len(pos) != 2 {
			fmt.Fprintln(a.Stderr, "error: usage: engram config add-root <source-kind> <path>")
			return 1
		}
		return a.runConfigMutateRoot(home, opts, pos[0], pos[1], true)
	case "remove-root":
		if len(pos) != 2 {
			fmt.Fprintln(a.Stderr, "error: usage: engram config remove-root <source-kind> <path>")
			return 1
		}
		return a.runConfigMutateRoot(home, opts, pos[0], pos[1], false)
	case "exclude-project":
		if len(pos) != 1 {
			fmt.Fprintln(a.Stderr, "error: usage: engram config exclude-project <path>")
			return 1
		}
		return a.runConfigMutateExcluded(home, opts, pos[0], true)
	case "unexclude-project":
		if len(pos) != 1 {
			fmt.Fprintln(a.Stderr, "error: usage: engram config unexclude-project <path>")
			return 1
		}
		return a.runConfigMutateExcluded(home, opts, pos[0], false)
	default:
		fmt.Fprintf(a.Stderr, "error: unknown config subcommand %q\n", sub)
		return 1
	}
}

func (a *App) runConfigShow(home string, opts globalOpts) int {
	cfg, err := config.Load(home)
	if err != nil {
		return a.failErr(err)
	}
	if cfg.CustomRoots == nil {
		cfg.CustomRoots = map[domain.SourceKind][]string{}
	}
	if cfg.ExcludedProjects == nil {
		cfg.ExcludedProjects = []string{}
	}

	effective := make(map[domain.SourceKind][]string, len(domain.AllSourceKinds()))
	for _, kind := range domain.AllSourceKinds() {
		roots := config.ResolveRoots(cfg, kind)
		if roots == nil {
			roots = []string{}
		}
		effective[kind] = roots
	}

	out := configShowOutput{
		Home:           home,
		ConfigPath:     config.ConfigFilePath(home),
		Config:         cfg,
		EffectiveRoots: effective,
	}
	if opts.jsonOut {
		return a.writeJSON(out)
	}

	fmt.Fprintf(a.Stdout, "Home:        %s\n", out.Home)
	fmt.Fprintf(a.Stdout, "Config file: %s\n", out.ConfigPath)
	fmt.Fprintln(a.Stdout, "\nEffective Roots:")
	for _, kind := range domain.AllSourceKinds() {
		origin := "default"
		if len(cfg.CustomRoots[kind]) > 0 {
			origin = "custom"
		}
		fmt.Fprintf(a.Stdout, "  %s (%s):\n", kind, origin)
		for _, r := range effective[kind] {
			fmt.Fprintf(a.Stdout, "    - %s\n", r)
		}
	}
	fmt.Fprintln(a.Stdout, "\nExcluded Projects:")
	if len(cfg.ExcludedProjects) == 0 {
		fmt.Fprintln(a.Stdout, "  (none)")
	} else {
		for _, p := range cfg.ExcludedProjects {
			fmt.Fprintf(a.Stdout, "  - %s\n", p)
		}
	}
	return 0
}

func (a *App) runConfigMutateRoot(home string, opts globalOpts, rawKind, rawPath string, add bool) int {
	kind, err := parseSourceKind(rawKind)
	if err != nil {
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	normPath := config.NormalizePath(rawPath)
	if normPath == "" {
		fmt.Fprintln(a.Stderr, "error: root path must not be empty")
		return 1
	}

	cfg, err := config.Load(home)
	if err != nil {
		return a.failErr(err)
	}
	if cfg.CustomRoots == nil {
		cfg.CustomRoots = map[domain.SourceKind][]string{}
	}

	existing := cfg.CustomRoots[kind]
	changed := false
	if add {
		dup := false
		for _, r := range existing {
			if config.NormalizePath(r) == normPath {
				dup = true
				break
			}
		}
		if !dup {
			cfg.CustomRoots[kind] = append(existing, normPath)
			changed = true
		}
	} else {
		kept := make([]string, 0, len(existing))
		for _, r := range existing {
			if config.NormalizePath(r) == normPath {
				changed = true
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			delete(cfg.CustomRoots, kind)
		} else {
			cfg.CustomRoots[kind] = kept
		}
	}

	if err := config.Save(home, cfg); err != nil {
		return a.failErr(err)
	}
	if opts.jsonOut {
		return a.runConfigShow(home, opts)
	}
	if add {
		if changed {
			fmt.Fprintf(a.Stdout, "Added %s root: %s\n", kind, normPath)
		} else {
			fmt.Fprintf(a.Stdout, "Root already configured for %s: %s\n", kind, normPath)
		}
	} else {
		if changed {
			fmt.Fprintf(a.Stdout, "Removed %s root: %s\n", kind, normPath)
		} else {
			fmt.Fprintf(a.Stdout, "Root not present for %s: %s\n", kind, normPath)
		}
	}
	return 0
}

func (a *App) runConfigMutateExcluded(home string, opts globalOpts, rawPath string, add bool) int {
	normPath := config.NormalizePath(rawPath)
	if normPath == "" {
		fmt.Fprintln(a.Stderr, "error: project path must not be empty")
		return 1
	}

	cfg, err := config.Load(home)
	if err != nil {
		return a.failErr(err)
	}

	changed := false
	if add {
		dup := false
		for _, p := range cfg.ExcludedProjects {
			if config.NormalizePath(p) == normPath {
				dup = true
				break
			}
		}
		if !dup {
			cfg.ExcludedProjects = append(cfg.ExcludedProjects, normPath)
			changed = true
		}
	} else {
		kept := make([]string, 0, len(cfg.ExcludedProjects))
		for _, p := range cfg.ExcludedProjects {
			if config.NormalizePath(p) == normPath {
				changed = true
				continue
			}
			kept = append(kept, p)
		}
		cfg.ExcludedProjects = kept
	}

	if err := config.Save(home, cfg); err != nil {
		return a.failErr(err)
	}
	if opts.jsonOut {
		return a.runConfigShow(home, opts)
	}
	if add {
		if changed {
			fmt.Fprintf(a.Stdout, "Excluded project: %s\n", normPath)
		} else {
			fmt.Fprintf(a.Stdout, "Project already excluded: %s\n", normPath)
		}
	} else {
		if changed {
			fmt.Fprintf(a.Stdout, "Removed excluded project: %s\n", normPath)
		} else {
			fmt.Fprintf(a.Stdout, "Project not in excluded list: %s\n", normPath)
		}
	}
	return 0
}

func (a *App) printDeleteHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram delete <session-id> [options]

Delete an archived session. When the target has child subagents, deletion defaults to
RequireDecision (non-interactive runs exit 1 with actionable choices; interactive runs prompt).

Options:
  --detach-children   Delete target and retain child subagents as independent archived sessions
  --cascade-children  Recursively delete target and all descendant subagent sessions
  --no-prune          Do not prune orphan attachments after deleting the session
  --immediate         Reclaim unreferenced blobs immediately (protection window = 0)
  --interactive       Prompt for subagent delete policy when stdin is attached
  --home <dir>        Override ENGRAM_HOME directory
  --json              Output DeleteSessionOutcome as JSON on stdout
  -h, --help          Show help`)
}

func (a *App) printPruneHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram prune [options]

Reclaim unreferenced attachment blobs from the local vault under the archive writer lock.
By default, newly staged blobs within the safety protection window are preserved against concurrent extractions.

Options:
  --immediate      Bypass protection window (0s) for immediate orphan reclamation
  --home <dir>     Override ENGRAM_HOME directory
  --json           Output PruneOutcome as JSON on stdout
  -h, --help       Show help`)
}

func (a *App) printConfigHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram config <subcommand> [args] [options]

Subcommands:
  show                               Show current config and effective roots for all sources
  add-root <source-kind> <path>      Add a custom root (antigravity_desktop|antigravity_cli|zcode)
  remove-root <source-kind> <path>   Remove a custom root
  exclude-project <path>             Exclude a project directory (and subdirectories) from extraction
  unexclude-project <path>           Remove a project directory from exclusions

Options:
  --home <dir>     Override ENGRAM_HOME directory
  --json           Output JSON on stdout
  -h, --help       Show help`)
}
