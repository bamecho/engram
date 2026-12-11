package antigravity_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/adapter/antigravity"
	"github.com/bamecho/engram/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	testUUID1 = "11111111-1111-4111-8111-111111111111"
	testUUID2 = "22222222-2222-4222-8222-222222222222"
	parentUID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

func writeTranscript(t *testing.T, root, uuid, filename, content string) string {
	t.Helper()
	dir := filepath.Join(root, "brain", uuid, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir logs dir: %v", err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	return p
}

type summaryRow struct {
	id           string
	title        string
	workspaceURI string
	parentID     string
	nestingDepth int
}

func createSummaryDB(t *testing.T, root string, rows []summaryRow) string {
	t.Helper()
	dbPath := filepath.Join(root, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open summary db: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			workspace_uris TEXT,
			parent_conversation_id TEXT,
			nesting_depth INTEGER
		)
	`)
	if err != nil {
		t.Fatalf("create summary table: %v", err)
	}
	for _, r := range rows {
		_, err := db.Exec(
			`INSERT INTO conversation_summaries (conversation_id, title, workspace_uris, parent_conversation_id, nesting_depth) VALUES (?, ?, ?, ?, ?)`,
			r.id, r.title, r.workspaceURI, r.parentID, r.nestingDepth,
		)
		if err != nil {
			t.Fatalf("insert summary row: %v", err)
		}
	}
	return dbPath
}

func assertValidDraftTree(t *testing.T, draft *domain.ExtractedSessionDraft) domain.Session {
	t.Helper()
	attachments := make([]domain.SessionAttachment, 0, len(draft.RawAttachments))
	for _, ref := range draft.RawAttachments {
		if err := ref.Source.Validate(); err != nil {
			t.Fatalf("invalid raw attachment %s: %v", ref.AttachmentID, err)
		}
		mt := ref.Source.MediaType
		if mt == "" {
			mt = "application/octet-stream"
		}
		state := domain.ArchivedAttachmentState(domain.ContentHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 4)
		if ref.Source.Kind == domain.AttachmentSourceUnresolved {
			state = domain.MissingAttachmentState(ref.Source.Reason)
		}
		attachments = append(attachments, domain.SessionAttachment{
			AttachmentID: ref.AttachmentID,
			NodeID:       ref.NodeID,
			MediaType:    mt,
			OriginalName: ref.Source.OriginalName,
			OriginalPath: ref.OriginalPath,
			State:        state,
		})
	}
	sess := domain.BuildSessionFromDraft(domain.SessionDraft{
		Draft:       *draft,
		Attachments: attachments,
	}, domain.SourceStatusOnline, time.Now().UTC())
	if err := domain.ValidateSessionTree(&sess); err != nil {
		t.Fatalf("ValidateSessionTree failed: %v", err)
	}
	return sess
}

func basicTranscriptLines() string {
	return strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\nFix login bug\n</USER_REQUEST>"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"Fixed the login bug.","status":"DONE","input_tokens":100,"output_tokens":40,"cache_read_tokens":50}`,
	}, "\n") + "\n"
}

func TestR1_DesktopAndCLISameUUIDIsolationAndSymlinkScopeStability(t *testing.T) {
	ctx := context.Background()
	desktopRoot := filepath.Join(t.TempDir(), "desktop")
	cliRoot := filepath.Join(t.TempDir(), "cli")

	writeTranscript(t, desktopRoot, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	writeTranscript(t, cliRoot, testUUID1, "transcript_full.jsonl", basicTranscriptLines())

	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindAntigravityDesktop: {desktopRoot},
			domain.SourceKindAntigravityCLI:     {cliRoot},
		},
	}

	desktop := antigravity.NewDesktop()
	cli := antigravity.NewCLI()

	dScopes, err := desktop.Discover(ctx, domain.BySourceScope(domain.SourceKindAntigravityDesktop), cfg)
	if err != nil {
		t.Fatalf("desktop discover: %v", err)
	}
	cScopes, err := cli.Discover(ctx, domain.BySourceScope(domain.SourceKindAntigravityCLI), cfg)
	if err != nil {
		t.Fatalf("cli discover: %v", err)
	}
	if len(dScopes) != 1 || len(dScopes[0].Candidates) != 1 {
		t.Fatalf("expected 1 desktop candidate, got %+v", dScopes)
	}
	if len(cScopes) != 1 || len(cScopes[0].Candidates) != 1 {
		t.Fatalf("expected 1 cli candidate, got %+v", cScopes)
	}

	if other, err := desktop.Discover(ctx, domain.BySourceScope(domain.SourceKindAntigravityCLI), cfg); err != nil || len(other) != 0 {
		t.Fatalf("desktop adapter should ignore cli scope, got %v %v", other, err)
	}

	dOut, err := desktop.Parse(ctx, dScopes[0].Candidates[0], nil)
	if err != nil || dOut.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("desktop parse failed: %+v %v", dOut, err)
	}
	cOut, err := cli.Parse(ctx, cScopes[0].Candidates[0], nil)
	if err != nil || cOut.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("cli parse failed: %+v %v", cOut, err)
	}

	dSess := assertValidDraftTree(t, dOut.Draft)
	cSess := assertValidDraftTree(t, cOut.Draft)
	if dSess.ID == cSess.ID {
		t.Fatalf("desktop and cli sessions with same UUID must have distinct SessionIDs: %s", dSess.ID)
	}

	// Symlink target switch must preserve ScopeKey and derived SessionID (R1).
	baseDir := t.TempDir()
	targetA := filepath.Join(baseDir, "diskA")
	targetB := filepath.Join(baseDir, "diskB")
	writeTranscript(t, targetA, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	writeTranscript(t, targetB, testUUID1, "transcript_full.jsonl", basicTranscriptLines())

	linkPath := filepath.Join(baseDir, "active-root")
	if err := os.Symlink(targetA, linkPath); err != nil {
		t.Fatalf("create symlink A: %v", err)
	}
	linkCfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindAntigravityDesktop: {linkPath},
		},
	}
	sc1, err := desktop.Discover(ctx, domain.AllConfiguredScope(), linkCfg)
	if err != nil || len(sc1) != 1 || len(sc1[0].Candidates) != 1 {
		t.Fatalf("discover symlink A failed: %+v %v", sc1, err)
	}
	id1 := domain.DeriveSessionID(desktop.Kind(), sc1[0].ScopeKey, sc1[0].Candidates[0].RawSessionID)

	if err := os.Remove(linkPath); err != nil {
		t.Fatalf("remove symlink A: %v", err)
	}
	if err := os.Symlink(targetB, linkPath); err != nil {
		t.Fatalf("create symlink B: %v", err)
	}
	sc2, err := desktop.Discover(ctx, domain.AllConfiguredScope(), linkCfg)
	if err != nil || len(sc2) != 1 || len(sc2[0].Candidates) != 1 {
		t.Fatalf("discover symlink B failed: %+v %v", sc2, err)
	}
	id2 := domain.DeriveSessionID(desktop.Kind(), sc2[0].ScopeKey, sc2[0].Candidates[0].RawSessionID)
	if sc1[0].ScopeKey != sc2[0].ScopeKey || string(sc1[0].ScopeKey) != linkPath {
		t.Fatalf("ScopeKey changed across symlink switch: %q vs %q (want %q)", sc1[0].ScopeKey, sc2[0].ScopeKey, linkPath)
	}
	if id1 != id2 {
		t.Fatalf("SessionID changed across symlink switch: %s vs %s", id1, id2)
	}
}

