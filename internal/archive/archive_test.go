package archive_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/vault"
	_ "modernc.org/sqlite"
)

func openTestStore(t *testing.T, opts ...archive.Option) (*archive.Store, *vault.Vault, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := vault.New(filepath.Join(dir, "blobs"), vault.WithProtectionWindow(0))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	dbPath := filepath.Join(dir, "archive.db")
	s, err := archive.Open(dbPath, v, opts...)
	if err != nil {
		t.Fatalf("archive.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, v, dbPath
}

func makeRichDraft(
	kind domain.SourceKind,
	scope domain.ScopeKey,
	rawID domain.RawSessionID,
	now time.Time,
	archivedHash domain.ContentHash,
	archivedSize int64,
) domain.SessionDraft {
	dur := int64(325)
	exitZero := 0
	ended := now.Add(5 * time.Minute)
	return domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator: domain.SourceLocator{
				SourceKind: kind,
				ScopeKey:   scope,
				SourcePath: "/source/logs/session.jsonl",
			},
			RawSessionID:   rawID,
			Title:          "Investigate Storage Layer",
			ProjectDir:     "/work/engram/core",
			StartedAt:      now,
			EndedAt:        &ended,
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.PrimaryIdentity(),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeSideChat,
			RootNodeID:     "n1",
			ActiveHeadID:   "n6",
			Nodes: []domain.Node{
				{
					ID:             "n1",
					Ordinal:        0,
					CreatedAt:      &now,
					ContextCues:    &domain.NodeContextCues{WorkingDir: "/work/engram/core", GitBranch: "main"},
					Visibility:     domain.VisibilityHidden,
					InModelContext: true,
					Payload: &domain.SystemPayload{
						Kind:    domain.SystemEventSystemPrompt,
						Content: "system instructions",
						Usage:   &domain.TokenUsage{InputTokens: 15, OutputTokens: 0},
					},
				},
				{
					ID:             "n2",
					ParentID:       "n1",
					Ordinal:        0,
					CreatedAt:      &now,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.UserPayload{
						Input:         domain.PromptInput("Inspect screenshot and README"),
						AttachmentIDs: []domain.AttachmentID{"att-1"},
						ReferencedFiles: []domain.FileReference{
							{Path: "/work/engram/README.md", Filename: "README.md", MediaType: "text/markdown"},
						},
					},
				},
				{
					ID:             "n3",
					ParentID:       "n2",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.AssistantPayload{
						Blocks: []domain.AssistantBlock{
							domain.ThinkingBlock("Reviewing inputs"),
							domain.TextBlock("Running diagnostics"),
							domain.ToolCallBlock("tc-1", "bash", `{"cmd":"go test ./..."}`),
						},
						Model:      &domain.ModelIdentity{Provider: "anthropic", ModelID: "claude-sonnet-4", Variant: "thinking"},
						StopReason: &domain.StopReason{Kind: domain.StopReasonOther, Label: "custom_stop"},
						DurationMs: &dur,
						Usage: &domain.TokenUsage{
							InputTokens:      120,
							OutputTokens:     45,
							CacheReadTokens:  800,
							CacheWriteTokens: 50,
							ReasoningTokens:  12,
						},
					},
				},
				{
					ID:             "n4",
					ParentID:       "n3",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.ToolResultPayload{
						ToolCallID:    "tc-1",
						ToolName:      "bash",
						OutputText:    "all tests passed",
						AttachmentIDs: []domain.AttachmentID{"att-2"},
						AffectedPaths: []string{"/work/engram/internal/archive/store.go"},
						Outcome:       domain.ToolFailed("partial warning"),
						NestedUsage:   &domain.TokenUsage{InputTokens: 10, OutputTokens: 5},
					},
				},
				{
					ID:             "n5",
					ParentID:       "n4",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: false,
					Payload: &domain.SystemPayload{
						Kind:    domain.SystemEventConfigOrModelChange,
						Content: "switched model",
					},
				},
				{
					ID:             "n6",
					ParentID:       "n5",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.CompactPayload{
						Summary:         "Compacted turns 1..3",
						FirstKeptNodeID: "n4",
						Usage:           &domain.TokenUsage{InputTokens: 30, OutputTokens: 20},
					},
				},
				{
					ID:             "n3-alt",
					ParentID:       "n2",
					Ordinal:        1,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.UserPayload{
						Input: domain.DirectCommandInput("git status", "clean", &exitZero),
					},
				},
				{
					ID:             "n4-alt",
					ParentID:       "n3-alt",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.BranchSummaryPayload{
						Summary:    "Summary of main branch",
						FromNodeID: "n4",
					},
				},
				{
					ID:             "n5-alt",
					ParentID:       "n4-alt",
					Ordinal:        0,
					Visibility:     domain.VisibilityHidden,
					InModelContext: false,
					Payload: &domain.ContextEditPayload{
						TargetNodeID: "n3-alt",
						Operation:    domain.ReplaceEdit("redacted"),
					},
				},
				{
					ID:             "n6-alt",
					ParentID:       "n5-alt",
					Ordinal:        0,
					Visibility:     domain.VisibilityHidden,
					InModelContext: false,
					Payload: &domain.ContextEditPayload{
						TargetNodeID: "n4-alt",
						Operation:    domain.OmitEdit(),
					},
				},
			},
			Bookmarks: []domain.NodeBookmark{
				{NodeID: "n4", Label: "tool check", CreatedAt: now.Add(time.Minute)},
			},
			Fingerprint: "fp-rich-v1",
			Fidelity:    domain.SourceFidelityFull,
			Cursor:      "cursor-v1",
		},
		Attachments: []domain.SessionAttachment{
			{
				AttachmentID: "att-1",
				NodeID:       "n2",
				MediaType:    "image/png",
				OriginalName: "screen.png",
				OriginalPath: "/tmp/screen.png",
				State:        domain.ArchivedAttachmentState(archivedHash, archivedSize),
			},
			{
				AttachmentID: "att-2",
				NodeID:       "n4",
				MediaType:    "image/jpeg",
				OriginalPath: "/tmp/missing.jpg",
				State:        domain.MissingAttachmentState("file not found"),
			},
		},
	}
}

