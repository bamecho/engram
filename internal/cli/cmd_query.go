package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bamecho/engram/internal/domain"
)

func (a *App) runList(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	var (
		sourceRaw string
		project   string
		fromRaw   string
		toRaw     string
		title     string
		modeRaw   string
		hasSub    optionalBoolFlag
		hasComp   optionalBoolFlag
		hasMiss   optionalBoolFlag
		srcMiss   optionalBoolFlag
	)
	fs.StringVar(&sourceRaw, "source", "", "filter by source kind (antigravity_desktop|antigravity_cli|zcode)")
	fs.StringVar(&project, "project", "", "filter by project directory prefix")
	fs.StringVar(&fromRaw, "from", "", "filter sessions started at or after timestamp (RFC3339 or YYYY-MM-DD)")
	fs.StringVar(&toRaw, "to", "", "filter sessions started at or before timestamp (RFC3339 or YYYY-MM-DD)")
	fs.StringVar(&title, "title", "", "filter by title substring (case-insensitive)")
	fs.StringVar(&modeRaw, "mode", "", "filter by session mode (standard|side_chat)")
	fs.Var(&hasSub, "has-subagents", "filter by whether session has child subagents (=true|false)")
	fs.Var(&hasComp, "has-compactions", "filter by whether session has compactions (=true|false)")
	fs.Var(&hasMiss, "has-missing-attachments", "filter by whether session has missing attachments (=true|false)")
	fs.Var(&srcMiss, "source-missing", "filter by whether original source is missing (=true|false)")

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printListHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) > 0 {
		fmt.Fprintf(a.Stderr, "error: list does not accept positional arguments (got %q)\n", pos[0])
		return 1
	}

	filter := domain.SessionFilter{
		ProjectDir:            strings.TrimSpace(project),
		TitleQuery:            strings.TrimSpace(title),
		HasSubagents:          hasSub.Ptr(),
		HasCompactions:        hasComp.Ptr(),
		HasMissingAttachments: hasMiss.Ptr(),
		SourceMissing:         srcMiss.Ptr(),
	}

	if strings.TrimSpace(sourceRaw) != "" {
		sk, err := parseSourceKind(sourceRaw)
		if err != nil {
			fmt.Fprintf(a.Stderr, "error: %v\n", err)
			return 1
		}
		filter.SourceKind = &sk
	}
	if strings.TrimSpace(modeRaw) != "" {
		m := domain.SessionMode(strings.TrimSpace(modeRaw))
		if !m.Valid() {
			fmt.Fprintf(a.Stderr, "error: invalid mode %q (valid: standard, side_chat)\n", modeRaw)
			return 1
		}
		filter.Mode = &m
	}
	if strings.TrimSpace(fromRaw) != "" {
		t, err := parseFilterTime(fromRaw, false)
		if err != nil {
			fmt.Fprintf(a.Stderr, "error: invalid --from timestamp %q: %v\n", fromRaw, err)
			return 1
		}
		filter.From = &t
	}
	if strings.TrimSpace(toRaw) != "" {
		t, err := parseFilterTime(toRaw, true)
		if err != nil {
			fmt.Fprintf(a.Stderr, "error: invalid --to timestamp %q: %v\n", toRaw, err)
			return 1
		}
		filter.To = &t
	}
	if filter.From != nil && filter.To != nil && filter.From.After(*filter.To) {
		fmt.Fprintln(a.Stderr, "error: --from must not be after --to")
		return 1
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	store, _, err := a.openArchive(home, false)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	proj := newProjector(store)
	summaries, err := proj.List(ctx, filter)
	if err != nil {
		return a.failErr(err)
	}

	if opts.jsonOut {
		if summaries == nil {
			summaries = []domain.SessionSummary{}
		}
		return a.writeJSON(summaries)
	}

	if len(summaries) == 0 {
		fmt.Fprintln(a.Stdout, "(no sessions)")
		return 0
	}

	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSOURCE\tMODE\tSTATUS\tSTARTED\tSUBAGENTS\tCOMPACTS\tMISSING_ATT\tTITLE\tPROJECT")
	for _, s := range summaries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n",
			s.ID,
			s.SourceKind,
			formatSessionMode(s.Mode),
			formatSourceStatus(s.SourceStatus),
			s.StartedAt.UTC().Format(time.RFC3339),
			s.ChildSubagentCount,
			s.CompactionCount,
			s.MissingAttachmentCount,
			dashIfEmpty(singleLine(s.Title)),
			dashIfEmpty(s.ProjectDir),
		)
	}
	_ = tw.Flush()
	return 0
}