func TestR1_ReadOnlyRootZeroWrites(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	dbPath := createSummaryDB(t, root, []summaryRow{
		{id: testUUID1, title: "RO Session", workspaceURI: `["file:///workspace/demo"]`},
	})

	txBefore, err := os.Stat(txPath)
	if err != nil {
		t.Fatalf("stat tx: %v", err)
	}
	dbBefore, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat db: %v", err)
	}

	// Make root read-only and restore permissions on cleanup.
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatalf("chmod root: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	adapter := antigravity.NewDesktop()
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {root}},
	}
	scopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil {
		t.Fatalf("discover ro root: %v", err)
	}
	if len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryComplete || len(scopes[0].Candidates) != 1 {
		t.Fatalf("unexpected ro discover result: %+v", scopes)
	}
	out, err := adapter.Parse(ctx, scopes[0].Candidates[0], nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse ro root: %+v %v", out, err)
	}
	if out.Draft.Title != "RO Session" || out.Draft.ProjectDir != "/workspace/demo" {
		t.Fatalf("unexpected meta from ro db: title=%q project=%q", out.Draft.Title, out.Draft.ProjectDir)
	}
	assertValidDraftTree(t, out.Draft)

	txAfter, _ := os.Stat(txPath)
	dbAfter, _ := os.Stat(dbPath)
	if !txBefore.ModTime().Equal(txAfter.ModTime()) || !dbBefore.ModTime().Equal(dbAfter.ModTime()) {
		t.Fatalf("source files were modified during read-only extraction")
	}
}

func TestR3_FullTranscriptPriorityAndFallback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeTranscript(t, root, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	writeTranscript(t, root, testUUID1, "transcript.jsonl", basicTranscriptLines())
	writeTranscript(t, root, testUUID2, "transcript.jsonl", basicTranscriptLines())

	adapter := antigravity.NewCLI()
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityCLI: {root}},
	}
	scopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryComplete {
		t.Fatalf("unexpected scope: %+v", scopes)
	}
	if len(scopes[0].Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(scopes[0].Candidates))
	}

	got := map[domain.RawSessionID]domain.DiscoveredCandidate{}
	for _, c := range scopes[0].Candidates {
		got[c.RawSessionID] = c
	}
	if got[testUUID1].Fidelity != domain.SourceFidelityFull || filepath.Base(got[testUUID1].Locator.SourcePath) != "transcript_full.jsonl" {
		t.Fatalf("expected transcript_full.jsonl with Full fidelity, got %+v", got[testUUID1])
	}
	if got[testUUID2].Fidelity != domain.SourceFidelityTruncatedOnly || filepath.Base(got[testUUID2].Locator.SourcePath) != "transcript.jsonl" {
		t.Fatalf("expected transcript.jsonl with TruncatedOnly fidelity, got %+v", got[testUUID2])
	}
}