func makeMinimalDraft(
	kind domain.SourceKind,
	scope domain.ScopeKey,
	rawID domain.RawSessionID,
	title, projectDir string,
	startedAt time.Time,
	fp domain.ContentHash,
	fidelity domain.SourceFidelity,
) domain.SessionDraft {
	return domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator: domain.SourceLocator{
				SourceKind: kind,
				ScopeKey:   scope,
				SourcePath: "/src/" + string(rawID),
			},
			RawSessionID:   rawID,
			Title:          title,
			ProjectDir:     projectDir,
			StartedAt:      startedAt,
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.PrimaryIdentity(),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeStandard,
			RootNodeID:     "n1",
			ActiveHeadID:   "n2",
			Nodes: []domain.Node{
				{
					ID:             "n1",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload:        &domain.UserPayload{Input: domain.PromptInput("hello")},
				},
				{
					ID:             "n2",
					ParentID:       "n1",
					Ordinal:        0,
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload:        &domain.AssistantPayload{Blocks: []domain.AssistantBlock{domain.TextBlock("world")}},
				},
			},
			Fingerprint: fp,
			Fidelity:    fidelity,
		},
	}
}

func TestArchiveFullRoundTripSchemaWALAndValidation(t *testing.T) {
	ctx := context.Background()
	syncTime := time.Date(2026, 4, 10, 14, 30, 0, 123456789, time.UTC)
	store, v, dbPath := openTestStore(t, archive.WithClock(func() time.Time { return syncTime }))

	att, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-1",
		NodeID:       "n2",
		Source:       domain.InlineAttachmentSource([]byte("png-data"), "image/png", "screen.png"),
	})
	if err != nil {
		t.Fatalf("vault.Archive: %v", err)
	}

	startedAt := time.Date(2026, 4, 10, 12, 0, 0, 500000000, time.UTC)
	draft := makeRichDraft(domain.SourceKindZCode, "/home/dev/.zcode/db.sqlite", "sess-rich", startedAt, att.State.ContentHash, att.State.ByteSize)

	outcome, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: draft})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if outcome.Kind != domain.UpsertOutcomeAdded {
		t.Fatalf("Upsert outcome = %+v, want Added", outcome)
	}

	got, err := store.Get(ctx, outcome.SessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	want := domain.BuildSessionFromDraft(draft, domain.SourceStatusOnline, syncTime)
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", *got, want)
	}

	// Verify GetSyncState matches stored sync state.
	syncState, err := store.GetSyncState(ctx, outcome.SessionID)
	if err != nil {
		t.Fatalf("GetSyncState: %v", err)
	}
	if *syncState != want.SyncState {
		t.Fatalf("GetSyncState = %+v, want %+v", *syncState, want.SyncState)
	}

	// Verify WAL mode and zero raw log snapshot columns (R1).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw db: %v", err)
	}
	defer rawDB.Close()

	var journalMode string
	if err := rawDB.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	rows, err := rawDB.Query(`PRAGMA table_info(sessions);`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name, ctype string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "raw_log" || name == "raw_snapshot" || name == "raw_jsonl" {
			t.Fatalf("R1 violation: unexpected raw log column %q in sessions table", name)
		}
	}

	// Verify R6 tree invariant violation is rejected on Upsert.
	badDraft := draft
	badDraft.Draft.RawSessionID = "sess-bad"
	badDraft.Draft.ActiveHeadID = "missing-node"
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: badDraft}); !errors.Is(err, domain.ErrTreeInvariantViolation) {
		t.Fatalf("expected ErrTreeInvariantViolation on invalid upsert, got %v", err)
	}

	// Verify R6 boundary validation on Get rejects corrupted DB state.
	if _, err := rawDB.Exec(`UPDATE sessions SET active_head_id = 'corrupted-head' WHERE id = ?`, string(outcome.SessionID)); err != nil {
		t.Fatalf("tamper active_head_id: %v", err)
	}
	if _, err := store.Get(ctx, outcome.SessionID); !errors.Is(err, domain.ErrTreeInvariantViolation) {
		t.Fatalf("expected ErrTreeInvariantViolation on corrupted reload, got %v", err)
	}
}