type attachmentInspectOutput struct {
	Attachment domain.SessionAttachment `json:"attachment"`
	Status     string                   `json:"status"`
	ByteSize   int                      `json:"byte_size,omitempty"`
	DataBase64 string                   `json:"data_base64,omitempty"`
	Reason     string                   `json:"reason,omitempty"`
}

func (a *App) runInspect(ctx context.Context, opts globalOpts, args []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	bindGlobalFlags(fs, &opts)

	var (
		viewRaw       string
		includeHidden bool
		headRaw       string
		attachmentID  string
	)
	fs.StringVar(&viewRaw, "view", "full", "projection view (full|model)")
	fs.BoolVar(&includeHidden, "include-hidden", false, "include hidden nodes in full timeline view")
	fs.StringVar(&headRaw, "head", "", "target branch head node ID")
	fs.StringVar(&attachmentID, "attachment", "", "read an archived attachment by attachment ID")

	pos, err := parseFlagsPermissive(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printInspectHelp(a.Stdout)
			return 0
		}
		fmt.Fprintf(a.Stderr, "error: %v\n", err)
		return 1
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(a.Stderr, "error: inspect requires exactly one <session-id> argument")
		return 1
	}

	var mode domain.ViewMode
	switch strings.ToLower(strings.TrimSpace(viewRaw)) {
	case "", "full", "full_timeline":
		mode = domain.FullTimelineView(includeHidden, domain.NodeID(strings.TrimSpace(headRaw)))
	case "model", "model_context":
		mode = domain.ModelContextView(domain.NodeID(strings.TrimSpace(headRaw)))
	default:
		fmt.Fprintf(a.Stderr, "error: invalid --view %q (valid: full, model)\n", viewRaw)
		return 1
	}

	home, err := a.resolveHome(opts)
	if err != nil {
		return a.failErr(err)
	}
	store, v, err := a.openArchive(home, false)
	if err != nil {
		return a.failErr(err)
	}
	defer store.Close()

	proj := newProjector(store)
	view, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: domain.SessionID(strings.TrimSpace(pos[0])),
		Mode:      mode,
	})
	if err != nil {
		return a.failErr(err)
	}

	if strings.TrimSpace(attachmentID) != "" {
		return a.runInspectAttachment(ctx, opts, v, view, domain.AttachmentID(strings.TrimSpace(attachmentID)))
	}

	if opts.jsonOut {
		return a.writeJSON(view)
	}

	a.renderInspectView(view, mode)
	return 0
}

func (a *App) runInspectAttachment(
	ctx context.Context,
	opts globalOpts,
	v domain.AttachmentVault,
	view *domain.InspectView,
	attID domain.AttachmentID,
) int {
	var found *domain.SessionAttachment
	for i := range view.Attachments {
		if view.Attachments[i].AttachmentID == attID {
			found = &view.Attachments[i]
			break
		}
	}
	if found == nil {
		fmt.Fprintf(a.Stderr, "error: attachment %q not found in session %s\n", attID, view.Session.ID)
		return 1
	}

	if found.State.Kind == domain.AttachmentStateMissingOnSource {
		if opts.jsonOut {
			return a.writeJSON(attachmentInspectOutput{
				Attachment: *found,
				Status:     "MissingOnSource",
				Reason:     found.State.Reason,
			})
		}
		fmt.Fprintf(a.Stderr, "attachment %s: MissingOnSource (%s)\n", found.AttachmentID, found.State.Reason)
		return 1
	}

	data, err := v.Read(ctx, found.State.ContentHash)
	if err != nil {
		return a.failErr(err)
	}
	if opts.jsonOut {
		return a.writeJSON(attachmentInspectOutput{
			Attachment: *found,
			Status:     "Archived",
			ByteSize:   len(data),
			DataBase64: base64.StdEncoding.EncodeToString(data),
		})
	}
	if _, err := a.Stdout.Write(data); err != nil {
		return a.failErr(err)
	}
	return 0
}