func TestR3_IncompleteTrailingLineThenCompleted(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	partial := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"Hello"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:01Z","content":"Working on it","status":"DONE"}`,
		`{"type":"USER_INPUT","step_index":2,"content":"half written line`,
	}, "\n")
	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", partial)

	adapter := antigravity.NewDesktop()
	cand := domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindAntigravityDesktop,
			ScopeKey:   domain.ScopeKey(root),
			SourcePath: txPath,
		},
		RawSessionID: testUUID1,
		Fidelity:     domain.SourceFidelityFull,
	}

	out1, err := adapter.Parse(ctx, cand, nil)
	if err != nil || out1.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("first parse failed: %+v %v", out1, err)
	}
	if !out1.Draft.HadIncompleteTail {
		t.Fatalf("expected HadIncompleteTail=true")
	}
	if len(out1.Draft.Nodes) != 2 {
		t.Fatalf("expected 2 complete nodes, got %d", len(out1.Draft.Nodes))
	}
	if out1.Draft.TerminalStatus != domain.TerminalStatusInProgressOrUnknown {
		t.Fatalf("expected in_progress_or_unknown while tail is incomplete, got %s", out1.Draft.TerminalStatus)
	}
	assertValidDraftTree(t, out1.Draft)

	prev := &domain.SyncState{
		Fingerprint: out1.Draft.Fingerprint,
		Fidelity:    out1.Draft.Fidelity,
		Cursor:      out1.Draft.Cursor,
	}
	unchanged, err := adapter.Parse(ctx, cand, prev)
	if err != nil || unchanged.Kind != domain.SourceParseOutcomeUnchanged {
		t.Fatalf("re-parsing unchanged partial file should return Unchanged, got %+v %v", unchanged, err)
	}

	completed := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"Hello"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:01Z","content":"Working on it","status":"DONE"}`,
		`{"type":"USER_INPUT","step_index":2,"created_at":"2026-04-01T10:00:02Z","content":"Follow up"}`,
		`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-04-01T10:00:03Z","content":"All done","status":"DONE"}`,
	}, "\n") // intentionally no trailing newline to verify valid final line acceptance
	if err := os.WriteFile(txPath, []byte(completed), 0o644); err != nil {
		t.Fatalf("rewrite completed transcript: %v", err)
	}

	out2, err := adapter.Parse(ctx, cand, prev)
	if err != nil || out2.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("second parse failed: %+v %v", out2, err)
	}
	if out2.Draft.HadIncompleteTail {
		t.Fatalf("expected HadIncompleteTail=false after completion")
	}
	if len(out2.Draft.Nodes) != 4 {
		t.Fatalf("expected 4 nodes, got %d", len(out2.Draft.Nodes))
	}
	if out2.Draft.Nodes[0].ID != out1.Draft.Nodes[0].ID || out2.Draft.Nodes[1].ID != out1.Draft.Nodes[1].ID {
		t.Fatalf("prior NodeIDs must remain deterministic across incremental sync")
	}
	if out2.Draft.TerminalStatus != domain.TerminalStatusCompleted {
		t.Fatalf("expected TerminalStatusCompleted, got %s", out2.Draft.TerminalStatus)
	}
	assertValidDraftTree(t, out2.Draft)
}

func TestR3_NulSanitizationLongOutputNoTruncationAndMidFileCorruption(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	longText := strings.Repeat("A", 25000) + "TAIL_MARKER"

	rawContent := `{"type":"USER_INPUT","step_index":0,"content":"before\u0000after"}` + "\n" +
		`{"type":"PLANNER_RESPONSE","step_index":1,"content":"resp` + "\x00" + `kept","tool_calls":[{"name":"RUN_COMMAND","args":{"Cmd":"\"echo hi\u0000end\""}}]}` + "\n" +
		fmt.Sprintf(`{"type":"RUN_COMMAND","source":"MODEL","step_index":2,"content":%q}`, longText) + "\n"

	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", rawContent)
	adapter := antigravity.NewDesktop()
	cand := domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindAntigravityDesktop,
			ScopeKey:   domain.ScopeKey(root),
			SourcePath: txPath,
		},
		RawSessionID: testUUID1,
		Fidelity:     domain.SourceFidelityFull,
	}

	out, err := adapter.Parse(ctx, cand, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse failed: %+v %v", out, err)
	}
	assertValidDraftTree(t, out.Draft)

	uPayload := out.Draft.Nodes[0].Payload.(*domain.UserPayload)
	if uPayload.Input.Text != "beforeafter" {
		t.Fatalf("expected NUL-stripped user text %q, got %q", "beforeafter", uPayload.Input.Text)
	}
	aPayload := out.Draft.Nodes[1].Payload.(*domain.AssistantPayload)
	if aPayload.Blocks[0].Text != "respkept" {
		t.Fatalf("expected raw NUL-stripped assistant text %q, got %q", "respkept", aPayload.Blocks[0].Text)
	}
	if strings.ContainsRune(aPayload.Blocks[1].ArgumentsRaw, '\x00') || !strings.Contains(aPayload.Blocks[1].ArgumentsRaw, "echo hiend") {
		t.Fatalf("expected NUL-stripped tool args, got %q", aPayload.Blocks[1].ArgumentsRaw)
	}
	trPayload := out.Draft.Nodes[2].Payload.(*domain.ToolResultPayload)
	if len(trPayload.OutputText) != len(longText) || !strings.HasSuffix(trPayload.OutputText, "TAIL_MARKER") {
		t.Fatalf("long output was truncated: got len=%d want len=%d", len(trPayload.OutputText), len(longText))
	}

	// Mid-file corrupted line must return ErrSourceCorrupted.
	corruptContent := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"content":"hello"}`,
		`{not-valid-json`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"content":"hi"}`,
	}, "\n") + "\n"
	corruptPath := writeTranscript(t, root, testUUID2, "transcript_full.jsonl", corruptContent)
	corruptCand := cand
	corruptCand.Locator.SourcePath = corruptPath
	corruptCand.RawSessionID = testUUID2
	_, err = adapter.Parse(ctx, corruptCand, nil)
	if !errors.Is(err, domain.ErrSourceCorrupted) {
		t.Fatalf("expected ErrSourceCorrupted for corrupted mid-file line, got %v", err)
	}

	// Missing transcript must return ErrSourceUnreadable.
	missingCand := cand
	missingCand.Locator.SourcePath = filepath.Join(root, "does-not-exist.jsonl")
	_, err = adapter.Parse(ctx, missingCand, nil)
	if !errors.Is(err, domain.ErrSourceUnreadable) {
		t.Fatalf("expected ErrSourceUnreadable for missing transcript, got %v", err)
	}
}

