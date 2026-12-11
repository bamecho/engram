package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/bamecho/engram/internal/adapter/antigravity"
	"github.com/bamecho/engram/internal/adapter/zcode"
	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/ingestion"
	"github.com/bamecho/engram/internal/projector"
	"github.com/bamecho/engram/internal/vault"
)

type App struct {
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	HomeOverride string
	Interactive  bool
}

func NewApp(stdin io.Reader, stdout, stderr io.Writer) *App {
	interactive := false
	if f, ok := stdin.(*os.File); ok {
		if info, err := f.Stat(); err == nil && (info.Mode()&os.ModeCharDevice) != 0 {
			interactive = true
		}
	}
	return &App{
		Stdin:       stdin,
		Stdout:      stdout,
		Stderr:      stderr,
		Interactive: interactive,
	}
}

type globalOpts struct {
	home        string
	jsonOut     bool
	interactive bool
}

func (a *App) Run(ctx context.Context, args []string) int {
	a.ensureStreams()

	opts := globalOpts{
		home:        a.HomeOverride,
		interactive: a.Interactive,
	}

	cmd, rest, showHelp, err := splitGlobalArgs(args, &opts)
	if err != nil {
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		fmt.Fprintln(a.Stderr, "run 'engram --help' for usage")
		return 1
	}
	if showHelp || cmd == "" {
		a.printRootHelp(a.Stdout)
		return 0
	}

	switch cmd {
	case "help":
		if len(rest) == 0 {
			a.printRootHelp(a.Stdout)
			return 0
		}
		return a.runHelp(rest[0])
	case "extract":
		return a.runExtract(ctx, opts, rest)
	case "reextract":
		return a.runReextract(ctx, opts, rest)
	case "list":
		return a.runList(ctx, opts, rest)
	case "inspect":
		return a.runInspect(ctx, opts, rest)
	case "delete":
		return a.runDelete(ctx, opts, rest)
	case "prune":
		return a.runPrune(ctx, opts, rest)
	case "config":
		return a.runConfig(ctx, opts, rest)
	default:
		fmt.Fprintf(a.Stderr, "error: unknown command %q\n", cmd)
		fmt.Fprintln(a.Stderr, "run 'engram --help' for usage")
		return 1
	}
}

func (a *App) ensureStreams() {
	if a.Stdin == nil {
		a.Stdin = strings.NewReader("")
	}
	if a.Stdout == nil {
		a.Stdout = io.Discard
	}
	if a.Stderr == nil {
		a.Stderr = io.Discard
	}
}

func (a *App) resolveHome(opts globalOpts) (string, error) {
	if raw := strings.TrimSpace(opts.home); raw != "" {
		return config.ExpandPath(raw)
	}
	if raw := strings.TrimSpace(a.HomeOverride); raw != "" {
		return config.ExpandPath(raw)
	}
	return config.EngramHome()
}

func (a *App) openArchive(home string, immediatePrune bool) (*archive.Store, *vault.Vault, error) {
	var vaultOpts []vault.Option
	if immediatePrune {
		vaultOpts = append(vaultOpts, vault.WithProtectionWindow(0))
	}
	v, err := vault.New(config.BlobsDir(home), vaultOpts...)
	if err != nil {
		return nil, nil, err
	}
	store, err := archive.Open(config.ArchiveDBPath(home), v)
	if err != nil {
		return nil, nil, err
	}
	return store, v, nil
}

func newIngestionEngine(store domain.SessionArchive, v domain.AttachmentVault) *ingestion.Engine {
	return ingestion.New(
		store,
		v,
		antigravity.NewDesktop(),
		antigravity.NewCLI(),
		zcode.New(),
	)
}

func newProjector(store domain.SessionArchive) *projector.Projector {
	return projector.New(store)
}

func (a *App) writeJSON(v any) int {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(a.Stderr, "error: encode json: %v\n", err)
		return 1
	}
	return 0
}

func (a *App) failErr(err error) int {
	fmt.Fprintf(a.Stderr, "error: %s\n", formatActionableError(err))
	return 1
}

func formatActionableError(err error) string {
	switch {
	case errors.Is(err, domain.ErrArchiveWriteLockBusy):
		return fmt.Sprintf("%v (another engram write process may be running; retry shortly)", err)
	case errors.Is(err, domain.ErrSessionNotFound):
		return fmt.Sprintf("%v (run 'engram list' to check archived session IDs)", err)
	case errors.Is(err, domain.ErrTargetHeadNotFound):
		return fmt.Sprintf("%v (check branch heads with 'engram inspect <session-id>')", err)
	case errors.Is(err, domain.ErrSourceMissing):
		return fmt.Sprintf("%v (original agent source is offline or removed; existing archive kept unchanged)", err)
	case errors.Is(err, domain.ErrFidelityDowngradeBlocked):
		return fmt.Sprintf("%v (refusing to overwrite full archive with truncated source)", err)
	default:
		return err.Error()
	}
}