func TestArchiveDeterministicIDIsolation_R2(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openTestStore(t)
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	dDesktop := makeMinimalDraft(domain.SourceKindAntigravityDesktop, "/home/u/.gemini/antigravity", "same-raw-id", "Desktop", "/p1", now, "fp1", domain.SourceFidelityFull)
	dCLI := makeMinimalDraft(domain.SourceKindAntigravityCLI, "/home/u/.gemini/antigravity", "same-raw-id", "CLI", "/p1", now, "fp2", domain.SourceFidelityFull)
	dOtherScope := makeMinimalDraft(domain.SourceKindAntigravityDesktop, "/other/.gemini/antigravity", "same-raw-id", "OtherScope", "/p2", now, "fp3", domain.SourceFidelityFull)

	out1, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dDesktop})
	if err != nil {
		t.Fatal(err)
	}
	out2, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dCLI})
	if err != nil {
		t.Fatal(err)
	}
	out3, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dOtherScope})
	if err != nil {
		t.Fatal(err)
	}

	if out1.SessionID == out2.SessionID || out1.SessionID == out3.SessionID || out2.SessionID == out3.SessionID {
		t.Fatalf("R2 collision: ids must be distinct: %s, %s, %s", out1.SessionID, out2.SessionID, out3.SessionID)
	}

	s1, err := store.Get(ctx, out1.SessionID)
	if err != nil || s1.Title != "Desktop" {
		t.Fatalf("session 1 corrupted: %v, %+v", err, s1)
	}
	s2, err := store.Get(ctx, out2.SessionID)
	if err != nil || s2.Title != "CLI" {
		t.Fatalf("session 2 corrupted: %v, %+v", err, s2)
	}
	s3, err := store.Get(ctx, out3.SessionID)
	if err != nil || s3.Title != "OtherScope" {
		t.Fatalf("session 3 corrupted: %v, %+v", err, s3)
	}
}

func TestArchiveUpsertIdempotentAppendForceAndAntiDowngrade_R4(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openTestStore(t)
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	// Start with TruncatedOnly so we can verify upgrade -> Full -> downgrade blocked.
	draft := makeMinimalDraft(domain.SourceKindAntigravityCLI, "/scope", "sess-r4", "Initial", "/work", now, "fp-1", domain.SourceFidelityTruncatedOnly)
	outAdd, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: draft})
	if err != nil || outAdd.Kind != domain.UpsertOutcomeAdded {
		t.Fatalf("initial upsert = (%+v, %v), want Added", outAdd, err)
	}

	// Same fingerprint -> Skipped.
	outSkip, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: draft})
	if err != nil || outSkip.Kind != domain.UpsertOutcomeSkipped {
		t.Fatalf("repeat upsert = (%+v, %v), want Skipped", outSkip, err)
	}

	// Upgrade to Full with 2 appended nodes and moved activeHeadId -> Updated(AppendedNodes=2).
	upgraded := draft
	upgraded.Draft.Fidelity = domain.SourceFidelityFull
	upgraded.Draft.Fingerprint = "fp-2"
	upgraded.Draft.ActiveHeadID = "n4"
	upgraded.Draft.Nodes = append(append([]domain.Node(nil), draft.Draft.Nodes...),
		domain.Node{ID: "n3", ParentID: "n2", Ordinal: 0, Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("follow-up")}},
		domain.Node{ID: "n4", ParentID: "n3", Ordinal: 0, Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.AssistantPayload{Blocks: []domain.AssistantBlock{domain.TextBlock("done")}}},
	)
	outUpd, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: upgraded})
	if err != nil || outUpd.Kind != domain.UpsertOutcomeUpdated || outUpd.AppendedNodes != 2 {
		t.Fatalf("incremental update = (%+v, %v), want Updated(AppendedNodes=2)", outUpd, err)
	}

	got, err := store.Get(ctx, outAdd.SessionID)
	if err != nil || got.ActiveHeadID != "n4" || len(got.Nodes) != 4 || got.SyncState.Fidelity != domain.SourceFidelityFull {
		t.Fatalf("unexpected state after upgrade: %v, head=%s nodes=%d fidelity=%s", err, got.ActiveHeadID, len(got.Nodes), got.SyncState.Fidelity)
	}

	// Force rebuild at same Full fidelity -> Rebuilt.
	outRebuilt, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: upgraded, Force: true})
	if err != nil || outRebuilt.Kind != domain.UpsertOutcomeRebuilt {
		t.Fatalf("force rebuild = (%+v, %v), want Rebuilt", outRebuilt, err)
	}

	// Downgrade Full -> TruncatedOnly must be blocked even with Force=true (R4).
	downgrade := draft
	downgrade.Draft.Fingerprint = "fp-3"
	for _, force := range []bool{false, true} {
		if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: downgrade, Force: force}); !errors.Is(err, domain.ErrFidelityDowngradeBlocked) {
			t.Fatalf("downgrade (force=%v) err = %v, want ErrFidelityDowngradeBlocked", force, err)
		}
	}

	// Original Full archive must remain completely untouched.
	after, err := store.Get(ctx, outAdd.SessionID)
	if err != nil || len(after.Nodes) != 4 || after.SyncState.Fidelity != domain.SourceFidelityFull {
		t.Fatalf("Full archive mutated after blocked downgrade: %+v, err=%v", after, err)
	}
}