func TestR2R3_SummaryDBExclusiveLockPreservesCachedMetaAcrossFidelityUpgrade(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeTranscript(t, root, testUUID1, "transcript.jsonl", basicTranscriptLines())
	dbPath := createSummaryDB(t, root, []summaryRow{
		{
			id:           testUUID1,
			title:        "Fix auth",
			workspaceURI: `["vscode-remote://ssh+host/repo","file:///repo/engram"]`,
			parentID:     parentUID,
			nestingDepth: 1,
		},
	})

	adapter := antigravity.NewDesktop()
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {root}},
	}

	// Path A: initial discovery & parse on transcript.jsonl with readable summary DB.
	scopes1, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil {
		t.Fatalf("discover run 1: %v", err)
	}
	if scopes1[0].Status.Kind != domain.InventoryComplete || len(scopes1[0].Candidates) != 1 {
		t.Fatalf("expected complete inventory with 1 candidate, got %+v", scopes1)
	}
	out1, err := adapter.Parse(ctx, scopes1[0].Candidates[0], nil)
	if err != nil || out1.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse run 1: %+v %v", out1, err)
	}
	if out1.Draft.Fidelity != domain.SourceFidelityTruncatedOnly {
		t.Fatalf("expected TruncatedOnly on run 1, got %s", out1.Draft.Fidelity)
	}
	if out1.Draft.Title != "Fix auth" || out1.Draft.ProjectDir != "/repo/engram" || !out1.Draft.Identity.IsSubagent() {
		t.Fatalf("unexpected run 1 metadata: %+v", out1.Draft)
	}
	assertValidDraftTree(t, out1.Draft)

	prev := &domain.SyncState{
		Fingerprint: out1.Draft.Fingerprint,
		Fidelity:    out1.Draft.Fidelity,
		Cursor:      out1.Draft.Cursor,
	}

	// Path B: transcript_full.jsonl appears while conversation_summaries.db is exclusively locked.
	writeTranscript(t, root, testUUID1, "transcript_full.jsonl", basicTranscriptLines())

	locker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open locker db: %v", err)
	}
	defer locker.Close()

	tx, err := locker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	// Escalate to an EXCLUSIVE lock so readers receive SQLITE_BUSY.
	if _, err := tx.ExecContext(ctx, `UPDATE conversation_summaries SET title = 'Locked update' WHERE conversation_id = ?`, testUUID1); err != nil {
		_ = tx.Rollback()
		t.Fatalf("acquire write lock: %v", err)
	}
	// Use a second SQLite connection in EXCLUSIVE transaction if needed; in rollback journal mode
	// an explicit BEGIN EXCLUSIVE guarantees readers are blocked.
	_ = tx.Rollback()

	conn, err := locker.Conn(ctx)
	if err != nil {
		t.Fatalf("locker conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("begin exclusive: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	scopes2, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil {
		t.Fatalf("discover run 2: %v", err)
	}
	if scopes2[0].Status.Kind != domain.InventoryIncomplete {
		t.Fatalf("expected InventoryIncomplete when summary DB is exclusively locked, got %+v", scopes2[0].Status)
	}
	if len(scopes2[0].FailedItems) == 0 {
		t.Fatalf("expected FailedItem recorded for locked summary DB")
	}
	if len(scopes2[0].Candidates) != 1 || scopes2[0].Candidates[0].Fidelity != domain.SourceFidelityFull {
		t.Fatalf("expected 1 Full candidate despite locked DB, got %+v", scopes2[0].Candidates)
	}

	out2, err := adapter.Parse(ctx, scopes2[0].Candidates[0], prev)
	if err != nil || out2.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse run 2: %+v %v", out2, err)
	}
	if out2.Draft.Fidelity != domain.SourceFidelityFull {
		t.Fatalf("expected Full fidelity upgrade, got %s", out2.Draft.Fidelity)
	}
	if out2.Draft.Title != "Fix auth" {
		t.Fatalf("cached title wiped during lock: got %q", out2.Draft.Title)
	}
	if out2.Draft.ProjectDir != "/repo/engram" {
		t.Fatalf("cached projectDir wiped during lock: got %q", out2.Draft.ProjectDir)
	}
	if !out2.Draft.Identity.IsSubagent() || out2.Draft.Identity.ParentRawID != parentUID {
		t.Fatalf("cached subagent identity wiped during lock: %+v", out2.Draft.Identity)
	}
	assertValidDraftTree(t, out2.Draft)
}