func (a *App) renderInspectView(view *domain.InspectView, mode domain.ViewMode) {
	s := view.Session
	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "ID:\t%s\n", s.ID)
	fmt.Fprintf(tw, "Source:\t%s\n", s.SourceKind)
	if s.Mode == domain.SessionModeSideChat {
		fmt.Fprintf(tw, "Mode:\t[SIDE_CHAT] side_chat\n")
	} else {
		fmt.Fprintf(tw, "Mode:\t%s\n", formatSessionMode(s.Mode))
	}
	fmt.Fprintf(tw, "Status:\t%s\n", formatSourceStatus(s.SourceStatus))
	fmt.Fprintf(tw, "Terminal:\t%s\n", s.TerminalStatus)
	fmt.Fprintf(tw, "Title:\t%s\n", dashIfEmpty(s.Title))
	fmt.Fprintf(tw, "Project:\t%s\n", dashIfEmpty(s.ProjectDir))
	fmt.Fprintf(tw, "Started:\t%s\n", s.StartedAt.UTC().Format(time.RFC3339))
	if s.EndedAt != nil {
		fmt.Fprintf(tw, "Ended:\t%s\n", s.EndedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(tw, "Parent:\t%s\n", formatParentStatus(view.ParentStatus))
	_ = tw.Flush()

	if len(view.ChildSubagents) > 0 {
		fmt.Fprintf(a.Stdout, "\nChild Subagents (%d):\n", len(view.ChildSubagents))
		ctw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(ctw, "  ID\tSTATUS\tSTARTED\tTITLE")
		for _, c := range view.ChildSubagents {
			fmt.Fprintf(ctw, "  %s\t%s\t%s\t%s\n",
				c.ID,
				formatSourceStatus(c.SourceStatus),
				c.StartedAt.UTC().Format(time.RFC3339),
				dashIfEmpty(singleLine(c.Title)),
			)
		}
		_ = ctw.Flush()
	}

	if len(view.BranchPoints) > 0 {
		fmt.Fprintf(a.Stdout, "\nBranch Points (%d):\n", len(view.BranchPoints))
		for _, bp := range view.BranchPoints {
			heads := make([]string, len(bp.BranchHeadIDs))
			for i, h := range bp.BranchHeadIDs {
				heads[i] = string(h)
			}
			fmt.Fprintf(a.Stdout, "  fork=%s -> heads=[%s]\n", bp.ForkNodeID, strings.Join(heads, ", "))
		}
	}

	fmt.Fprintln(a.Stdout, "\nUsage:")
	utw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(utw, "  SCOPE\tINPUT\tOUTPUT\tCACHE_READ\tCACHE_WRITE\tREASONING")
	writeUsageRow(utw, "ActiveBranch", view.Usage.ActiveBranch)
	writeUsageRow(utw, "FullTree", view.Usage.FullTree)
	subLabel := "SubagentsRollup"
	if view.Usage.MissingSubagentCount > 0 {
		subLabel = fmt.Sprintf("SubagentsRollup (missing=%d)", view.Usage.MissingSubagentCount)
	}
	writeUsageRow(utw, subLabel, view.Usage.SubagentsRollup)
	_ = utw.Flush()

	if len(view.Attachments) > 0 {
		fmt.Fprintf(a.Stdout, "\nAttachments (%d):\n", len(view.Attachments))
		atw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(atw, "  ID\tNODE\tMEDIA_TYPE\tNAME\tSTATUS\tDETAILS")
		for _, att := range view.Attachments {
			status := "Archived"
			details := fmt.Sprintf("%d B  sha256:%s", att.State.ByteSize, att.State.ContentHash)
			if att.State.Kind == domain.AttachmentStateMissingOnSource {
				status = "MissingOnSource"
				details = att.State.Reason
			}
			fmt.Fprintf(atw, "  %s\t%s\t%s\t%s\t%s\t%s\n",
				att.AttachmentID,
				att.NodeID,
				att.MediaType,
				dashIfEmpty(att.OriginalName),
				status,
				details,
			)
		}
		_ = atw.Flush()
	}

	viewLabel := "FullTimeline"
	if mode.Kind == domain.ViewModeModelContext {
		viewLabel = "ModelContext"
	} else if mode.IncludeHidden {
		viewLabel = "FullTimeline (include-hidden)"
	}
	if mode.TargetHeadID != "" {
		viewLabel += fmt.Sprintf(" head=%s", mode.TargetHeadID)
	}

	fmt.Fprintf(a.Stdout, "\nItems [%s] (%d):\n", viewLabel, len(view.Items))
	for i, item := range view.Items {
		renderProjectedItem(a.Stdout, i+1, item)
	}
}

func writeUsageRow(w io.Writer, label string, u domain.TokenUsage) {
	fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\t%d\n",
		label, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.ReasoningTokens)
}

func renderProjectedItem(w io.Writer, idx int, item domain.ProjectedItem) {
	switch item.Kind {
	case domain.ProjectedItemCompactionSummary:
		fmt.Fprintf(w, "\n[%d] %s COMPACTION_SUMMARY (first_kept=%s)\n%s\n",
			idx, item.NodeID, item.FirstKeptNodeID, item.Summary)
	case domain.ProjectedItemEditedNode:
		fmt.Fprintf(w, "\n[%d] %s EDITED\n%s\n", idx, item.NodeID, item.Content)
	case domain.ProjectedItemOriginalNode:
		if item.Node == nil {
			fmt.Fprintf(w, "\n[%d] %s (nil node)\n", idx, item.NodeID)
			return
		}
		renderNode(w, idx, *item.Node)
	}
}