func TestArchiveMarkMissingOutsideScoped_R5(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openTestStore(t)
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	dA1 := makeMinimalDraft(domain.SourceKindZCode, "/scope-a/db.sqlite", "s1", "A1", "/p", now, "fp-a1", domain.SourceFidelityFull)
	dA2 := makeMinimalDraft(domain.SourceKindZCode, "/scope-a/db.sqlite", "s2", "A2", "/p", now, "fp-a2", domain.SourceFidelityFull)
	dB1 := makeMinimalDraft(domain.SourceKindZCode, "/scope-b/db.sqlite", "s1", "B1", "/p", now, "fp-b1", domain.SourceFidelityFull)
	dC1 := makeMinimalDraft(domain.SourceKindAntigravityCLI, "/scope-a/db.sqlite", "s1", "C1", "/p", now, "fp-c1", domain.SourceFidelityFull)

	oA1, _ := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dA1})
	oA2, _ := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dA2})
	oB1, _ := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dB1})
	oC1, _ := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dC1})

	// Only A1 is online in (ZCode, /scope-a/db.sqlite) -> only A2 transitions Online -> Missing.
	marked, err := store.MarkMissingOutside(ctx, domain.SourceKindZCode, "/scope-a/db.sqlite", map[domain.SessionID]struct{}{
		oA1.SessionID: {},
	})
	if err != nil || marked != 1 {
		t.Fatalf("MarkMissingOutside = (%d, %v), want (1, nil)", marked, err)
	}

	checkStatus := func(id domain.SessionID, want domain.SourceStatus) {
		t.Helper()
		s, err := store.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		if s.SourceStatus != want {
			t.Fatalf("session %s status = %q, want %q", id, s.SourceStatus, want)
		}
	}
	checkStatus(oA1.SessionID, domain.SourceStatusOnline)
	checkStatus(oA2.SessionID, domain.SourceStatusMissing)
	checkStatus(oB1.SessionID, domain.SourceStatusOnline)
	checkStatus(oC1.SessionID, domain.SourceStatusOnline)

	// Re-upserting A2 with same fingerprint restores Missing -> Online.
	restored, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: dA2})
	if err != nil || restored.Kind != domain.UpsertOutcomeUpdated {
		t.Fatalf("restore missing session = (%+v, %v), want Updated", restored, err)
	}
	checkStatus(oA2.SessionID, domain.SourceStatusOnline)
}