func TestR5R8R9_SemanticCleaningOutOfOrderToolsCheckpointSubagentAndUsage(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Note: line 5 (step_index 3) tool output appears BEFORE line 6 (step_index 2) PLANNER_RESPONSE.
	transcript := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>\n<USER_REQUEST>\nPart one\n</USER_REQUEST>\n<USER_REQUEST>\nPart two\n</USER_REQUEST>"}`,
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\nPart one\n</USER_REQUEST>\n<USER_REQUEST>\nPart two\n</USER_REQUEST>"}`,
		`{"type":"SYSTEM_MESSAGE","step_index":1,"created_at":"2026-04-01T10:00:01Z","content":"Remember repository rules"}`,
		`{"type":"VIEW_FILE","source":"MODEL","step_index":3,"created_at":"2026-04-01T10:00:03Z","content":"package main\nfunc main() {}"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"created_at":"2026-04-01T10:00:02Z","thinking":"Need to inspect main.go","content":"Reading file now.","input_tokens":1200,"output_tokens":300,"cache_read_tokens":800,"tool_calls":[{"name":"VIEW_FILE","args":{"AbsolutePath":"\"/repo/main.go\"","StartLine":"1","Note":"10 foo"}}]}`,
		`{"type":"GENERIC","step_index":99,"created_at":"2026-04-01T10:00:04Z","content":"orphan tool output"}`,
		`{"type":"CHECKPOINT","step_index":4,"created_at":"2026-04-01T10:00:05Z","content":"Summary of work so far","input_tokens":500,"output_tokens":150,"cache_read_tokens":400}`,
		`{"type":"USER_INPUT","step_index":5,"created_at":"2026-04-01T10:00:06Z","content":"<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA><USER_SETTINGS_CHANGE>cfg</USER_SETTINGS_CHANGE>  Continue please  "}`,
		`{"type":"PLANNER_RESPONSE","step_index":6,"created_at":"2026-04-01T10:00:07Z","content":"Running tests","tool_calls":[{"name":"RUN_COMMAND","args":{"Path":"/repo/a_test.go"}}]}`,
		`{"type":"RUN_COMMAND","source":"MODEL","created_at":"2026-04-01T10:00:08Z","status":"ERROR","error":"exit status 1"}`,
		`{"type":"ERROR_MESSAGE","step_index":8,"created_at":"2026-04-01T10:00:09Z","content":"Stream interrupted"}`,
		`{"type":"CONVERSATION_HISTORY","step_index":9,"created_at":"2026-04-01T10:00:10Z","content":"internal history"}`,
	}, "\n") + "\n"

	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", transcript)
	createSummaryDB(t, root, []summaryRow{
		{
			id:           testUUID1,
			title:        "",
			workspaceURI: `["file:///repo"]`,
			parentID:     parentUID,
			nestingDepth: 1,
		},
	})

	adapter := antigravity.NewCLI()
	cand := domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindAntigravityCLI,
			ScopeKey:   domain.ScopeKey(root),
			SourcePath: txPath,
		},
		RawSessionID: testUUID1,
		Fidelity:     domain.SourceFidelityFull,
	}

	out, err := adapter.Parse(ctx, cand, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse failed: %+v %v", out, err)
	}
	draft := out.Draft
	sess := assertValidDraftTree(t, draft)

	// Fallback title from first cleaned USER_INPUT (summary title was empty).
	if draft.Title != "Part one Part two" {
		t.Fatalf("unexpected fallback title: %q", draft.Title)
	}

	// R8: Subagent identity with deterministic parentSessionID, empty parentToolCallID, Standard mode, Direct origin.
	expectedParent := domain.DeriveSessionID(domain.SourceKindAntigravityCLI, domain.ScopeKey(root), parentUID)
	if !draft.Identity.IsSubagent() || draft.Identity.ParentSessionID != expectedParent || draft.Identity.ParentRawID != parentUID || draft.Identity.ParentToolCallID != "" {
		t.Fatalf("unexpected subagent identity: %+v", draft.Identity)
	}
	if draft.Mode != domain.SessionModeStandard || draft.Origin.Kind != domain.SessionOriginDirect {
		t.Fatalf("unexpected mode/origin: %s / %+v", draft.Mode, draft.Origin)
	}

	// Expected 11 nodes (line 2 resent USER_INPUT deduplicated; line 4 out-of-order output emitted right after line 5 response).
	if len(draft.Nodes) != 11 {
		t.Fatalf("expected 11 nodes, got %d", len(draft.Nodes))
	}

	// Node 0: cleaned USER_INPUT
	n0 := draft.Nodes[0].Payload.(*domain.UserPayload)
	if n0.Input.Text != "Part one\n\nPart two" {
		t.Fatalf("unexpected cleaned user text: %q", n0.Input.Text)
	}

	// Node 1: SYSTEM_MESSAGE -> Hidden + InModelContext=true
	n1 := draft.Nodes[1]
	if n1.Visibility != domain.VisibilityHidden || !n1.InModelContext {
		t.Fatalf("SYSTEM_MESSAGE visibility/context mismatch: %+v", n1)
	}
	if n1.Payload.(*domain.SystemPayload).Kind != domain.SystemEventSystemReminder {
		t.Fatalf("expected SystemEventSystemReminder")
	}

	// Node 2: PLANNER_RESPONSE with Thinking + Text + ToolCall, R9 separate input/cacheRead tokens, nil model
	n2 := draft.Nodes[2].Payload.(*domain.AssistantPayload)
	if n2.Model != nil {
		t.Fatalf("expected nil model for Antigravity, got %+v", n2.Model)
	}
	if n2.Usage == nil || n2.Usage.InputTokens != 1200 || n2.Usage.CacheReadTokens != 800 || n2.Usage.OutputTokens != 300 {
		t.Fatalf("R9 usage mismatch (must NOT sum cache_read into input): %+v", n2.Usage)
	}
	if n2.StopReason == nil || n2.StopReason.Kind != domain.StopReasonToolUse {
		t.Fatalf("expected StopReasonToolUse, got %+v", n2.StopReason)
	}
	if len(n2.Blocks) != 3 ||
		n2.Blocks[0].Kind != domain.AssistantBlockThinking ||
		n2.Blocks[1].Kind != domain.AssistantBlockText ||
		n2.Blocks[2].Kind != domain.AssistantBlockToolCall {
		t.Fatalf("unexpected assistant block ordering: %+v", n2.Blocks)
	}
	var decodedArgs map[string]any
	if err := json.Unmarshal([]byte(n2.Blocks[2].ArgumentsRaw), &decodedArgs); err != nil {
		t.Fatalf("tool args not valid JSON: %v (%s)", err, n2.Blocks[2].ArgumentsRaw)
	}
	if decodedArgs["AbsolutePath"] != "/repo/main.go" || decodedArgs["StartLine"] != float64(1) || decodedArgs["Note"] != "10 foo" {
		t.Fatalf("double-JSON arg decoding mismatch: %+v", decodedArgs)
	}

	// Node 3: Out-of-order VIEW_FILE output paired to Node 2's ToolCallID with AffectedPaths
	n3 := draft.Nodes[3].Payload.(*domain.ToolResultPayload)
	if n3.ToolCallID != n2.Blocks[2].CallID {
		t.Fatalf("out-of-order tool output paired wrong callID: got %s want %s", n3.ToolCallID, n2.Blocks[2].CallID)
	}
	if n3.OutputText != "package main\nfunc main() {}" || n3.Outcome.Kind != domain.ToolOutcomeSucceeded {
		t.Fatalf("unexpected tool result: %+v", n3)
	}
	if len(n3.AffectedPaths) != 1 || n3.AffectedPaths[0] != "/repo/main.go" {
		t.Fatalf("unexpected affected paths: %+v", n3.AffectedPaths)
	}

	// Node 4: Unclaimed GENERIC output -> System(Other), InModelContext=false
	n4 := draft.Nodes[4]
	if n4.InModelContext || n4.Payload.(*domain.SystemPayload).Kind != domain.SystemEventOther {
		t.Fatalf("unclaimed output mismatch: %+v", n4)
	}

	// Node 5: CHECKPOINT -> self-referencing CompactPayload with separate token counts
	n5 := draft.Nodes[5]
	cp := n5.Payload.(*domain.CompactPayload)
	if cp.FirstKeptNodeID != n5.ID || cp.Summary != "Summary of work so far" {
		t.Fatalf("CHECKPOINT compact mismatch: id=%s payload=%+v", n5.ID, cp)
	}
	if cp.Usage == nil || cp.Usage.InputTokens != 500 || cp.Usage.CacheReadTokens != 400 || cp.Usage.OutputTokens != 150 {
		t.Fatalf("CHECKPOINT usage mismatch: %+v", cp.Usage)
	}

	// Node 6: stripped ADDITIONAL_METADATA / USER_SETTINGS_CHANGE
	if got := draft.Nodes[6].Payload.(*domain.UserPayload).Input.Text; got != "Continue please" {
		t.Fatalf("metadata stripping mismatch: %q", got)
	}

	// Node 8: Tier-2 fallback paired failed RUN_COMMAND (no step_index on output)
	n7CallID := draft.Nodes[7].Payload.(*domain.AssistantPayload).Blocks[1].CallID
	n8 := draft.Nodes[8].Payload.(*domain.ToolResultPayload)
	if n8.ToolCallID != n7CallID || n8.Outcome.Kind != domain.ToolOutcomeFailed || n8.Outcome.ErrorSummary != "exit status 1" {
		t.Fatalf("tier-2 failed tool output mismatch: %+v", n8)
	}

	// Node 9: ERROR_MESSAGE -> Visible, InModelContext=false
	n9 := draft.Nodes[9]
	if n9.Visibility != domain.VisibilityVisible || n9.InModelContext || n9.Payload.(*domain.SystemPayload).Kind != domain.SystemEventErrorOrInterrupt {
		t.Fatalf("ERROR_MESSAGE mismatch: %+v", n9)
	}

	// Node 10: CONVERSATION_HISTORY -> System(Other), Hidden, InModelContext=false
	n10 := draft.Nodes[10]
	if n10.Visibility != domain.VisibilityHidden || n10.InModelContext || n10.Payload.(*domain.SystemPayload).Kind != domain.SystemEventOther {
		t.Fatalf("unknown step mismatch: %+v", n10)
	}

	// Verify linear active path spans all 11 nodes.
	if path := sess.ActivePath(); len(path) != 11 {
		t.Fatalf("expected active path len 11, got %d", len(path))
	}
}

