package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/cli"
	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/vault"
)

type cliRunResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(t *testing.T, home string, interactive bool, stdin string, args ...string) cliRunResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &cli.App{
		Stdin:        strings.NewReader(stdin),
		Stdout:       &stdout,
		Stderr:       &stderr,
		HomeOverride: home,
		Interactive:  interactive,
	}
	code := app.Run(context.Background(), args)
	return cliRunResult{
		code:   code,
		stdout: stdout.String(),
		stderr: stderr.String(),
	}
}

func newIsolatedHome(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	home := filepath.Join(t.TempDir(), "engram-home")
	return home
}

func TestCLIHelpAndUnknownCommands(t *testing.T) {
	home := newIsolatedHome(t)

	for _, args := range [][]string{
		{},
		{"--help"},
		{"-h"},
		{"help"},
		{"help", "extract"},
		{"help", "reextract"},
		{"help", "list"},
		{"help", "inspect"},
		{"help", "delete"},
		{"help", "prune"},
		{"help", "config"},
		{"extract", "--help"},
		{"reextract", "--help"},
		{"list", "--help"},
		{"inspect", "--help"},
		{"delete", "--help"},
		{"prune", "--help"},
		{"config", "--help"},
		{"config", "show", "--help"},
	} {
		res := runCLI(t, home, false, "", args...)
		if res.code != 0 {
			t.Fatalf("args %v: exit=%d stderr=%q", args, res.code, res.stderr)
		}
		if !strings.Contains(res.stdout, "Usage:") {
			t.Fatalf("args %v: expected Usage in stdout, got %q", args, res.stdout)
		}
	}

	// Unknown command & flags exit 1 with stderr diagnostics.
	badCases := [][]string{
		{"bogus"},
		{"--bogus-global", "list"},
		{"help", "unknown-topic"},
		{"extract", "--source", "invalid_source"},
		{"extract", "unexpected-positional"},
		{"reextract"},
		{"inspect"},
		{"inspect", "abc", "--view", "invalid"},
		{"list", "--mode", "invalid"},
		{"list", "--from", "not-a-date"},
		{"list", "--from", "2026-04-02", "--to", "2026-04-01"},
		{"delete"},
		{"delete", "abc", "--detach-children", "--cascade-children"},
		{"prune", "extra"},
		{"config", "unknown"},
		{"config", "add-root", "zcode"},
		{"config", "add-root", "bad_source", "/tmp/a"},
		{"config", "exclude-project"},
	}
	for _, args := range badCases {
		res := runCLI(t, home, false, "", args...)
		if res.code == 0 {
			t.Fatalf("args %v: expected non-zero exit, got 0 (stdout=%q)", args, res.stdout)
		}
		if !strings.Contains(res.stderr, "error:") {
			t.Fatalf("args %v: expected error message on stderr, got %q", args, res.stderr)
		}
	}
}