func TestArchiveSubagentWeakLinkAndDeletePoliciesWithSharedForkBlobs_R8_R9(t *testing.T) {
	ctx := context.Background()
	store, v, _ := openTestStore(t)
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	scope := domain.ScopeKey("/home/dev/.zcode/db.sqlite")
	parentID := domain.DeriveSessionID(domain.SourceKindZCode, scope, "parent")
	child1ID := domain.DeriveSessionID(domain.SourceKindZCode, scope, "child-1")

	// 1. Subagent arrives BEFORE parent (R9 weak link, no FK failure).
	child1 := makeMinimalDraft(domain.SourceKindZCode, scope, "child-1", "Child 1", "/work", now.Add(time.Minute), "fp-c1", domain.SourceFidelityFull)
	child1.Draft.Identity = domain.SubagentIdentity(parentID, "parent", "tc-sub-1")
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: child1}); err != nil {
		t.Fatalf("insert orphan subagent before parent: %v", err)
	}

	grandchild := makeMinimalDraft(domain.SourceKindZCode, scope, "grandchild-1", "Grandchild 1", "/work", now.Add(2*time.Minute), "fp-gc1", domain.SourceFidelityFull)
	grandchild.Draft.Identity = domain.SubagentIdentity(child1ID, "child-1", "")
	outGC, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: grandchild})
	if err != nil {
		t.Fatalf("insert grandchild: %v", err)
	}

	// 2. Parent arrives later -> FindChildren automatically associates child-1 without rewriting child.
	sharedBytes := []byte("shared-fork-screenshot")
	uniqueBytes := []byte("parent-only-screenshot")
	attShared, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-shared", NodeID: "n1",
		Source: domain.InlineAttachmentSource(sharedBytes, "image/png", "shared.png"),
	})
	if err != nil {
		t.Fatal(err)
	}
	attUnique, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-unique", NodeID: "n1",
		Source: domain.InlineAttachmentSource(uniqueBytes, "image/png", "unique.png"),
	})
	if err != nil {
		t.Fatal(err)
	}

	parent := makeMinimalDraft(domain.SourceKindZCode, scope, "parent", "Parent", "/work", now, "fp-p", domain.SourceFidelityFull)
	parent.Draft.Nodes[0].Payload = &domain.UserPayload{
		Input:         domain.PromptInput("root with images"),
		AttachmentIDs: []domain.AttachmentID{"att-shared", "att-unique"},
	}
	parent.Attachments = []domain.SessionAttachment{attShared, attUnique}
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: parent}); err != nil {
		t.Fatalf("insert parent: %v", err)
	}

	children, err := store.FindChildren(ctx, parentID)
	if err != nil || len(children) != 1 || children[0].ID != child1ID || children[0].ChildSubagentCount != 1 {
		t.Fatalf("FindChildren(parent) = (%+v, %v), want 1 child with 1 grandchild", children, err)
	}

	// Forked session shares attShared blob.
	fork := makeMinimalDraft(domain.SourceKindZCode, scope, "fork-1", "Fork 1", "/work", now.Add(3*time.Minute), "fp-fork", domain.SourceFidelityFull)
	fork.Draft.Origin = domain.ForkedFromOrigin(parentID, "n1")
	fork.Draft.Nodes[0].Payload = &domain.UserPayload{
		Input:         domain.PromptInput("forked prompt"),
		AttachmentIDs: []domain.AttachmentID{"att-shared"},
	}
	fork.Attachments = []domain.SessionAttachment{attShared}
	outFork, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: fork})
	if err != nil {
		t.Fatalf("insert fork: %v", err)
	}

	// 3. Default / RequireDecision delete is blocked by HasChildSubagentsError.
	_, err = store.Delete(ctx, domain.DeleteSessionCommand{SessionID: parentID})
	var hasChildrenErr *domain.HasChildSubagentsError
	if !errors.As(err, &hasChildrenErr) || !errors.Is(err, domain.ErrHasChildSubagents) || len(hasChildrenErr.ChildIDs) != 1 || hasChildrenErr.ChildIDs[0] != child1ID {
		t.Fatalf("default Delete err = %v, want HasChildSubagentsError{%s}", err, child1ID)
	}

	// 4. DetachChildren deletes only parent, keeps child-1, reclaims ONLY uniqueBytes (sharedBytes survives for Fork!).
	detachOut, err := store.Delete(ctx, domain.DeleteSessionCommand{
		SessionID:      parentID,
		SubagentPolicy: domain.SubagentDeleteDetachChildren,
		PruneOrphans:   true,
	})
	if err != nil {
		t.Fatalf("DetachChildren delete: %v", err)
	}
	if len(detachOut.DeletedSessionIDs) != 1 || detachOut.DeletedSessionIDs[0] != parentID ||
		len(detachOut.DetachedChildIDs) != 1 || detachOut.DetachedChildIDs[0] != child1ID ||
		detachOut.ReclaimedBlobCount != 1 {
		t.Fatalf("unexpected DetachChildren outcome: %+v", detachOut)
	}

	// Verify shared blob still readable offline and unique blob reclaimed (R8).
	if got, err := v.Read(ctx, attShared.State.ContentHash); err != nil || !bytes.Equal(got, sharedBytes) {
		t.Fatalf("shared fork blob must survive parent deletion: err=%v", err)
	}
	if _, err := v.Read(ctx, attUnique.State.ContentHash); err == nil {
		t.Fatalf("parent-only unique blob should have been reclaimed")
	}
	// Detached child still readable.
	if _, err := store.Get(ctx, child1ID); err != nil {
		t.Fatalf("detached child must remain readable: %v", err)
	}

	// 5. Re-insert parent and test multi-level CascadeChildren (parent -> child-1 -> grandchild-1).
	parentNoAtt := makeMinimalDraft(domain.SourceKindZCode, scope, "parent", "Parent Restored", "/work", now, "fp-p2", domain.SourceFidelityFull)
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: parentNoAtt}); err != nil {
		t.Fatalf("re-insert parent: %v", err)
	}

	cascadeOut, err := store.Delete(ctx, domain.DeleteSessionCommand{
		SessionID:      parentID,
		SubagentPolicy: domain.SubagentDeleteCascadeChildren,
		PruneOrphans:   true,
	})
	if err != nil {
		t.Fatalf("CascadeChildren delete: %v", err)
	}
	if len(cascadeOut.DeletedSessionIDs) != 3 {
		t.Fatalf("expected 3 deleted sessions (parent+child+grandchild), got %+v", cascadeOut.DeletedSessionIDs)
	}
	for _, goneID := range []domain.SessionID{parentID, child1ID, outGC.SessionID} {
		if _, err := store.Get(ctx, goneID); !errors.Is(err, domain.ErrSessionNotFound) {
			t.Fatalf("expected %s to be deleted, got err=%v", goneID, err)
		}
	}

	// 6. Delete Fork session -> shared blob is now unreferenced and reclaimed (R8).
	forkDelOut, err := store.Delete(ctx, domain.DeleteSessionCommand{
		SessionID:    outFork.SessionID,
		PruneOrphans: true,
	})
	if err != nil {
		t.Fatalf("delete fork: %v", err)
	}
	if forkDelOut.ReclaimedBlobCount != 1 {
		t.Fatalf("expected shared blob reclaimed after deleting final holder, got %+v", forkDelOut)
	}
	if _, err := v.Read(ctx, attShared.State.ContentHash); err == nil {
		t.Fatalf("shared blob should have been reclaimed once all references were deleted")
	}

	// Deleting nonexistent session returns ErrSessionNotFound.
	if _, err := store.Delete(ctx, domain.DeleteSessionCommand{SessionID: "nonexistent"}); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("delete missing session err = %v, want ErrSessionNotFound", err)
	}

	// Standalone PruneOrphans reclaims unreferenced vault blobs.
	orphanAtt, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "orphan", NodeID: "n1",
		Source: domain.InlineAttachmentSource([]byte("dangling"), "image/png", "d.png"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pruneOut, err := store.PruneOrphans(ctx)
	if err != nil || pruneOut.ReclaimedBlobCount != 1 || pruneOut.ReclaimedBytes != int64(len("dangling")) {
		t.Fatalf("PruneOrphans = (%+v, %v), want count=1 bytes=%d", pruneOut, err, len("dangling"))
	}
	if _, err := v.Read(ctx, orphanAtt.State.ContentHash); err == nil {
		t.Fatalf("dangling blob should have been pruned")
	}
}