func TestR10_MediaAttachmentsUnresolvedLocalAndInline(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	imgBytes := []byte("fake-png-bytes")
	b64 := base64.StdEncoding.EncodeToString(imgBytes)

	transcript := strings.Join([]string{
		fmt.Sprintf(`{"type":"USER_INPUT","step_index":0,"content":"Look at these","media":[{"opaque_blob_id":"xyz"},{"file_path":"/tmp/screen.png","mime_type":"image/png"},{"data":"data:image/png;base64,%s","name":"clip.png"}]}`, b64),
		`{"type":"PLANNER_RESPONSE","step_index":1,"content":"Seen them","status":"DONE"}`,
	}, "\n") + "\n"

	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", transcript)
	adapter := antigravity.NewDesktop()
	cand := domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindAntigravityDesktop,
			ScopeKey:   domain.ScopeKey(root),
			SourcePath: txPath,
		},
		RawSessionID: testUUID1,
		Fidelity:     domain.SourceFidelityFull,
	}

	out, err := adapter.Parse(ctx, cand, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse failed: %+v %v", out, err)
	}
	draft := out.Draft
	assertValidDraftTree(t, draft)

	uPayload := draft.Nodes[0].Payload.(*domain.UserPayload)
	if len(uPayload.AttachmentIDs) != 3 || len(draft.RawAttachments) != 3 {
		t.Fatalf("expected 3 media attachments, got ids=%d refs=%d", len(uPayload.AttachmentIDs), len(draft.RawAttachments))
	}
	if draft.RawAttachments[0].Source.Kind != domain.AttachmentSourceUnresolved {
		t.Fatalf("expected unresolved source for unknown media, got %+v", draft.RawAttachments[0].Source)
	}
	if draft.RawAttachments[1].Source.Kind != domain.AttachmentSourceLocalFile || draft.RawAttachments[1].Source.Path != "/tmp/screen.png" {
		t.Fatalf("expected local_file source, got %+v", draft.RawAttachments[1].Source)
	}
	if draft.RawAttachments[2].Source.Kind != domain.AttachmentSourceInlineBytes || string(draft.RawAttachments[2].Source.Bytes) != string(imgBytes) || draft.RawAttachments[2].Source.MediaType != "image/png" {
		t.Fatalf("expected inline_bytes source, got %+v", draft.RawAttachments[2].Source)
	}
}