func splitGlobalArgs(args []string, opts *globalOpts) (cmd string, rest []string, showHelp bool, err error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return arg, args[i+1:], false, nil
		}
		switch {
		case arg == "-h" || arg == "--help":
			return "", nil, true, nil
		case arg == "--json":
			opts.jsonOut = true
		case strings.HasPrefix(arg, "--json="):
			b, parseErr := strconv.ParseBool(strings.TrimPrefix(arg, "--json="))
			if parseErr != nil {
				return "", nil, false, fmt.Errorf("invalid --json value: %w", parseErr)
			}
			opts.jsonOut = b
		case arg == "--interactive":
			opts.interactive = true
		case strings.HasPrefix(arg, "--interactive="):
			b, parseErr := strconv.ParseBool(strings.TrimPrefix(arg, "--interactive="))
			if parseErr != nil {
				return "", nil, false, fmt.Errorf("invalid --interactive value: %w", parseErr)
			}
			opts.interactive = b
		case arg == "--home":
			if i+1 >= len(args) {
				return "", nil, false, fmt.Errorf("flag --home requires a directory value")
			}
			i++
			opts.home = args[i]
		case strings.HasPrefix(arg, "--home="):
			opts.home = strings.TrimPrefix(arg, "--home=")
		default:
			return "", nil, false, fmt.Errorf("unknown global flag %q", arg)
		}
		i++
	}
	if i < len(args) {
		return args[i], args[i+1:], false, nil
	}
	return "", nil, false, nil
}

func bindGlobalFlags(fs *flag.FlagSet, opts *globalOpts) {
	fs.StringVar(&opts.home, "home", opts.home, "override ENGRAM_HOME directory")
	fs.BoolVar(&opts.jsonOut, "json", opts.jsonOut, "output machine-readable JSON")
	fs.BoolVar(&opts.interactive, "interactive", opts.interactive, "enable interactive confirmation prompts")
}

// parseFlagsPermissive allows flags to appear before or after positional arguments.
func parseFlagsPermissive(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var flagArgs []string
	var posArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posArgs = append(posArgs, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		if strings.Contains(arg, "=") {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if name == "h" || name == "help" {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

type optionalBoolFlag struct {
	set bool
	val bool
}

func (f *optionalBoolFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.FormatBool(f.val)
}

func (f *optionalBoolFlag) Set(s string) error {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	f.set = true
	f.val = b
	return nil
}

func (f *optionalBoolFlag) IsBoolFlag() bool {
	return true
}

func (f *optionalBoolFlag) Ptr() *bool {
	if !f.set {
		return nil
	}
	v := f.val
	return &v
}

func parseSourceKind(raw string) (domain.SourceKind, error) {
	k := domain.SourceKind(strings.TrimSpace(raw))
	if !k.Valid() {
		return "", fmt.Errorf("invalid source kind %q (valid: antigravity_desktop, antigravity_cli, zcode)", raw)
	}
	return k, nil
}

func (a *App) runHelp(topic string) int {
	switch topic {
	case "extract":
		a.printExtractHelp(a.Stdout)
	case "reextract":
		a.printReextractHelp(a.Stdout)
	case "list":
		a.printListHelp(a.Stdout)
	case "inspect":
		a.printInspectHelp(a.Stdout)
	case "delete":
		a.printDeleteHelp(a.Stdout)
	case "prune":
		a.printPruneHelp(a.Stdout)
	case "config":
		a.printConfigHelp(a.Stdout)
	default:
		fmt.Fprintf(a.Stderr, "error: unknown help topic %q\n", topic)
		return 1
	}
	return 0
}

func (a *App) printRootHelp(w io.Writer) {
	fmt.Fprintln(w, `engram - local-first AI agent session extraction and inspection

Usage:
  engram [global options] <command> [command options]

Commands:
  extract    Discover and archive sessions from configured sources or a target path
  reextract  Force re-extraction of a single archived session when its source is online
  list       List archived sessions with optional filters
  inspect    Inspect a session in full timeline or model context view
  delete     Delete an archived session (with child subagent safety policy)
  prune      Reclaim unreferenced attachment blobs from the local vault
  config     View or modify source roots and excluded projects
  help       Show help for a command

Global Options:
  --home <dir>     Override ENGRAM_HOME directory (default: ~/.engram)
  --json           Emit machine-readable JSON on stdout
  --interactive    Allow interactive confirmation prompts
  -h, --help       Show help`)
}