func TestArchiveListFiltersAndOrdering(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openTestStore(t)
	base := time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC)

	// Session 1: ZCode, Standard, /work/app, has compaction + missing attachment + subagent, online.
	s1 := makeMinimalDraft(domain.SourceKindZCode, "/z", "s1", "Auth Refactor", "/work/app", base, "fp1", domain.SourceFidelityFull)
	s1.Draft.Nodes = append(s1.Draft.Nodes, domain.Node{
		ID: "n3", ParentID: "n2", Ordinal: 0, Visibility: domain.VisibilityVisible, InModelContext: true,
		Payload: &domain.CompactPayload{Summary: "sum", FirstKeptNodeID: "n2"},
	})
	s1.Draft.ActiveHeadID = "n3"
	s1.Draft.Nodes[0].Payload = &domain.UserPayload{Input: domain.PromptInput("hi"), AttachmentIDs: []domain.AttachmentID{"m1"}}
	s1.Attachments = []domain.SessionAttachment{{
		AttachmentID: "m1", NodeID: "n1", MediaType: "image/png", State: domain.MissingAttachmentState("gone"),
	}}
	o1, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: s1})
	if err != nil {
		t.Fatal(err)
	}

	// Session 2: ZCode subagent of s1, nested dir /work/app/sub, newer timestamp.
	s2 := makeMinimalDraft(domain.SourceKindZCode, "/z", "s2", "Subagent Helper", "/work/app/sub", base.Add(time.Hour), "fp2", domain.SourceFidelityFull)
	s2.Draft.Identity = domain.SubagentIdentity(o1.SessionID, "s1", "")
	o2, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: s2})
	if err != nil {
		t.Fatal(err)
	}

	// Session 3: AntigravityCLI, SideChat, /work/app-other (must NOT match /work/app!), missing source.
	s3 := makeMinimalDraft(domain.SourceKindAntigravityCLI, "/ag", "s3", "Quick auth question", "/work/app-other", base.Add(2*time.Hour), "fp3", domain.SourceFidelityFull)
	s3.Draft.Mode = domain.SessionModeSideChat
	o3, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: s3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkMissingOutside(ctx, domain.SourceKindAntigravityCLI, "/ag", nil); err != nil {
		t.Fatal(err)
	}

	// Unfiltered list returns deterministic started_at DESC order: s3, s2, s1.
	all, err := store.List(ctx, domain.SessionFilter{})
	if err != nil || len(all) != 3 {
		t.Fatalf("List all = (%d, %v), want 3", len(all), err)
	}
	if all[0].ID != o3.SessionID || all[1].ID != o2.SessionID || all[2].ID != o1.SessionID {
		t.Fatalf("unexpected order: %s, %s, %s", all[0].ID, all[1].ID, all[2].ID)
	}
	if all[2].ChildSubagentCount != 1 || all[2].CompactionCount != 1 || all[2].MissingAttachmentCount != 1 || all[2].IsSubagent {
		t.Fatalf("unexpected derived counts on s1: %+v", all[2])
	}
	if !all[1].IsSubagent || all[0].Mode != domain.SessionModeSideChat {
		t.Fatalf("unexpected flags on s2/s3: %+v / %+v", all[1], all[0])
	}

	boolPtr := func(b bool) *bool { return &b }
	kindCLI := domain.SourceKindAntigravityCLI
	modeSide := domain.SessionModeSideChat
	from := base.Add(30 * time.Minute)
	to := base.Add(90 * time.Minute)

	cases := []struct {
		name   string
		filter domain.SessionFilter
		want   []domain.SessionID
	}{
		{"SourceKind", domain.SessionFilter{SourceKind: &kindCLI}, []domain.SessionID{o3.SessionID}},
		{"Mode SideChat", domain.SessionFilter{Mode: &modeSide}, []domain.SessionID{o3.SessionID}},
		{"ProjectDir boundary", domain.SessionFilter{ProjectDir: "/work/app/"}, []domain.SessionID{o2.SessionID, o1.SessionID}},
		{"Time window From+To", domain.SessionFilter{From: &from, To: &to}, []domain.SessionID{o2.SessionID}},
		{"TitleQuery case-insensitive", domain.SessionFilter{TitleQuery: "AUTH"}, []domain.SessionID{o3.SessionID, o1.SessionID}},
		{"HasSubagents=true", domain.SessionFilter{HasSubagents: boolPtr(true)}, []domain.SessionID{o1.SessionID}},
		{"HasSubagents=false", domain.SessionFilter{HasSubagents: boolPtr(false)}, []domain.SessionID{o3.SessionID, o2.SessionID}},
		{"HasCompactions=true", domain.SessionFilter{HasCompactions: boolPtr(true)}, []domain.SessionID{o1.SessionID}},
		{"HasMissingAttachments=true", domain.SessionFilter{HasMissingAttachments: boolPtr(true)}, []domain.SessionID{o1.SessionID}},
		{"SourceMissing=true", domain.SessionFilter{SourceMissing: boolPtr(true)}, []domain.SessionID{o3.SessionID}},
		{"SourceMissing=false", domain.SessionFilter{SourceMissing: boolPtr(false)}, []domain.SessionID{o2.SessionID, o1.SessionID}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.List(ctx, tc.filter)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d sessions, want %d (%+v)", len(got), len(tc.want), got)
			}
			for i := range tc.want {
				if got[i].ID != tc.want[i] {
					t.Fatalf("got[%d]=%s, want %s", i, got[i].ID, tc.want[i])
				}
			}
		})
	}
}