func TestR4_EmptyShellSessions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	adapter := antigravity.NewDesktop()

	cases := []struct {
		name    string
		content string
	}{
		{"empty_file", ""},
		{"whitespace_only", "   \n\t\n"},
		{"system_only", `{"type":"SYSTEM_MESSAGE","content":"reminder"}` + "\n"},
		{"metadata_only_user_input", `{"type":"USER_INPUT","content":"<ADDITIONAL_METADATA>only meta</ADDITIONAL_METADATA>"}` + "\n"},
		{"empty_planner_response", `{"type":"PLANNER_RESPONSE","status":"DONE"}` + "\n"},
		{"single_incomplete_first_line", `{"type":"USER_INPUT","content":"truncated`},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uuid := fmt.Sprintf("33333333-3333-4333-8333-3333333333%02d", i)
			txPath := writeTranscript(t, root, uuid, "transcript_full.jsonl", tc.content)
			cand := domain.DiscoveredCandidate{
				Locator: domain.SourceLocator{
					SourceKind: domain.SourceKindAntigravityDesktop,
					ScopeKey:   domain.ScopeKey(root),
					SourcePath: txPath,
				},
				RawSessionID: domain.RawSessionID(uuid),
				Fidelity:     domain.SourceFidelityFull,
			}
			out, err := adapter.Parse(ctx, cand, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Kind != domain.SourceParseOutcomeEmptyShell {
				t.Fatalf("expected EmptyShell, got %+v", out)
			}
		})
	}
}

func TestDiscover_TargetedPathsExcludedProjectsMissingAndCorruptSummaryDB(t *testing.T) {
	ctx := context.Background()
	adapter := antigravity.NewDesktop()

	// Missing root -> CompleteInventory with 0 candidates.
	missingRoot := filepath.Join(t.TempDir(), "nonexistent")
	scopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {missingRoot}},
	})
	if err != nil || len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryComplete || len(scopes[0].Candidates) != 0 {
		t.Fatalf("unexpected missing root result: %+v %v", scopes, err)
	}

	// Excluded projects + TargetedPath (root dir, conversation dir, direct file, unrelated file).
	root := t.TempDir()
	tx1 := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	writeTranscript(t, root, testUUID2, "transcript_full.jsonl", basicTranscriptLines())
	createSummaryDB(t, root, []summaryRow{
		{id: testUUID1, title: "Keep", workspaceURI: `["file:///work/keep"]`},
		{id: testUUID2, title: "Skip", workspaceURI: `["file:///work/excluded/sub"]`},
	})

	cfg := domain.SourceConfig{
		CustomRoots:      map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {root}},
		ExcludedProjects: []string{"/work/excluded"},
	}
	scopes, err = adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil || len(scopes) != 1 || len(scopes[0].Candidates) != 1 || scopes[0].Candidates[0].RawSessionID != testUUID1 {
		t.Fatalf("project exclusion mismatch: %+v %v", scopes, err)
	}

	// TargetedPath: conversation dir
	convDir := filepath.Join(root, "brain", testUUID1)
	tScopes, err := adapter.Discover(ctx, domain.TargetedPathScope(domain.SourceKindAntigravityDesktop, convDir), cfg)
	if err != nil || len(tScopes) != 1 || len(tScopes[0].Candidates) != 1 || string(tScopes[0].ScopeKey) != root {
		t.Fatalf("targeted conversation dir failed: %+v %v", tScopes, err)
	}

	// TargetedPath: direct transcript file
	fScopes, err := adapter.Discover(ctx, domain.TargetedPathScope("", tx1), cfg)
	if err != nil || len(fScopes) != 1 || len(fScopes[0].Candidates) != 1 || string(fScopes[0].ScopeKey) != root {
		t.Fatalf("targeted transcript file failed: %+v %v", fScopes, err)
	}

	// TargetedPath: unrelated file (e.g. ZCode db.sqlite) ignored when SourceKind is empty
	otherFile := filepath.Join(t.TempDir(), "db.sqlite")
	_ = os.WriteFile(otherFile, []byte("sqlite"), 0o644)
	nScopes, err := adapter.Discover(ctx, domain.TargetedPathScope("", otherFile), cfg)
	if err != nil || len(nScopes) != 0 {
		t.Fatalf("expected non-transcript file ignored, got %+v %v", nScopes, err)
	}

	// Corrupted summary DB -> InventoryIncomplete + FailedItem, candidate still discovered.
	corruptRoot := t.TempDir()
	writeTranscript(t, corruptRoot, testUUID1, "transcript_full.jsonl", basicTranscriptLines())
	if err := os.WriteFile(filepath.Join(corruptRoot, "conversation_summaries.db"), []byte("not-a-sqlite-db"), 0o644); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}
	cScopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {corruptRoot}},
	})
	if err != nil || len(cScopes) != 1 || cScopes[0].Status.Kind != domain.InventoryIncomplete || len(cScopes[0].FailedItems) != 1 || len(cScopes[0].Candidates) != 1 {
		t.Fatalf("corrupt summary DB handling mismatch: %+v %v", cScopes, err)
	}
}