func TestCLIConfigCommands(t *testing.T) {
	home := newIsolatedHome(t)
	customZCode := filepath.Join(t.TempDir(), "zcode", "db.sqlite")
	customAG := filepath.Join(t.TempDir(), "ag-desktop")
	exclProj := filepath.Join(t.TempDir(), "secret-project")

	// Show default config.
	res := runCLI(t, home, false, "", "config", "show")
	if res.code != 0 || !strings.Contains(res.stdout, "antigravity_desktop (default)") {
		t.Fatalf("config show default failed: code=%d out=%q err=%q", res.code, res.stdout, res.stderr)
	}

	// Add roots (including duplicate check) and exclude project.
	res = runCLI(t, home, false, "", "config", "add-root", "zcode", customZCode)
	if res.code != 0 || !strings.Contains(res.stdout, "Added zcode root:") {
		t.Fatalf("add-root zcode failed: %+v", res)
	}
	res = runCLI(t, home, false, "", "config", "add-root", "zcode", customZCode)
	if res.code != 0 || !strings.Contains(res.stdout, "already configured") {
		t.Fatalf("duplicate add-root zcode failed: %+v", res)
	}
	res = runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", customAG)
	if res.code != 0 {
		t.Fatalf("add-root antigravity_desktop failed: %+v", res)
	}
	res = runCLI(t, home, false, "", "config", "exclude-project", exclProj)
	if res.code != 0 || !strings.Contains(res.stdout, "Excluded project:") {
		t.Fatalf("exclude-project failed: %+v", res)
	}

	// Verify config show --json (with --home passed via CLI flag instead of HomeOverride).
	var stdout, stderr bytes.Buffer
	app := &cli.App{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr}
	code := app.Run(context.Background(), []string{"--home", home, "config", "show", "--json"})
	if code != 0 {
		t.Fatalf("config show --json failed: code=%d err=%q", code, stderr.String())
	}
	var shown struct {
		Home           string                         `json:"home"`
		ConfigPath     string                         `json:"config_path"`
		Config         domain.SourceConfig            `json:"config"`
		EffectiveRoots map[domain.SourceKind][]string `json:"effective_roots"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &shown); err != nil {
		t.Fatalf("unmarshal config show json: %v (raw=%q)", err, stdout.String())
	}
	if shown.Home != config.NormalizePath(home) {
		t.Fatalf("shown home=%q want=%q", shown.Home, config.NormalizePath(home))
	}
	if len(shown.Config.CustomRoots[domain.SourceKindZCode]) != 1 || shown.Config.CustomRoots[domain.SourceKindZCode][0] != customZCode {
		t.Fatalf("unexpected zcode custom roots: %+v", shown.Config.CustomRoots)
	}
	if len(shown.EffectiveRoots[domain.SourceKindAntigravityDesktop]) != 1 || shown.EffectiveRoots[domain.SourceKindAntigravityDesktop][0] != customAG {
		t.Fatalf("unexpected effective roots: %+v", shown.EffectiveRoots)
	}
	if len(shown.Config.ExcludedProjects) != 1 || shown.Config.ExcludedProjects[0] != exclProj {
		t.Fatalf("unexpected excluded projects: %+v", shown.Config.ExcludedProjects)
	}

	// Remove root & unexclude project.
	res = runCLI(t, home, false, "", "config", "remove-root", "zcode", customZCode)
	if res.code != 0 || !strings.Contains(res.stdout, "Removed zcode root:") {
		t.Fatalf("remove-root failed: %+v", res)
	}
	res = runCLI(t, home, false, "", "config", "unexclude-project", exclProj)
	if res.code != 0 || !strings.Contains(res.stdout, "Removed excluded project:") {
		t.Fatalf("unexclude-project failed: %+v", res)
	}

	cfg, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if len(cfg.CustomRoots[domain.SourceKindZCode]) != 0 || len(cfg.ExcludedProjects) != 0 {
		t.Fatalf("expected removed entries gone, got %+v", cfg)
	}
}

func TestCLIListFiltersInspectAllPayloadsAndAttachments(t *testing.T) {
	home := newIsolatedHome(t)
	ctx := context.Background()

	// Empty list -> (no sessions) in human mode and [] in JSON mode.
	res := runCLI(t, home, false, "", "list")
	if res.code != 0 || strings.TrimSpace(res.stdout) != "(no sessions)" {
		t.Fatalf("empty list human failed: %+v", res)
	}
	res = runCLI(t, home, false, "", "list", "--json")
	if res.code != 0 || strings.TrimSpace(res.stdout) != "[]" {
		t.Fatalf("empty list json failed: %+v", res)
	}

	// Seed rich canonical sessions directly into archive to test all list filters, all 7 payloads,
	// branch points, context edits, attachments, and human + JSON inspect output.
	v, err := vault.New(config.BlobsDir(home), vault.WithProtectionWindow(0))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	store, err := archive.Open(config.ArchiveDBPath(home), v)
	if err != nil {
		t.Fatalf("archive.Open: %v", err)
	}

	imgData := []byte("PNG-BYTES-OFFLINE-TEST")
	attOK, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-1",
		NodeID:       "n1",
		OriginalPath: "/src/shot.png",
		Source:       domain.InlineAttachmentSource(imgData, "image/png", "shot.png"),
	})
	if err != nil {
		t.Fatalf("archive att-1: %v", err)
	}
	attMiss, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-2",
		NodeID:       "n1",
		OriginalPath: "/src/gone.png",
		Source:       domain.UnresolvedAttachmentSource("source file vanished", "image/png", "gone.png"),
	})
	if err != nil {
		t.Fatalf("archive att-2: %v", err)
	}

	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
	exitCode0 := 0
	dur := int64(320)

	mainDraft := domain.ExtractedSessionDraft{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindZCode,
			ScopeKey:   "/scope/zcode",
			SourcePath: "/scope/zcode",
		},
		RawSessionID:   "raw-main",
		Title:          "Alpha Architecture Review",
		ProjectDir:     "/repo/alpha",
		StartedAt:      t1,
		EndedAt:        &t1,
		TerminalStatus: domain.TerminalStatusCompleted,
		Identity:       domain.PrimaryIdentity(),
		Origin:         domain.DirectOrigin(),
		Mode:           domain.SessionModeStandard,
		RootNodeID:     "n1",
		ActiveHeadID:   "n8",
		Fingerprint:    "fp-main",
		Fidelity:       domain.SourceFidelityFull,
		Nodes: []domain.Node{
			{
				ID:             "n1",
				Ordinal:        0,
				CreatedAt:      &t1,
				ContextCues:    &domain.NodeContextCues{WorkingDir: "/repo/alpha", GitBranch: "main"},
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.UserPayload{
					Input:         domain.PromptInput("Check README and screenshot"),
					AttachmentIDs: []domain.AttachmentID{"att-1", "att-2"},
					ReferencedFiles: []domain.FileReference{
						{Path: "/repo/alpha/README.md", Filename: "README.md", MediaType: "text/plain"},
					},
				},
			},
			{
				ID:             "n2",
				ParentID:       "n1",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.AssistantPayload{
					Model:      &domain.ModelIdentity{Provider: "zcode", ModelID: "GLM-5.3", Variant: "max"},
					StopReason: &domain.StopReason{Kind: domain.StopReasonToolUse},
					DurationMs: &dur,
					Usage:      &domain.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 20, CacheWriteTokens: 10, ReasoningTokens: 5},
					Blocks: []domain.AssistantBlock{
						domain.ThinkingBlock("Let us inspect"),
						domain.TextBlock("Running command"),
						domain.ToolCallBlock("tc-1", "Read", `{"path":"README.md"}`),
					},
				},
			},
			{
				ID:             "n3",
				ParentID:       "n2",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.ToolResultPayload{
					ToolCallID:    "tc-1",
					ToolName:      "Read",
					OutputText:    "README contents here",
					AffectedPaths: []string{"/repo/alpha/README.md"},
					Outcome:       domain.ToolSucceeded(),
					NestedUsage:   &domain.TokenUsage{InputTokens: 10, OutputTokens: 5},
				},
			},
			// Side branch off n3 (Ordinal 0)
			{
				ID:             "n3_side",
				ParentID:       "n3",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.AssistantPayload{
					Usage:  &domain.TokenUsage{InputTokens: 999, OutputTokens: 111},
					Blocks: []domain.AssistantBlock{domain.TextBlock("Old abandoned branch")},
				},
			},
			// Main branch continues off n3 (Ordinal 1)
			{
				ID:             "n4",
				ParentID:       "n3",
				Ordinal:        1,
				Visibility:     domain.VisibilityHidden,
				InModelContext: true,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventSystemReminder,
					Content: "Hidden system reminder",
					Usage:   &domain.TokenUsage{InputTokens: 3, OutputTokens: 2},
				},
			},
			{
				ID:             "n5",
				ParentID:       "n4",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "Compacted prefix summary",
					FirstKeptNodeID: "n4",
					Usage:           &domain.TokenUsage{InputTokens: 20, OutputTokens: 10},
				},
			},
			{
				ID:             "n6",
				ParentID:       "n5",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.BranchSummaryPayload{
					Summary:    "Summary of old side branch",
					FromNodeID: "n3_side",
					Usage:      &domain.TokenUsage{InputTokens: 7, OutputTokens: 3},
				},
			},
			{
				ID:             "n7",
				ParentID:       "n6",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.UserPayload{
					Input: domain.DirectCommandInput("go test ./...", "PASS", &exitCode0),
				},
			},
			{
				ID:             "n8",
				ParentID:       "n7",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n6",
					Operation:    domain.ReplaceEdit("Edited branch summary"),
				},
			},
		},
	}

	mainOut, err := store.Upsert(ctx, domain.UpsertSessionCommand{
		SessionDraft: domain.SessionDraft{
			Draft:       mainDraft,
			Attachments: []domain.SessionAttachment{attOK, attMiss},
		},
	})
	if err != nil {
		t.Fatalf("upsert main: %v", err)
	}

	sideDraft := domain.ExtractedSessionDraft{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindZCode,
			ScopeKey:   "/scope/zcode",
			SourcePath: "/scope/zcode",
		},
		RawSessionID:   "raw-side",
		Title:          "Quick Selection Question",
		ProjectDir:     "/repo/beta",
		StartedAt:      t2,
		TerminalStatus: domain.TerminalStatusCompleted,
		Identity:       domain.PrimaryIdentity(),
		Origin:         domain.DirectOrigin(),
		Mode:           domain.SessionModeSideChat,
		RootNodeID:     "s1",
		ActiveHeadID:   "s1",
		Fingerprint:    "fp-side",
		Fidelity:       domain.SourceFidelityFull,
		Nodes: []domain.Node{
			{
				ID:             "s1",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload:        &domain.UserPayload{Input: domain.PromptInput("Explain this line")},
			},
		},
	}
	sideOut, err := store.Upsert(ctx, domain.UpsertSessionCommand{
		SessionDraft: domain.SessionDraft{Draft: sideDraft},
	})
	if err != nil {
		t.Fatalf("upsert side: %v", err)
	}

	subDraft := domain.ExtractedSessionDraft{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindZCode,
			ScopeKey:   "/scope/zcode",
			SourcePath: "/scope/zcode",
		},
		RawSessionID:   "raw-sub",
		Title:          "Subagent Helper",
		ProjectDir:     "/repo/alpha",
		StartedAt:      t1.Add(time.Minute),
		TerminalStatus: domain.TerminalStatusCompleted,
		Identity:       domain.SubagentIdentity(mainOut.SessionID, "raw-main", ""),
		Origin:         domain.DirectOrigin(),
		Mode:           domain.SessionModeStandard,
		RootNodeID:     "c1",
		ActiveHeadID:   "c1",
		Fingerprint:    "fp-sub",
		Fidelity:       domain.SourceFidelityFull,
		Nodes: []domain.Node{
			{
				ID:             "c1",
				Ordinal:        0,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.AssistantPayload{
					Usage:  &domain.TokenUsage{InputTokens: 40, OutputTokens: 20},
					Blocks: []domain.AssistantBlock{domain.TextBlock("subagent result")},
				},
			},
		},
	}
	_, err = store.Upsert(ctx, domain.UpsertSessionCommand{
		SessionDraft: domain.SessionDraft{Draft: subDraft},
	})
	if err != nil {
		t.Fatalf("upsert sub: %v", err)
	}
	_ = store.Close()

	// Test every list filter flag.
	assertListCount := func(want int, args ...string) []domain.SessionSummary {
		t.Helper()
		fullArgs := append([]string{"list", "--json"}, args...)
		r := runCLI(t, home, false, "", fullArgs...)
		if r.code != 0 {
			t.Fatalf("list %v failed: code=%d stderr=%q", args, r.code, r.stderr)
		}
		var out []domain.SessionSummary
		if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
			t.Fatalf("unmarshal list %v: %v (raw=%q)", args, err, r.stdout)
		}
		if len(out) != want {
			t.Fatalf("list %v: got %d sessions, want %d", args, len(out), want)
		}
		return out
	}

	assertListCount(3)
	assertListCount(3, "--source", "zcode")
	assertListCount(0, "--source", "antigravity_cli")
	assertListCount(2, "--project", "/repo/alpha")
	assertListCount(1, "--project", "/repo/beta")
	assertListCount(1, "--mode", "side_chat")
	assertListCount(2, "--mode", "standard")
	assertListCount(1, "--title", "architecture")
	assertListCount(1, "--from", "2026-04-02", "--to", "2026-04-02")
	assertListCount(2, "--from", "2026-04-01", "--to", "2026-04-01")
	assertListCount(1, "--has-subagents")
	assertListCount(2, "--has-subagents=false")
	assertListCount(1, "--has-compactions")
	assertListCount(1, "--has-missing-attachments")
	assertListCount(0, "--source-missing")
	assertListCount(3, "--source-missing=false")

	// Human table rendering check.
	res = runCLI(t, home, false, "", "list")
	if res.code != 0 {
		t.Fatalf("human list failed: %+v", res)
	}
	for _, tok := range []string{"ID", "SOURCE", "MODE", "STATUS", "Online", "side_chat", string(mainOut.SessionID)} {
		if !strings.Contains(res.stdout, tok) {
			t.Fatalf("human list missing %q in:\n%s", tok, res.stdout)
		}
	}

	// Human inspect on full view (default hides n4, --include-hidden shows n4).
	res = runCLI(t, home, false, "", "inspect", string(mainOut.SessionID))
	if res.code != 0 {
		t.Fatalf("human inspect failed: %+v", res)
	}
	if strings.Contains(res.stdout, "Hidden system reminder") {
		t.Fatalf("hidden node should not appear without --include-hidden")
	}
	for _, tok := range []string{
		"README.md", "Archived", "MissingOnSource", "ActiveBranch", "FullTree", "SubagentsRollup",
		"Branch Points (1):", "Child Subagents (1):", "$ go test ./...", "exit_code=0", "op=replace",
	} {
		if !strings.Contains(res.stdout, tok) {
			t.Fatalf("human inspect missing %q in:\n%s", tok, res.stdout)
		}
	}

	resHidden := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--include-hidden")
	if resHidden.code != 0 || !strings.Contains(resHidden.stdout, "Hidden system reminder") {
		t.Fatalf("--include-hidden failed: code=%d out=%q", resHidden.code, resHidden.stdout)
	}

	// Model context view shows compaction summary & edited node.
	resModel := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--view", "model")
	if resModel.code != 0 {
		t.Fatalf("model inspect failed: %+v", resModel)
	}
	for _, tok := range []string{"COMPACTION_SUMMARY", "Compacted prefix summary", "EDITED", "Edited branch summary", "Hidden system reminder"} {
		if !strings.Contains(resModel.stdout, tok) {
			t.Fatalf("model inspect missing %q in:\n%s", tok, resModel.stdout)
		}
	}

	// Side-chat badge in human inspect.
	resSide := runCLI(t, home, false, "", "inspect", string(sideOut.SessionID))
	if resSide.code != 0 || !strings.Contains(resSide.stdout, "[SIDE_CHAT]") {
		t.Fatalf("side_chat inspect missing badge: %+v", resSide)
	}

	// Side-branch --head inspection & unknown --head error.
	resBranch := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--head", "n3_side")
	if resBranch.code != 0 || !strings.Contains(resBranch.stdout, "Old abandoned branch") {
		t.Fatalf("side branch inspect failed: %+v", resBranch)
	}
	resBadHead := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--head", "no-such-node")
	if resBadHead.code == 0 || !strings.Contains(resBadHead.stderr, "target head node not found") {
		t.Fatalf("expected target head error, got: %+v", resBadHead)
	}
	resMissingSess := runCLI(t, home, false, "", "inspect", "does-not-exist")
	if resMissingSess.code == 0 || !strings.Contains(resMissingSess.stderr, "session not found") {
		t.Fatalf("expected session not found error, got: %+v", resMissingSess)
	}

	// --attachment: raw bytes, JSON base64, MissingOnSource, and unknown attachment ID.
	resAttRaw := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--attachment", "att-1")
	if resAttRaw.code != 0 || resAttRaw.stdout != string(imgData) {
		t.Fatalf("raw attachment read mismatch: code=%d got=%q want=%q", resAttRaw.code, resAttRaw.stdout, string(imgData))
	}
	resAttJSON := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--attachment", "att-1", "--json")
	if resAttJSON.code != 0 {
		t.Fatalf("json attachment read failed: %+v", resAttJSON)
	}
	var attPayload struct {
		Status     string `json:"status"`
		ByteSize   int    `json:"byte_size"`
		DataBase64 string `json:"data_base64"`
	}
	if err := json.Unmarshal([]byte(resAttJSON.stdout), &attPayload); err != nil {
		t.Fatalf("unmarshal att json: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(attPayload.DataBase64)
	if err != nil || string(decoded) != string(imgData) || attPayload.Status != "Archived" {
		t.Fatalf("att json payload mismatch: %+v decoded=%q", attPayload, string(decoded))
	}

	resAttMissHuman := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--attachment", "att-2")
	if resAttMissHuman.code == 0 || !strings.Contains(resAttMissHuman.stderr, "MissingOnSource") {
		t.Fatalf("missing attachment human expected exit 1 + MissingOnSource: %+v", resAttMissHuman)
	}
	resAttMissJSON := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--attachment", "att-2", "--json")
	if resAttMissJSON.code != 0 || !strings.Contains(resAttMissJSON.stdout, "MissingOnSource") {
		t.Fatalf("missing attachment json expected exit 0 + MissingOnSource: %+v", resAttMissJSON)
	}
	resAttNotFound := runCLI(t, home, false, "", "inspect", string(mainOut.SessionID), "--attachment", "nope")
	if resAttNotFound.code == 0 {
		t.Fatalf("expected error for unknown attachment id")
	}
}

func TestCLIHumanOutputsForceExtractAndExcludeProject(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()

	agRoot := filepath.Join(tmp, "ag")
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"Keep me","media":[{"opaque":"x"}]}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"Kept","status":"DONE"}`,
	}, "\n")+"\n")
	writeAGTranscript(t, agRoot, e2eUUID2, "transcript_full.jsonl", basicAGLines("Skip me", "Skipped"))
	writeAGTranscript(t, agRoot, e2eUUID3, "transcript_full.jsonl", "{corrupt-json\n")
	createAGSummaryDB(t, agRoot, []agSummaryRow{
		{id: e2eUUID1, title: "Included", workspaceURI: `["file:///work/keep"]`},
		{id: e2eUUID2, title: "Excluded", workspaceURI: `["file:///work/secret/sub"]`},
		{id: e2eUUID3, title: "Broken", workspaceURI: `["file:///work/keep"]`},
	})

	runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", agRoot)
	runCLI(t, home, false, "", "config", "exclude-project", "/work/secret")

	// Human extract output: counts on stdout, [FAIL] and [WARN] details on stderr.
	res := runCLI(t, home, false, "", "extract", "--source", "antigravity_desktop")
	if res.code != 0 {
		t.Fatalf("human extract failed: %+v", res)
	}
	for _, tok := range []string{"Added:", "Failed:", "Warnings:"} {
		if !strings.Contains(res.stdout, tok) {
			t.Fatalf("human extract stdout missing %q:\n%s", tok, res.stdout)
		}
	}
	if !strings.Contains(res.stderr, "[FAIL]") || !strings.Contains(res.stderr, "[WARN]") {
		t.Fatalf("human extract stderr missing [FAIL]/[WARN]:\n%s", res.stderr)
	}

	// Only e2eUUID1 should be archived (e2eUUID2 excluded, e2eUUID3 failed).
	listed := mustListJSON(t, home)
	if len(listed) != 1 || listed[0].Title != "Included" {
		t.Fatalf("unexpected archived sessions after project exclusion: %+v", listed)
	}

	// Force extract rebuilds unchanged session (Updated: 1).
	repForce := mustExtractJSON(t, home, "--source", "antigravity_desktop", "--force")
	if repForce.Updated != 1 {
		t.Fatalf("expected --force to rebuild unchanged session (updated=1), got %+v", repForce)
	}

	// Human reextract & prune output.
	resReex := runCLI(t, home, false, "", "reextract", string(listed[0].ID))
	if resReex.code != 0 || !strings.Contains(resReex.stdout, "Re-extracted session") {
		t.Fatalf("human reextract failed: %+v", resReex)
	}
	resPrune := runCLI(t, home, false, "", "prune")
	if resPrune.code != 0 || !strings.Contains(resPrune.stdout, "Reclaimed blobs:") {
		t.Fatalf("human prune failed: %+v", resPrune)
	}
}