func TestArchiveConcurrentWALReadsAndWriteLockContention_R8(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "archive.db")

	// Custom vault that signals when PruneOrphans runs under the archive write lock,
	// letting us deterministically test both lock contention and lock-free WAL reads.
	entered := make(chan struct{})
	release := make(chan struct{})
	blockingVault := &hookVault{
		onPrune: func() {
			close(entered)
			<-release
		},
	}

	store1, err := archive.Open(dbPath, blockingVault, archive.WithLockTimeout(0))
	if err != nil {
		t.Fatalf("Open store1: %v", err)
	}
	defer store1.Close()

	store2, err := archive.Open(dbPath, nil, archive.WithLockTimeout(0))
	if err != nil {
		t.Fatalf("Open store2: %v", err)
	}
	defer store2.Close()

	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	d1 := makeMinimalDraft(domain.SourceKindZCode, "/z", "s1", "Seed", "/work", now, "fp-1", domain.SourceFidelityFull)
	out1, err := store1.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d1})
	if err != nil {
		t.Fatalf("seed upsert: %v", err)
	}

	// Hold the archive write lock via store1.PruneOrphans in background goroutine.
	pruneDone := make(chan error, 1)
	go func() {
		_, err := store1.PruneOrphans(ctx)
		pruneDone <- err
	}()
	<-entered

	// 1. Same-store goroutine write must fail immediately with ErrArchiveWriteLockBusy.
	d2 := makeMinimalDraft(domain.SourceKindZCode, "/z", "s2", "Contender 1", "/work", now, "fp-2", domain.SourceFidelityFull)
	if _, err := store1.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d2}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("same-store contended Upsert err = %v, want ErrArchiveWriteLockBusy", err)
	}

	// 2. Second Store handle (separate flock fd) must ALSO fail immediately with ErrArchiveWriteLockBusy.
	if _, err := store2.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d2}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("cross-handle contended Upsert err = %v, want ErrArchiveWriteLockBusy", err)
	}
	if _, err := store2.MarkMissingOutside(ctx, domain.SourceKindZCode, "/z", nil); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("cross-handle contended MarkMissingOutside err = %v, want ErrArchiveWriteLockBusy", err)
	}
	if _, err := store2.Delete(ctx, domain.DeleteSessionCommand{SessionID: out1.SessionID}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("cross-handle contended Delete err = %v, want ErrArchiveWriteLockBusy", err)
	}

	// 3. Concurrent WAL reads MUST succeed without waiting on the write lock!
	var wg sync.WaitGroup
	readErrs := make(chan error, 12)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store2.Get(ctx, out1.SessionID); err != nil {
				readErrs <- fmt.Errorf("Get: %w", err)
			}
			if list, err := store2.List(ctx, domain.SessionFilter{}); err != nil || len(list) != 1 {
				readErrs <- fmt.Errorf("List: len=%d err=%v", len(list), err)
			}
			if _, err := store2.GetSyncState(ctx, out1.SessionID); err != nil {
				readErrs <- fmt.Errorf("GetSyncState: %w", err)
			}
		}()
	}
	wg.Wait()
	close(readErrs)
	for err := range readErrs {
		t.Fatalf("WAL concurrent read failed while write lock held: %v", err)
	}

	// Release lock and verify subsequent writes succeed.
	close(release)
	if err := <-pruneDone; err != nil {
		t.Fatalf("PruneOrphans: %v", err)
	}
	if _, err := store2.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d2}); err != nil {
		t.Fatalf("Upsert after lock release: %v", err)
	}
}

type hookVault struct {
	onPrune func()
}

func (h *hookVault) Archive(context.Context, domain.RawAttachmentRef) (domain.SessionAttachment, error) {
	return domain.SessionAttachment{}, nil
}

