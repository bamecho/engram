package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

func (a *App) runExtract(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("extract", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	var (
		sourceRaw string
		pathRaw   string
		force     bool
	)
	fs.StringVar(&sourceRaw, "source", "", "extract only a specific source (antigravity_desktop|antigravity_cli|zcode)")
	fs.StringVar(&pathRaw, "path", "", "extract a targeted file or directory path")
	fs.BoolVar(&force, "force", false, "force rebuild of online sessions even if fingerprint is unchanged")

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printExtractHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) > 0 {
		fmt.Fprintf(a.Stderr, "error: extract does not accept positional arguments (got %q; use --path for targeted extraction)\n", pos[0])
		return 1
	}

	var scope domain.ExtractScope
	var sourceKind domain.SourceKind
	if strings.TrimSpace(sourceRaw) != "" {
		sourceKind, err = parseSourceKind(sourceRaw)
		if err != nil {
			fmt.Fprintf(a.Stderr, "error: %v\n", err)
			return 1
		}
	}

	switch {
	case strings.TrimSpace(pathRaw) != "":
		scope = domain.TargetedPathScope(sourceKind, pathRaw)
	case sourceKind != "":
		scope = domain.BySourceScope(sourceKind)
	default:
		scope = domain.AllConfiguredScope()
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	cfg, err := config.Load(home)
	if err != nil {
		return a.failErr(err)
	}

	store, v, err := a.openArchive(home, false)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	engine := newIngestionEngine(store, v)
	report, err := engine.Extract(ctx, domain.ExtractCommand{
		Scope:  scope,
		Config: cfg,
		Force:  force,
	})
	if err != nil {
		return a.failErr(err)
	}

	if opts.jsonOut {
		return a.writeJSON(report)
	}
	a.renderExtractReport(report)
	return 0
}

func (a *App) renderExtractReport(report domain.ExtractReport) {
	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "Added:\t%d\n", report.Added)
	fmt.Fprintf(tw, "Updated:\t%d\n", report.Updated)
	fmt.Fprintf(tw, "Skipped:\t%d\n", report.Skipped)
	fmt.Fprintf(tw, "Ignored:\t%d\n", report.Ignored)
	fmt.Fprintf(tw, "Marked Missing:\t%d\n", report.MarkedMissing)
	fmt.Fprintf(tw, "Failed:\t%d\n", len(report.Failed))
	fmt.Fprintf(tw, "Warnings:\t%d\n", len(report.Warnings))
	_ = tw.Flush()

	if len(report.Failed) > 0 {
		fmt.Fprintf(a.Stderr, "\nFailed (%d):\n", len(report.Failed))
		for _, item := range report.Failed {
			if item.RawSessionID != "" {
				fmt.Fprintf(a.Stderr, "  [FAIL] %s (raw_id=%s): %s\n", item.SourcePath, item.RawSessionID, item.Reason)
			} else {
				fmt.Fprintf(a.Stderr, "  [FAIL] %s: %s\n", item.SourcePath, item.Reason)
			}
		}
	}

	if len(report.Warnings) > 0 {
		fmt.Fprintf(a.Stderr, "\nWarnings (%d):\n", len(report.Warnings))
		for _, w := range report.Warnings {
			if w.OriginalPath != "" {
				fmt.Fprintf(a.Stderr, "  [WARN] session=%s node=%s path=%s: %s\n", w.SessionID, w.NodeID, w.OriginalPath, w.Reason)
			} else {
				fmt.Fprintf(a.Stderr, "  [WARN] session=%s node=%s: %s\n", w.SessionID, w.NodeID, w.Reason)
			}
		}
	}
}

func (a *App) runReextract(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("reextract", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printReextractHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(a.Stderr, "error: reextract requires exactly one <session-id> argument")
		return 1
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	cfg, err := config.Load(home)
	if err != nil {
		return a.failErr(err)
	}

	store, v, err := a.openArchive(home, false)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	engine := newIngestionEngine(store, v)
	outcome, err := engine.ForceReextract(ctx, domain.ForceReextractCommand{
		SessionID: domain.SessionID(strings.TrimSpace(pos[0])),
		Config:    cfg,
	})
	if err != nil {
		return a.failErr(err)
	}

	if opts.jsonOut {
		return a.writeJSON(outcome)
	}
	fmt.Fprintf(a.Stdout, "Re-extracted session %s (outcome: %s)\n", outcome.SessionID, outcome.Kind)
	return 0
}

func (a *App) printExtractHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram extract [options]

Discover and archive sessions from all configured roots, a specific source, or a targeted path.

Options:
  --source <kind>  Limit extraction to one source (antigravity_desktop|antigravity_cli|zcode)
  --path <path>    Extract a specific file or directory without reconciling other archived sessions
  --force          Force rebuild of online sessions even if content fingerprint is unchanged
  --home <dir>     Override ENGRAM_HOME directory
  --json           Output ExtractReport as JSON on stdout
  -h, --help       Show help

Exit codes:
  0  Extraction run completed (isolated per-item failures and missing-attachment warnings are reported without aborting the batch)
  1  Fatal error (invalid flags, unreadable config, archive write lock busy, or canceled context)`)
}

func (a *App) printReextractHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram reextract <session-id> [options]

Force re-extraction of a single archived session when its original source is still online.
If the source is missing or truncated below the archived fidelity, the existing archive is kept untouched.

Options:
  --home <dir>     Override ENGRAM_HOME directory
  --json           Output UpsertOutcome as JSON on stdout
  -h, --help       Show help`)
}