func renderNode(w io.Writer, idx int, n domain.Node) {
	var tags []string
	if n.Visibility == domain.VisibilityHidden {
		tags = append(tags, "hidden")
	}
	if !n.InModelContext {
		tags = append(tags, "!model_ctx")
	}
	if n.CreatedAt != nil {
		tags = append(tags, n.CreatedAt.UTC().Format(time.RFC3339))
	}
	if n.ContextCues != nil {
		if n.ContextCues.WorkingDir != "" {
			tags = append(tags, "cwd="+n.ContextCues.WorkingDir)
		}
		if n.ContextCues.GitBranch != "" {
			tags = append(tags, "branch="+n.ContextCues.GitBranch)
		}
	}

	kind := string(n.Payload.PayloadKind())
	header := fmt.Sprintf("[%d] %s %s", idx, n.ID, strings.ToUpper(kind))
	if len(tags) > 0 {
		header += " (" + strings.Join(tags, ", ") + ")"
	}
	fmt.Fprintf(w, "\n%s\n", header)

	switch p := n.Payload.(type) {
	case *domain.UserPayload:
		switch p.Input.Kind {
		case domain.UserInputPrompt:
			if p.Input.Text != "" {
				fmt.Fprintln(w, p.Input.Text)
			}
		case domain.UserInputDirectCommand:
			fmt.Fprintf(w, "$ %s\n", p.Input.Command)
			if p.Input.Output != "" {
				fmt.Fprintln(w, p.Input.Output)
			}
			if p.Input.ExitCode != nil {
				fmt.Fprintf(w, "exit_code=%d\n", *p.Input.ExitCode)
			}
		}
		if len(p.AttachmentIDs) > 0 {
			ids := make([]string, len(p.AttachmentIDs))
			for i, id := range p.AttachmentIDs {
				ids[i] = string(id)
			}
			fmt.Fprintf(w, "attachments: [%s]\n", strings.Join(ids, ", "))
		}
		if len(p.ReferencedFiles) > 0 {
			for _, ref := range p.ReferencedFiles {
				fmt.Fprintf(w, "referenced_file: name=%s path=%s media=%s\n",
					dashIfEmpty(ref.Filename), dashIfEmpty(ref.Path), dashIfEmpty(string(ref.MediaType)))
			}
		}

	case *domain.AssistantPayload:
		var meta []string
		if p.Model != nil {
			m := p.Model.ModelID
			if p.Model.Provider != "" {
				m = p.Model.Provider + "/" + m
			}
			if p.Model.Variant != "" {
				m += " [" + p.Model.Variant + "]"
			}
			meta = append(meta, "model="+m)
		}
		if p.StopReason != nil {
			sr := string(p.StopReason.Kind)
			if p.StopReason.Label != "" {
				sr += ":" + p.StopReason.Label
			}
			meta = append(meta, "stop="+sr)
		}
		if p.DurationMs != nil {
			meta = append(meta, fmt.Sprintf("duration=%dms", *p.DurationMs))
		}
		if p.Usage != nil {
			meta = append(meta, formatInlineUsage(*p.Usage))
		}
		if len(meta) > 0 {
			fmt.Fprintf(w, "meta: %s\n", strings.Join(meta, "  "))
		}
		for _, b := range p.Blocks {
			switch b.Kind {
			case domain.AssistantBlockThinking:
				fmt.Fprintf(w, "[thinking]\n%s\n", b.Text)
			case domain.AssistantBlockText:
				fmt.Fprintln(w, b.Text)
			case domain.AssistantBlockToolCall:
				fmt.Fprintf(w, "[tool_call id=%s name=%s] %s\n", b.CallID, b.ToolName, b.ArgumentsRaw)
			}
		}

	case *domain.ToolResultPayload:
		outcome := string(p.Outcome.Kind)
		if p.Outcome.ErrorSummary != "" {
			outcome += ": " + p.Outcome.ErrorSummary
		}
		fmt.Fprintf(w, "tool_call=%s tool=%s outcome=%s\n", p.ToolCallID, dashIfEmpty(p.ToolName), outcome)
		if len(p.AffectedPaths) > 0 {
			fmt.Fprintf(w, "affected_paths: [%s]\n", strings.Join(p.AffectedPaths, ", "))
		}
		if len(p.AttachmentIDs) > 0 {
			ids := make([]string, len(p.AttachmentIDs))
			for i, id := range p.AttachmentIDs {
				ids[i] = string(id)
			}
			fmt.Fprintf(w, "attachments: [%s]\n", strings.Join(ids, ", "))
		}
		if p.NestedUsage != nil {
			fmt.Fprintf(w, "nested_usage: %s\n", formatInlineUsage(*p.NestedUsage))
		}
		if p.OutputText != "" {
			fmt.Fprintln(w, p.OutputText)
		}

	case *domain.CompactPayload:
		fmt.Fprintf(w, "first_kept=%s", p.FirstKeptNodeID)
		if p.Usage != nil {
			fmt.Fprintf(w, "  %s", formatInlineUsage(*p.Usage))
		}
		fmt.Fprintln(w)
		if p.Summary != "" {
			fmt.Fprintln(w, p.Summary)
		}

	case *domain.BranchSummaryPayload:
		fmt.Fprintf(w, "from_node=%s", p.FromNodeID)
		if p.Usage != nil {
			fmt.Fprintf(w, "  %s", formatInlineUsage(*p.Usage))
		}
		fmt.Fprintln(w)
		if p.Summary != "" {
			fmt.Fprintln(w, p.Summary)
		}

	case *domain.ContextEditPayload:
		if p.Operation.Kind == domain.EditOperationOmit {
			fmt.Fprintf(w, "target=%s op=omit\n", p.TargetNodeID)
		} else {
			fmt.Fprintf(w, "target=%s op=replace\n%s\n", p.TargetNodeID, p.Operation.Content)
		}

	case *domain.SystemPayload:
		fmt.Fprintf(w, "event=%s", p.Kind)
		if p.Usage != nil {
			fmt.Fprintf(w, "  %s", formatInlineUsage(*p.Usage))
		}
		fmt.Fprintln(w)
		if p.Content != "" {
			fmt.Fprintln(w, p.Content)
		}
	}
}