func (h *hookVault) Read(context.Context, domain.ContentHash) ([]byte, error) {
	return nil, nil
}

func (h *hookVault) PruneOrphans(context.Context, map[domain.ContentHash]struct{}) (domain.PruneOutcome, error) {
	if h.onPrune != nil {
		h.onPrune()
	}
	return domain.PruneOutcome{}, nil
}

func makeBench1000Draft(rawID domain.RawSessionID, fp domain.ContentHash) domain.SessionDraft {
	const nodeCount = 1000
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	nodes := make([]domain.Node, nodeCount)
	var attachments []domain.SessionAttachment
	var bookmarks []domain.NodeBookmark

	for i := 0; i < nodeCount; i++ {
		id := domain.NodeID(fmt.Sprintf("n%d", i))
		var parentID domain.NodeID
		if i > 0 {
			if i == 500 {
				parentID = "n100"
			} else {
				parentID = domain.NodeID(fmt.Sprintf("n%d", i-1))
			}
		}
		var payload domain.NodePayload
		switch {
		case i > 0 && i%200 == 0:
			kept := domain.NodeID(fmt.Sprintf("n%d", i-50))
			if i == 500 {
				kept = "n100"
			}
			payload = &domain.CompactPayload{Summary: "compact summary", FirstKeptNodeID: kept}
		case i%100 == 50:
			attID := domain.AttachmentID(fmt.Sprintf("att-%d", i))
			attachments = append(attachments, domain.SessionAttachment{
				AttachmentID: attID,
				NodeID:       id,
				MediaType:    "image/png",
				State:        domain.ArchivedAttachmentState("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", 2048),
			})
			payload = &domain.UserPayload{Input: domain.PromptInput("prompt with image"), AttachmentIDs: []domain.AttachmentID{attID}}
			bookmarks = append(bookmarks, domain.NodeBookmark{NodeID: id, Label: "bm", CreatedAt: now})
		case i%2 == 0:
			payload = &domain.UserPayload{Input: domain.PromptInput("hello world")}
		default:
			payload = &domain.AssistantPayload{
				Blocks: []domain.AssistantBlock{domain.TextBlock("assistant reply text")},
				Usage:  &domain.TokenUsage{InputTokens: 100, OutputTokens: 50},
			}
		}
		nodes[i] = domain.Node{
			ID:             id,
			ParentID:       parentID,
			Ordinal:        0,
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload:        payload,
		}
	}

	return domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator: domain.SourceLocator{
				SourceKind: domain.SourceKindAntigravityCLI,
				ScopeKey:   "/home/dev/.gemini/antigravity-cli",
				SourcePath: "/home/dev/.gemini/antigravity-cli/brain/bench/transcript_full.jsonl",
			},
			RawSessionID:   rawID,
			Title:          "Benchmark 1000-node Session",
			ProjectDir:     "/work/engram",
			StartedAt:      now,
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.PrimaryIdentity(),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeStandard,
			RootNodeID:     "n0",
			ActiveHeadID:   domain.NodeID(fmt.Sprintf("n%d", nodeCount-1)),
			Nodes:          nodes,
			Bookmarks:      bookmarks,
			Fingerprint:    fp,
			Fidelity:       domain.SourceFidelityFull,
		},
		Attachments: attachments,
	}
}

func BenchmarkArchiveUpsert1000(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	store, err := archive.Open(dbPath, nil)
	if err != nil {
		b.Fatalf("archive.Open: %v", err)
	}
	defer store.Close()

	baseDraft := makeBench1000Draft("bench-upsert", "fp-0")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d := baseDraft
		d.Draft.RawSessionID = domain.RawSessionID(fmt.Sprintf("bench-%d", i))
		d.Draft.Fingerprint = domain.ContentHash(fmt.Sprintf("fp-%d", i))
		if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkArchiveList(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "bench-list.db")
	store, err := archive.Open(dbPath, nil)
	if err != nil {
		b.Fatalf("archive.Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		d := makeMinimalDraft(
			domain.SourceKindZCode,
			"/zcode/db.sqlite",
			domain.RawSessionID(fmt.Sprintf("sess-%03d", i)),
			fmt.Sprintf("Session %d auth", i),
			fmt.Sprintf("/work/proj-%d", i%5),
			base.Add(time.Duration(i)*time.Minute),
			domain.ContentHash(fmt.Sprintf("fp-%d", i)),
			domain.SourceFidelityFull,
		)
		if i%4 == 0 {
			d.Draft.Nodes = append(d.Draft.Nodes, domain.Node{
				ID: "n3", ParentID: "n2", Ordinal: 0,
				Visibility: domain.VisibilityVisible, InModelContext: true,
				Payload: &domain.CompactPayload{Summary: "c", FirstKeptNodeID: "n2"},
			})
			d.Draft.ActiveHeadID = "n3"
		}
		if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: d}); err != nil {
			b.Fatal(err)
		}
	}

	hasCompactions := true
	filter := domain.SessionFilter{
		ProjectDir:     "/work/proj-0",
		HasCompactions: &hasCompactions,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := store.List(ctx, filter)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) == 0 {
			b.Fatalf("expected non-empty filtered list")
		}
	}
}