func TestSummaryDB_PartialSchemaAndNestingDepthFallback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", basicTranscriptLines())

	// Partial schema with only conversation_id, title, nesting_depth (no parent_conversation_id / workspace_uris).
	dbPath := filepath.Join(root, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, nesting_depth INTEGER)`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?)`, testUUID1, "Minimal Schema Title", 2)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	_ = db.Close()

	adapter := antigravity.NewDesktop()
	cand := domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: domain.SourceKindAntigravityDesktop,
			ScopeKey:   domain.ScopeKey(root),
			SourcePath: txPath,
		},
		RawSessionID: testUUID1,
		Fidelity:     domain.SourceFidelityFull,
	}

	out, err := adapter.Parse(ctx, cand, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse failed: %+v %v", out, err)
	}
	if out.Draft.Title != "Minimal Schema Title" {
		t.Fatalf("expected title from partial schema, got %q", out.Draft.Title)
	}
	// Without parent_conversation_id, identity stays Primary so ValidateSessionTree passes.
	if out.Draft.Identity.Kind != domain.SessionIdentityPrimary {
		t.Fatalf("expected Primary identity when parent_conversation_id is absent, got %+v", out.Draft.Identity)
	}
	assertValidDraftTree(t, out.Draft)
}

func TestEdgeCases_MultiToolOutOfOrderUTF8TitleErrorStatusAndSummaryMetaFingerprint(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Non-UUID dir in brain must be ignored by Discover.
	if err := os.MkdirAll(filepath.Join(root, "brain", "not-a-uuid"), 0o755); err != nil {
		t.Fatalf("mkdir non-uuid: %v", err)
	}

	// 90 multi-byte runes separated by whitespace/newlines -> collapsed & truncated cleanly to 80 runes.
	longUTF8Prompt := strings.Repeat("测", 45) + "\n\t  " + strings.Repeat("试", 45)
	transcript := strings.Join([]string{
		fmt.Sprintf(`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":%q}`, longUTF8Prompt),
		`{"type":"RUN_COMMAND","source":"MODEL","step_index":3,"content":"second output"}`,
		`{"type":"VIEW_FILE","source":"MODEL","step_index":2,"content":"first output"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"tool_calls":[{"name":"VIEW_FILE","args":{"Path":"/a.go"}},{"name":"RUN_COMMAND","args":{"Cmd":"go test"}}]}`,
		`{"type":"ERROR_MESSAGE","step_index":4,"content":"fatal error"}`,
	}, "\n") + "\n"

	txPath := writeTranscript(t, root, testUUID1, "transcript_full.jsonl", transcript)
	adapter := antigravity.NewDesktop()
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{domain.SourceKindAntigravityDesktop: {root}},
	}

	scopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil || len(scopes) != 1 || len(scopes[0].Candidates) != 1 {
		t.Fatalf("expected 1 valid UUID candidate (ignoring non-uuid dir), got %+v %v", scopes, err)
	}

	out1, err := adapter.Parse(ctx, scopes[0].Candidates[0], nil)
	if err != nil || out1.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse 1 failed: %+v %v", out1, err)
	}
	assertValidDraftTree(t, out1.Draft)

	if len([]rune(out1.Draft.Title)) != 80 {
		t.Fatalf("expected fallback title truncated to 80 runes, got %d runes (%q)", len([]rune(out1.Draft.Title)), out1.Draft.Title)
	}
	if out1.Draft.TerminalStatus != domain.TerminalStatusErrorAborted {
		t.Fatalf("expected TerminalStatusErrorAborted, got %s", out1.Draft.TerminalStatus)
	}

	// Verify both out-of-order outputs paired to the exact right call indices (c001 -> first output, c002 -> second output).
	aNode := out1.Draft.Nodes[1].Payload.(*domain.AssistantPayload)
	tr1 := out1.Draft.Nodes[2].Payload.(*domain.ToolResultPayload)
	tr2 := out1.Draft.Nodes[3].Payload.(*domain.ToolResultPayload)
	if tr1.ToolCallID != aNode.Blocks[0].CallID || tr1.OutputText != "first output" {
		t.Fatalf("first tool call mismatch: %+v vs %+v", tr1, aNode.Blocks[0])
	}
	if tr2.ToolCallID != aNode.Blocks[1].CallID || tr2.OutputText != "second output" {
		t.Fatalf("second tool call mismatch: %+v vs %+v", tr2, aNode.Blocks[1])
	}

	// Summary DB metadata update without transcript change must change fingerprint and emit updated draft.
	prev := &domain.SyncState{
		Fingerprint: out1.Draft.Fingerprint,
		Fidelity:    out1.Draft.Fidelity,
		Cursor:      out1.Draft.Cursor,
	}
	createSummaryDB(t, root, []summaryRow{
		{id: testUUID1, title: "Updated DB Title", workspaceURI: `["file:///repo/updated"]`},
	})
	cand := scopes[0].Candidates[0]
	cand.Locator.SourcePath = txPath
	out2, err := adapter.Parse(ctx, cand, prev)
	if err != nil || out2.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("expected updated draft after summary DB change, got %+v %v", out2, err)
	}
	if out2.Draft.Title != "Updated DB Title" || out2.Draft.ProjectDir != "/repo/updated" {
		t.Fatalf("expected updated summary metadata, got title=%q project=%q", out2.Draft.Title, out2.Draft.ProjectDir)
	}
	assertValidDraftTree(t, out2.Draft)
}