func formatInlineUsage(u domain.TokenUsage) string {
	return fmt.Sprintf("tokens(in=%d out=%d cache_r=%d cache_w=%d reason=%d)",
		u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.ReasoningTokens)
}

func formatSourceStatus(s domain.SourceStatus) string {
	switch s {
	case domain.SourceStatusOnline:
		return "Online"
	case domain.SourceStatusMissing:
		return "Missing"
	default:
		return string(s)
	}
}

func formatSessionMode(m domain.SessionMode) string {
	if m == "" {
		return string(domain.SessionModeStandard)
	}
	return string(m)
}

func formatParentStatus(ps domain.ParentLinkStatus) string {
	switch ps.Kind {
	case domain.ParentLinkNotSubagent:
		return "NotSubagent"
	case domain.ParentLinkLinked:
		return fmt.Sprintf("Linked (%s)", ps.ParentID)
	case domain.ParentLinkMissing:
		return fmt.Sprintf("ParentMissing (expected %s)", ps.ExpectedParentID)
	default:
		return string(ps.Kind)
	}
}

func parseFilterTime(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if d, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 999999999, time.UTC), nil
		}
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or YYYY-MM-DD")
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}

func (a *App) printListHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram list [options]

List archived sessions ordered by start time descending.

Options:
  --source <kind>                Filter by source (antigravity_desktop|antigravity_cli|zcode)
  --project <dir>                Filter by project directory prefix
  --from <time>                  Sessions started at/after RFC3339 or YYYY-MM-DD (UTC)
  --to <time>                    Sessions started at/before RFC3339 or YYYY-MM-DD (UTC)
  --title <query>                Case-insensitive title substring match
  --mode <standard|side_chat>    Filter by session mode
  --has-subagents[=bool]         Filter sessions with/without child subagents
  --has-compactions[=bool]       Filter sessions with/without compaction nodes
  --has-missing-attachments[=bool] Filter sessions with/without missing attachments
  --source-missing[=bool]        Filter sessions whose original source is missing/online
  --home <dir>                   Override ENGRAM_HOME directory
  --json                         Output JSON array of SessionSummary on stdout
  -h, --help                     Show help`)
}

func (a *App) printInspectHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  engram inspect <session-id> [options]

Inspect an archived session in full timeline or model context view, including branch points,
3-scope token usage, parent/child subagent links, and attachment states.

Options:
  --view <full|model>         View mode (default: full)
  --include-hidden            Include hidden nodes when using --view full
  --head <node-id>            Project path ending at a specific branch head node
  --attachment <id>           Read raw bytes of an archived attachment (or JSON metadata with --json)
  --home <dir>                Override ENGRAM_HOME directory
  --json                      Output InspectView as JSON on stdout
  -h, --help                  Show help`)
}
