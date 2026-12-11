package zcode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

type testDB struct {
	t    *testing.T
	path string
	db   *sql.DB
}

func newTestDB(t *testing.T, path string) *testDB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	schema := `
PRAGMA journal_mode = WAL;
CREATE TABLE session (
	id TEXT PRIMARY KEY,
	parent_id TEXT,
	task_type TEXT NOT NULL DEFAULT 'interactive',
	directory TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL DEFAULT '0.16.9',
	revert TEXT,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	time_archived INTEGER
);
CREATE TABLE message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL,
	sequence INTEGER
);
CREATE TABLE part (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL,
	sequence INTEGER
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	return &testDB{t: t, path: path, db: db}
}

type sessInsert struct {
	ID           string
	ParentID     *string
	TaskType     string
	Directory    string
	Title        string
	Revert       *string
	TimeCreated  int64
	TimeUpdated  int64
	TimeArchived *int64
}

func (d *testDB) insertSession(s sessInsert) {
	d.t.Helper()
	if s.TaskType == "" {
		s.TaskType = "interactive"
	}
	if s.TimeCreated == 0 {
		s.TimeCreated = 1767600000000
	}
	if s.TimeUpdated == 0 {
		s.TimeUpdated = s.TimeCreated + 1000
	}
	_, err := d.db.Exec(
		`INSERT INTO session (id, parent_id, task_type, directory, title, version, revert, time_created, time_updated, time_archived) VALUES (?, ?, ?, ?, ?, '0.16.9', ?, ?, ?, ?)`,
		s.ID, s.ParentID, s.TaskType, s.Directory, s.Title, s.Revert, s.TimeCreated, s.TimeUpdated, s.TimeArchived,
	)
	if err != nil {
		d.t.Fatalf("insert session %s: %v", s.ID, err)
	}
}

func (d *testDB) insertMessage(id, sessionID string, seq *int, created int64, data map[string]any) {
	d.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		d.t.Fatalf("marshal message %s: %v", id, err)
	}
	_, err = d.db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, created, created, string(raw), seq,
	)
	if err != nil {
		d.t.Fatalf("insert message %s: %v", id, err)
	}
}

func (d *testDB) insertPart(id, messageID, sessionID string, seq *int, created int64, data map[string]any) {
	d.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		d.t.Fatalf("marshal part %s: %v", id, err)
	}
	_, err = d.db.Exec(
		`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, messageID, sessionID, created, created, string(raw), seq,
	)
	if err != nil {
		d.t.Fatalf("insert part %s: %v", id, err)
	}
}

func (d *testDB) checkpoint() {
	d.t.Helper()
	if _, err := d.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		d.t.Fatalf("checkpoint: %v", err)
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }
func i64Ptr(v int64) *int64   { return &v }

func visUserMsg(created int64) map[string]any {
	return map[string]any{
		"role": "user",
		"time": map[string]any{"created": created},
		"semantics": map[string]any{
			"kind":                 "user_prompt",
			"uiVisibility":         "visible",
			"providerVisibility":   "visible",
			"transcriptVisibility": "visible",
		},
	}
}

func visAssistantMsg(parentID string, created, completed int64) map[string]any {
	return map[string]any{
		"role":     "assistant",
		"parentID": parentID,
		"time":     map[string]any{"created": created, "completed": completed},
		"finish":   "stop",
		"semantics": map[string]any{
			"kind":                 "assistant_response",
			"uiVisibility":         "visible",
			"providerVisibility":   "visible",
			"transcriptVisibility": "visible",
		},
	}
}

func assertValidDraft(t *testing.T, draft *domain.ExtractedSessionDraft) domain.Session {
	t.Helper()
	if draft == nil {
		t.Fatalf("expected non-nil draft")
	}
	atts := make([]domain.SessionAttachment, 0, len(draft.RawAttachments))
	for _, ref := range draft.RawAttachments {
		if err := ref.Source.Validate(); err != nil {
			t.Fatalf("attachment %s invalid source: %v", ref.AttachmentID, err)
		}
		var state domain.AttachmentState
		switch ref.Source.Kind {
		case domain.AttachmentSourceInlineBytes:
			sum := sha256.Sum256(ref.Source.Bytes)
			state = domain.ArchivedAttachmentState(domain.ContentHash(hex.EncodeToString(sum[:])), int64(len(ref.Source.Bytes)))
		case domain.AttachmentSourceLocalFile:
			if b, err := os.ReadFile(ref.Source.Path); err == nil {
				sum := sha256.Sum256(b)
				state = domain.ArchivedAttachmentState(domain.ContentHash(hex.EncodeToString(sum[:])), int64(len(b)))
			} else {
				state = domain.MissingAttachmentState(err.Error())
			}
		case domain.AttachmentSourceUnresolved:
			state = domain.MissingAttachmentState(ref.Source.Reason)
		}
		atts = append(atts, domain.SessionAttachment{
			AttachmentID: ref.AttachmentID,
			NodeID:       ref.NodeID,
			MediaType:    ref.Source.MediaType,
			OriginalName: ref.Source.OriginalName,
			OriginalPath: ref.OriginalPath,
			State:        state,
		})
	}
	sess := domain.BuildSessionFromDraft(domain.SessionDraft{
		Draft:       *draft,
		Attachments: atts,
	}, domain.SourceStatusOnline, time.Now().UTC())
	if err := domain.ValidateSessionTree(&sess); err != nil {
		t.Fatalf("ValidateSessionTree failed for session %s: %v", sess.RawSessionID, err)
	}
	return sess
}

func TestR1_ScopeKeySymlinkStabilityAndReadOnlyAccess(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	dirA := filepath.Join(tmp, "target-a")
	dirB := filepath.Join(tmp, "target-b")
	dbA := newTestDB(t, filepath.Join(dirA, "db", "db.sqlite"))
	dbA.insertSession(sessInsert{ID: "sess-1", Directory: "/repo/a", Title: "A"})
	dbA.insertMessage("m1", "sess-1", intPtr(0), 1767600001000, visUserMsg(1767600001000))
	dbA.insertPart("p1", "m1", "sess-1", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "hello from A"})
	dbA.checkpoint()
	_ = dbA.db.Close()

	dbB := newTestDB(t, filepath.Join(dirB, "db", "db.sqlite"))
	dbB.insertSession(sessInsert{ID: "sess-1", Directory: "/repo/a", Title: "B"})
	dbB.insertMessage("m1", "sess-1", intPtr(0), 1767600001000, visUserMsg(1767600001000))
	dbB.insertPart("p1", "m1", "sess-1", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "hello from B"})
	dbB.checkpoint()
	_ = dbB.db.Close()

	// Make dirA read-only to confirm zero writes occur on source files.
	if err := os.Chmod(filepath.Join(dirA, "db", "db.sqlite"), 0o444); err != nil {
		t.Fatalf("chmod dbA: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(dirA, "db"), 0o755)
		_ = os.Chmod(filepath.Join(dirA, "db", "db.sqlite"), 0o644)
	})

	linkDir := filepath.Join(tmp, "active-zcode")
	if err := os.Symlink(dirA, linkDir); err != nil {
		t.Fatalf("symlink A: %v", err)
	}

	adapter := New()
	if adapter.Kind() != domain.SourceKindZCode {
		t.Fatalf("got kind %q, want %q", adapter.Kind(), domain.SourceKindZCode)
	}

	configuredDB := filepath.Join(linkDir, "db", "db.sqlite")
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindZCode: {configuredDB},
		},
	}

	scopesA, err := adapter.Discover(ctx, domain.BySourceScope(domain.SourceKindZCode), cfg)
	if err != nil {
		t.Fatalf("discover A: %v", err)
	}
	if len(scopesA) != 1 || scopesA[0].Status.Kind != domain.InventoryComplete || len(scopesA[0].Candidates) != 1 {
		t.Fatalf("unexpected discover A: %+v", scopesA)
	}
	wantScopeKey := domain.ScopeKey(config.NormalizePath(configuredDB))
	if scopesA[0].ScopeKey != wantScopeKey {
		t.Fatalf("scopeKey = %q, want %q (must not resolve symlink)", scopesA[0].ScopeKey, wantScopeKey)
	}
	outA, err := adapter.Parse(ctx, scopesA[0].Candidates[0], nil)
	if err != nil || outA.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse A: out=%+v err=%v", outA, err)
	}
	sessA := assertValidDraft(t, outA.Draft)

	// Switch symlink to dirB without changing configured path.
	if err := os.Remove(linkDir); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if err := os.Symlink(dirB, linkDir); err != nil {
		t.Fatalf("symlink B: %v", err)
	}

	scopesB, err := adapter.Discover(ctx, domain.TargetedPathScope(domain.SourceKindZCode, linkDir), cfg)
	if err != nil {
		t.Fatalf("discover B: %v", err)
	}
	if len(scopesB) != 1 || scopesB[0].ScopeKey != wantScopeKey {
		t.Fatalf("scopeKey after symlink switch = %+v, want %q", scopesB, wantScopeKey)
	}
	outB, err := adapter.Parse(ctx, scopesB[0].Candidates[0], nil)
	if err != nil || outB.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse B: out=%+v err=%v", outB, err)
	}
	sessB := assertValidDraft(t, outB.Draft)

	if sessA.ID != sessB.ID {
		t.Fatalf("SessionID changed across symlink switch: %s vs %s", sessA.ID, sessB.ID)
	}
	if sessB.Title != "B" {
		t.Fatalf("expected switched target B content, got title %q", sessB.Title)
	}
}

func TestR2_MissingCorruptAndMissingTableFailClosed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	adapter := New()

	// 1. Missing DB -> CompleteInventory with 0 candidates.
	missingPath := filepath.Join(tmp, "does-not-exist", "db.sqlite")
	scopes, err := adapter.Discover(ctx, domain.TargetedPathScope(domain.SourceKindZCode, missingPath), domain.SourceConfig{})
	if err != nil {
		t.Fatalf("discover missing: %v", err)
	}
	if len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryComplete || len(scopes[0].Candidates) != 0 || len(scopes[0].FailedItems) != 0 {
		t.Fatalf("missing DB should return empty CompleteInventory, got %+v", scopes)
	}

	// 2. Corrupted garbage file -> InventoryIncomplete + FailedItem.
	corruptPath := filepath.Join(tmp, "corrupt.sqlite")
	if err := os.WriteFile(corruptPath, []byte("not a sqlite file at all!!!"), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	scopes, err = adapter.Discover(ctx, domain.TargetedPathScope(domain.SourceKindZCode, corruptPath), domain.SourceConfig{})
	if err != nil {
		t.Fatalf("discover corrupt: %v", err)
	}
	if len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryIncomplete || len(scopes[0].FailedItems) != 1 {
		t.Fatalf("corrupt DB should return IncompleteInventory + FailedItem, got %+v", scopes)
	}

	// Parse on corrupt DB returns ErrSourceCorrupted.
	_, err = adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(corruptPath), SourcePath: corruptPath},
		RawSessionID: "s1",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if !errors.Is(err, domain.ErrSourceCorrupted) {
		t.Fatalf("parse corrupt DB: got err=%v, want ErrSourceCorrupted", err)
	}

	// 3. DB missing `part` table -> InventoryIncomplete + FailedItem.
	partialPath := filepath.Join(tmp, "no-part.sqlite")
	db, err := sql.Open("sqlite", partialPath)
	if err != nil {
		t.Fatalf("open partial db: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY);
		CREATE TABLE message (id TEXT PRIMARY KEY);
	`)
	if err != nil {
		t.Fatalf("create partial tables: %v", err)
	}
	_ = db.Close()

	scopes, err = adapter.Discover(ctx, domain.TargetedPathScope(domain.SourceKindZCode, partialPath), domain.SourceConfig{})
	if err != nil {
		t.Fatalf("discover partial: %v", err)
	}
	if len(scopes) != 1 || scopes[0].Status.Kind != domain.InventoryIncomplete || len(scopes[0].FailedItems) != 1 {
		t.Fatalf("missing part table should return IncompleteInventory + FailedItem, got %+v", scopes)
	}
	if !strings.Contains(scopes[0].Status.Reason, "part") {
		t.Fatalf("expected missing part table reason, got %q", scopes[0].Status.Reason)
	}
}

func TestR4_L2FingerprintInPlaceEditArchivedAndEmptyShell(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	// Session 1: normal session with in-place edit later.
	td.insertSession(sessInsert{ID: "s-edit", Directory: "/proj/ok", Title: "Edit Me", TimeCreated: 1000, TimeUpdated: 2000})
	td.insertMessage("m1", "s-edit", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("p1", "m1", "s-edit", intPtr(0), 1000, map[string]any{"type": "text", "text": "original prompt"})

	// Session 2: archived session (time_archived non-null) must still be extracted.
	td.insertSession(sessInsert{ID: "s-arch", Directory: "/proj/ok", Title: "Archived", TimeCreated: 1000, TimeUpdated: 2000, TimeArchived: i64Ptr(3000)})
	td.insertMessage("ma1", "s-arch", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("pa1", "ma1", "s-arch", intPtr(0), 1000, map[string]any{"type": "text", "text": "archived content"})

	// Session 3: empty selection_side_chat with only model_change + self-referencing parentID == id.
	td.insertSession(sessInsert{ID: "s-empty", ParentID: strPtr("s-edit"), TaskType: "selection_side_chat", Directory: "/proj/ok", Title: "Empty Side"})
	td.insertMessage("me0", "s-empty", intPtr(0), 1000, map[string]any{
		"role":     "assistant",
		"parentID": "me0",
		"time":     map[string]any{"created": 1000},
		"semantics": map[string]any{
			"kind":                 "timeline_event",
			"uiVisibility":         "visible",
			"providerVisibility":   "hidden",
			"transcriptVisibility": "visible",
		},
	})
	td.insertPart("pe0", "me0", "s-empty", intPtr(0), 1000, map[string]any{
		"type":         "timeline",
		"timelineType": "model_change",
		"toModelSelection": map[string]any{
			"providerId": "acct",
			"modelId":    "GLM-5.3",
		},
	})

	// Session 4: excluded project directory.
	td.insertSession(sessInsert{ID: "s-excl", Directory: "/proj/secret/sub", Title: "Excluded"})
	td.insertMessage("mx1", "s-excl", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("px1", "mx1", "s-excl", intPtr(0), 1000, map[string]any{"type": "text", "text": "should be skipped"})

	adapter := New()
	cfg := domain.SourceConfig{
		CustomRoots:      map[domain.SourceKind][]string{domain.SourceKindZCode: {dbPath}},
		ExcludedProjects: []string{"/proj/secret"},
	}

	scopes, err := adapter.Discover(ctx, domain.AllConfiguredScope(), cfg)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(scopes) != 1 || len(scopes[0].Candidates) != 3 {
		t.Fatalf("expected 3 candidates (excluding /proj/secret), got %+v", scopes)
	}

	// Verify parent-first ordering: s-edit (depth 0) comes before s-empty (child of s-edit, depth 1).
	byRaw := make(map[domain.RawSessionID]domain.DiscoveredCandidate)
	orderIdx := make(map[domain.RawSessionID]int)
	for i, c := range scopes[0].Candidates {
		byRaw[c.RawSessionID] = c
		orderIdx[c.RawSessionID] = i
	}
	if orderIdx["s-edit"] > orderIdx["s-empty"] {
		t.Fatalf("expected parent s-edit before child s-empty, order=%v", orderIdx)
	}

	// Parse s-edit first time.
	out1, err := adapter.Parse(ctx, byRaw["s-edit"], nil)
	if err != nil || out1.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-edit first: out=%+v err=%v", out1, err)
	}
	assertValidDraft(t, out1.Draft)

	// Parse s-edit second time with matching SyncState -> Unchanged.
	prev := &domain.SyncState{Fingerprint: out1.Draft.Fingerprint, Fidelity: domain.SourceFidelityFull}
	outUnchanged, err := adapter.Parse(ctx, byRaw["s-edit"], prev)
	if err != nil || outUnchanged.Kind != domain.SourceParseOutcomeUnchanged {
		t.Fatalf("expected Unchanged, got out=%+v err=%v", outUnchanged, err)
	}

	// Mutate part.data in-place without changing session.time_updated or message count!
	if _, err := td.db.Exec(`UPDATE part SET data = '{"type":"text","text":"mutated in place"}' WHERE id = 'p1'`); err != nil {
		t.Fatalf("update part in-place: %v", err)
	}
	outMutated, err := adapter.Parse(ctx, byRaw["s-edit"], prev)
	if err != nil || outMutated.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("L2 fingerprint failed to catch in-place part mutation: out=%+v err=%v", outMutated, err)
	}
	if outMutated.Draft.Fingerprint == out1.Draft.Fingerprint {
		t.Fatalf("expected new L2 fingerprint after in-place mutation")
	}
	up := outMutated.Draft.Nodes[0].Payload.(*domain.UserPayload)
	if up.Input.Text != "mutated in place" {
		t.Fatalf("got text %q, want %q", up.Input.Text, "mutated in place")
	}
	assertValidDraft(t, outMutated.Draft)

	// Parse archived session -> Draft.
	outArch, err := adapter.Parse(ctx, byRaw["s-arch"], nil)
	if err != nil || outArch.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("expected archived session to produce Draft, got out=%+v err=%v", outArch, err)
	}
	assertValidDraft(t, outArch.Draft)

	// Parse empty selection_side_chat -> EmptyShell.
	outEmpty, err := adapter.Parse(ctx, byRaw["s-empty"], nil)
	if err != nil || outEmpty.Kind != domain.SourceParseOutcomeEmptyShell {
		t.Fatalf("expected EmptyShell for model_change-only side chat, got out=%+v err=%v", outEmpty, err)
	}
}

func TestR6_OrderingRootSelfRefSemanticsToolsAndNoTruncation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	td.insertSession(sessInsert{ID: "s-r6", Directory: "/repo/work", Title: "Semantics & Ordering"})

	// m0: timeline_event with self-referencing parentID == id (seq 0).
	td.insertMessage("m0", "s-r6", intPtr(0), 1000, map[string]any{
		"role":     "assistant",
		"parentID": "m0",
		"time":     map[string]any{"created": 1000},
		"semantics": map[string]any{
			"kind":                 "timeline_event",
			"uiVisibility":         "visible",
			"providerVisibility":   "hidden",
			"transcriptVisibility": "visible",
		},
	})
	td.insertPart("p0", "m0", "s-r6", intPtr(0), 1000, map[string]any{
		"type":               "timeline",
		"timelineType":       "model_change",
		"fromModelSelection": map[string]any{"providerId": "p", "modelId": "GLM-4.7"},
		"toModelSelection":   map[string]any{"providerId": "p", "modelId": "GLM-5.3"},
	})

	// m1: system_reminder (hidden UI, in model context).
	td.insertMessage("m1", "s-r6", intPtr(1), 1100, map[string]any{
		"role": "user",
		"time": map[string]any{"created": 1100},
		"semantics": map[string]any{
			"kind":                 "system_reminder",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p1", "m1", "s-r6", intPtr(0), 1100, map[string]any{"type": "text", "text": "system reminder text"})

	// m2: fork_notice (control-plane fail-closed -> System(Other), Hidden, !inModelContext).
	td.insertMessage("m2", "s-r6", intPtr(2), 1200, map[string]any{
		"role": "user",
		"time": map[string]any{"created": 1200},
		"semantics": map[string]any{
			"kind":                 "fork_notice",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p2", "m2", "s-r6", intPtr(0), 1200, map[string]any{"type": "text", "text": "fork notice"})

	// m3: user prompt with contextSnapshot and NULL sequence parts where id order differs from insert/rowid order!
	longPrompt := strings.Repeat("A", 25000)
	u3 := visUserMsg(1300)
	u3["contextSnapshot"] = map[string]any{
		"envInfo": map[string]any{"cwd": "/repo/work", "gitBranch": "feat/zcode"},
	}
	td.insertMessage("m3", "s-r6", nil, 1300, u3) // NULL sequence -> sorted after non-NULL!
	// Insert part "pz" BEFORE "pa" with same NULL sequence & same timestamp to test ORDER BY id tie-breaker!
	td.insertPart("pz", "m3", "s-r6", nil, 1300, map[string]any{"type": "text", "text": "second-" + longPrompt})
	td.insertPart("pa", "m3", "s-r6", nil, 1300, map[string]any{"type": "text", "text": "first"})

	// m4: assistant response with reasoning + tool (completed Read + error Edit) + text, full output > 25,000 chars.
	longToolOut := strings.Repeat("B", 25000)
	a4 := visAssistantMsg("m3", 1400, 1900)
	a4["path"] = map[string]any{"cwd": "/repo/work"}
	a4["providerId"] = "acct"
	a4["modelId"] = "GLM-5.3"
	td.insertMessage("m4", "s-r6", nil, 1400, a4)
	td.insertPart("p4_0", "m4", "s-r6", intPtr(0), 1400, map[string]any{"type": "reasoning", "text": "thinking first"})
	td.insertPart("p4_1", "m4", "s-r6", intPtr(1), 1401, map[string]any{
		"type":   "tool",
		"callID": "call_read_1",
		"tool":   "Read",
		"state": map[string]any{
			"status": "completed",
			"input":  map[string]any{"file_path": "/repo/work/main.go"},
			"output": longToolOut,
		},
	})
	td.insertPart("p4_2", "m4", "s-r6", intPtr(2), 1402, map[string]any{
		"type":   "tool",
		"callID": "call_edit_2",
		"tool":   "Edit",
		"state": map[string]any{
			"status": "error",
			"input":  map[string]any{"file_path": "/repo/work/bad.go"},
			"error":  "permission denied",
		},
	})
	td.insertPart("p4_3", "m4", "s-r6", intPtr(3), 1403, map[string]any{"type": "text", "text": "done reading"})

	// m5: assistant cancelled empty response -> StopReasonInterrupted & TerminalStatusUserInterrupted.
	a5 := visAssistantMsg("m3", 2000, 2100)
	delete(a5, "finish")
	a5["error"] = map[string]any{
		"name": "AiSdkModelAdapterError",
		"data": map[string]any{
			"message":    "Model request was cancelled.",
			"code":       "model_request_cancelled",
			"turnResult": "cancelled",
		},
	}
	td.insertMessage("m5", "s-r6", nil, 2000, a5)

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-r6",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-r6: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)

	if sess.RootNodeID != "m0" {
		t.Fatalf("RootNodeID = %q, want m0", sess.RootNodeID)
	}
	if sess.TerminalStatus != domain.TerminalStatusUserInterrupted {
		t.Fatalf("TerminalStatus = %q, want user_interrupted", sess.TerminalStatus)
	}

	byID := make(map[domain.NodeID]domain.Node, len(sess.Nodes))
	for _, n := range sess.Nodes {
		byID[n.ID] = n
	}

	// Check m0: root self-ref normalized, Visible + !InModelContext + formatted model change.
	n0 := byID["m0"]
	if n0.ParentID != "" || n0.Visibility != domain.VisibilityVisible || n0.InModelContext {
		t.Fatalf("m0 unexpected: %+v", n0)
	}
	sp0 := n0.Payload.(*domain.SystemPayload)
	if sp0.Kind != domain.SystemEventConfigOrModelChange || sp0.Content != "model GLM-4.7 -> GLM-5.3" {
		t.Fatalf("m0 payload unexpected: %+v", sp0)
	}

	// Check m1: Hidden + InModelContext.
	n1 := byID["m1"]
	if n1.Visibility != domain.VisibilityHidden || !n1.InModelContext {
		t.Fatalf("m1 unexpected visibility/ctx: %+v", n1)
	}
	if sp1 := n1.Payload.(*domain.SystemPayload); sp1.Kind != domain.SystemEventSystemReminder {
		t.Fatalf("m1 kind = %q, want system_reminder", sp1.Kind)
	}

	// Check m2: fail-closed System(Other), Hidden + !InModelContext.
	n2 := byID["m2"]
	if n2.Visibility != domain.VisibilityHidden || n2.InModelContext {
		t.Fatalf("m2 fail-closed violated: %+v", n2)
	}
	if sp2 := n2.Payload.(*domain.SystemPayload); sp2.Kind != domain.SystemEventOther {
		t.Fatalf("m2 kind = %q, want other", sp2.Kind)
	}

	// Check m3: NULL-seq part ordering by id ("pa" before "pz"), no truncation, context cues.
	n3 := byID["m3"]
	up3 := n3.Payload.(*domain.UserPayload)
	wantText := "first\nsecond-" + longPrompt
	if up3.Input.Text != wantText {
		t.Fatalf("m3 text mismatch: len=%d want=%d prefix=%q", len(up3.Input.Text), len(wantText), up3.Input.Text[:20])
	}
	if n3.ContextCues == nil || n3.ContextCues.WorkingDir != "/repo/work" || n3.ContextCues.GitBranch != "feat/zcode" {
		t.Fatalf("m3 context cues unexpected: %+v", n3.ContextCues)
	}

	// Check m4: 4 ordered blocks (thinking, tool_call, tool_call, text) + 2 chained tool_result children.
	n4 := byID["m4"]
	ap4 := n4.Payload.(*domain.AssistantPayload)
	if len(ap4.Blocks) != 4 ||
		ap4.Blocks[0].Kind != domain.AssistantBlockThinking ||
		ap4.Blocks[1].Kind != domain.AssistantBlockToolCall ||
		ap4.Blocks[2].Kind != domain.AssistantBlockToolCall ||
		ap4.Blocks[3].Kind != domain.AssistantBlockText {
		t.Fatalf("m4 blocks unexpected: %+v", ap4.Blocks)
	}
	if ap4.DurationMs == nil || *ap4.DurationMs != 500 {
		t.Fatalf("m4 durationMs = %v, want 500", ap4.DurationMs)
	}

	tr1 := byID["m4:tool:call_read_1"]
	tr1p := tr1.Payload.(*domain.ToolResultPayload)
	if tr1.ParentID != "m4" || tr1p.OutputText != longToolOut || len(tr1p.AffectedPaths) != 1 || tr1p.AffectedPaths[0] != "/repo/work/main.go" {
		t.Fatalf("tr1 unexpected: parent=%q len=%d paths=%v", tr1.ParentID, len(tr1p.OutputText), tr1p.AffectedPaths)
	}
	tr2 := byID["m4:tool:call_edit_2"]
	tr2p := tr2.Payload.(*domain.ToolResultPayload)
	if tr2.ParentID != tr1.ID || tr2p.Outcome.Kind != domain.ToolOutcomeFailed || tr2p.OutputText != "permission denied" {
		t.Fatalf("tr2 unexpected: parent=%q payload=%+v", tr2.ParentID, tr2p)
	}

	// Check m5: chained after tr2, StopReasonInterrupted.
	n5 := byID["m5"]
	if n5.ParentID != tr2.ID {
		t.Fatalf("m5 parent = %q, want %q", n5.ParentID, tr2.ID)
	}
	ap5 := n5.Payload.(*domain.AssistantPayload)
	if ap5.StopReason == nil || ap5.StopReason.Kind != domain.StopReasonInterrupted {
		t.Fatalf("m5 stopReason = %+v, want interrupted", ap5.StopReason)
	}
}

func TestR7_NewRevertAcrossCompactionAndDualCompactionParts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	// New revert: kept = [m1, m2, m3], old branch = [m4, m5(UI sep), m6(real compact), m7, m8], new branch = [m9, m10].
	revertJSON := `{
		"keptMessageIDs": ["m1", "m2", "m3"],
		"targetMessageID": "m4",
		"branchCutAfterMessageID": "m8"
	}`
	td.insertSession(sessInsert{ID: "s-rev-new", Directory: "/repo", Title: "Rewind Across Compaction", Revert: strPtr(revertJSON)})

	addTurn := func(id string, seq int, role, text string) {
		var data map[string]any
		if role == "user" {
			data = visUserMsg(int64(1000 + seq*100))
		} else {
			data = visAssistantMsg("", int64(1000+seq*100), int64(1050+seq*100))
		}
		td.insertMessage(id, "s-rev-new", intPtr(seq), int64(1000+seq*100), data)
		td.insertPart("p-"+id, id, "s-rev-new", intPtr(0), int64(1000+seq*100), map[string]any{"type": "text", "text": text})
	}

	addTurn("m1", 0, "user", "turn 1")
	addTurn("m2", 1, "assistant", "reply 1")
	addTurn("m3", 2, "user", "turn 2")
	addTurn("m4", 3, "assistant", "old reply 2")

	// m5: UI separator compaction part (timelineStatus set, no compactBoundary) -> MUST NOT become CompactPayload!
	td.insertMessage("m5", "s-rev-new", intPtr(4), 1400, map[string]any{
		"role": "assistant",
		"time": map[string]any{"created": 1400},
		"semantics": map[string]any{
			"kind":                 "timeline_event",
			"uiVisibility":         "visible",
			"providerVisibility":   "hidden",
			"transcriptVisibility": "visible",
		},
	})
	td.insertPart("p-m5-tl", "m5", "s-rev-new", intPtr(0), 1400, map[string]any{"type": "timeline", "timelineType": "context_compaction"})
	td.insertPart("p-m5-sep", "m5", "s-rev-new", intPtr(1), 1400, map[string]any{"type": "compaction", "timelineStatus": "completed", "timelineDisplay": "separator"})

	// m6: Real compact_summary with compactBoundary + preservedSegment pointing to ancestor m2.
	td.insertMessage("m6", "s-rev-new", intPtr(5), 1500, map[string]any{
		"role":    "user",
		"time":    map[string]any{"created": 1500},
		"summary": map[string]any{"title": "Compact summary", "body": "Summary of m1..m4"},
		"semantics": map[string]any{
			"kind":                 "compact_summary",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p-m6-cb", "m6", "s-rev-new", intPtr(0), 1500, map[string]any{
		"type": "compaction",
		"compactBoundary": map[string]any{
			"boundaryId": "cb-1",
			"preservedSegment": map[string]any{
				"headMessageId": "m2",
				"tailMessageId": "m4",
			},
		},
	})

	addTurn("m7", 6, "user", "old post-compact")
	addTurn("m8", 7, "assistant", "old leaf")
	addTurn("m9", 8, "user", "new branch prompt")
	addTurn("m10", 9, "assistant", "new branch leaf")

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-rev-new",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-rev-new: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)

	if sess.RootNodeID != "m1" || sess.ActiveHeadID != "m10" {
		t.Fatalf("root=%q activeHead=%q, want m1 / m10", sess.RootNodeID, sess.ActiveHeadID)
	}

	// Verify active path restores pre-compaction history without passing through m6.
	activePath := sess.ActivePath()
	gotActiveIDs := make([]domain.NodeID, len(activePath))
	for i, n := range activePath {
		gotActiveIDs[i] = n.ID
	}
	wantActive := []domain.NodeID{"m1", "m2", "m3", "m9", "m10"}
	if fmt.Sprint(gotActiveIDs) != fmt.Sprint(wantActive) {
		t.Fatalf("active path = %v, want %v", gotActiveIDs, wantActive)
	}

	// Verify BranchPoints: fork at m3 with branches ending at m8 (Ordinal 0) and m10 (Ordinal 1).
	bps := sess.BranchPoints()
	if len(bps) != 1 || bps[0].ForkNodeID != "m3" {
		t.Fatalf("branch points = %+v, want single fork at m3", bps)
	}
	if fmt.Sprint(bps[0].BranchHeadIDs) != fmt.Sprint([]domain.NodeID{"m8", "m10"}) {
		t.Fatalf("branch heads = %v, want [m8 m10]", bps[0].BranchHeadIDs)
	}

	// Verify only 1 CompactPayload exists (m6, not m5) and m6.FirstKeptNodeID == m2.
	compactCount := 0
	for _, n := range sess.Nodes {
		if n.ID == "m5" {
			if _, ok := n.Payload.(*domain.SystemPayload); !ok {
				t.Fatalf("m5 UI separator should be SystemPayload, got %T", n.Payload)
			}
		}
		if cp, ok := n.Payload.(*domain.CompactPayload); ok {
			compactCount++
			if n.ID != "m6" || cp.FirstKeptNodeID != "m2" || cp.Summary != "Summary of m1..m4" {
				t.Fatalf("unexpected compact node %q: %+v", n.ID, cp)
			}
		}
	}
	if compactCount != 1 {
		t.Fatalf("compact node count = %d, want 1", compactCount)
	}
}

func TestR7_LegacyRevertDoesNotResurrectCompactedHistory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	// Legacy revert (no branchCutAfterMessageID): keptMessageIDs = [m1] all before compact boundary m3.
	revertJSON := `{
		"keptMessageIDs": ["m1"],
		"targetMessageID": "m2",
		"createdMessageID": "m5"
	}`
	td.insertSession(sessInsert{ID: "s-rev-legacy", Directory: "/repo", Title: "Legacy Rewind", Revert: strPtr(revertJSON)})

	td.insertMessage("m1", "s-rev-legacy", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("p1", "m1", "s-rev-legacy", intPtr(0), 1000, map[string]any{"type": "text", "text": "pre-compact user"})

	td.insertMessage("m2", "s-rev-legacy", intPtr(1), 1100, visAssistantMsg("m1", 1100, 1150))
	td.insertPart("p2", "m2", "s-rev-legacy", intPtr(0), 1100, map[string]any{"type": "text", "text": "pre-compact assistant"})

	td.insertMessage("m3", "s-rev-legacy", intPtr(2), 1200, map[string]any{
		"role":    "user",
		"time":    map[string]any{"created": 1200},
		"summary": map[string]any{"body": "Compacted summary"},
		"semantics": map[string]any{
			"kind":                 "compact_summary",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p3", "m3", "s-rev-legacy", intPtr(0), 1200, map[string]any{
		"type":            "compaction",
		"compactBoundary": map[string]any{"boundaryId": "cb-legacy"},
	})

	td.insertMessage("m4", "s-rev-legacy", intPtr(3), 1300, visUserMsg(1300))
	td.insertPart("p4", "m4", "s-rev-legacy", intPtr(0), 1300, map[string]any{"type": "text", "text": "post-compact user"})

	td.insertMessage("m5", "s-rev-legacy", intPtr(4), 1400, visAssistantMsg("m4", 1400, 1450))
	td.insertPart("p5", "m5", "s-rev-legacy", intPtr(0), 1400, map[string]any{"type": "text", "text": "post-compact assistant"})

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-rev-legacy",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-rev-legacy: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)

	// Active path MUST stay on compacted branch passing through m3 to m5 (not forked at m1!).
	if len(sess.BranchPoints()) != 0 {
		t.Fatalf("legacy revert before compaction must not fork around compaction: branchPoints=%+v", sess.BranchPoints())
	}
	if sess.ActiveHeadID != "m5" {
		t.Fatalf("ActiveHeadID = %q, want m5", sess.ActiveHeadID)
	}
	hasCompactOnActive := false
	for _, n := range sess.ActivePath() {
		if cp, ok := n.Payload.(*domain.CompactPayload); ok && n.ID == "m3" {
			hasCompactOnActive = true
			if cp.FirstKeptNodeID != "m3" {
				t.Fatalf("expected self-referencing FirstKeptNodeID=m3, got %q", cp.FirstKeptNodeID)
			}
		}
	}
	if !hasCompactOnActive {
		t.Fatalf("expected compact boundary m3 on active path")
	}
}

func TestR7_RevertWithEmptyKeptAndNonAncestorPreservedSegment(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	// Rewind all the way before m1 (empty keptMessageIDs), plus compact with invalid preservedSegment pointing to new branch.
	revertJSON := `{
		"keptMessageIDs": [],
		"targetMessageID": "m1",
		"branchCutAfterMessageID": "m2"
	}`
	td.insertSession(sessInsert{ID: "s-empty-kept", Directory: "/repo", Revert: strPtr(revertJSON)})
	td.insertMessage("m1", "s-empty-kept", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("p1", "m1", "s-empty-kept", intPtr(0), 1000, map[string]any{"type": "text", "text": "old first"})
	td.insertMessage("m2", "s-empty-kept", intPtr(1), 1100, map[string]any{
		"role":    "user",
		"time":    map[string]any{"created": 1100},
		"summary": map[string]any{"body": "compact old"},
		"semantics": map[string]any{
			"kind":                 "compact_summary",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p2", "m2", "s-empty-kept", intPtr(0), 1100, map[string]any{
		"type": "compaction",
		"compactBoundary": map[string]any{
			"preservedSegment": map[string]any{"headMessageId": "m3"}, // m3 is on OTHER branch, not ancestor!
		},
	})
	td.insertMessage("m3", "s-empty-kept", intPtr(2), 1200, visUserMsg(1200))
	td.insertPart("p3", "m3", "s-empty-kept", intPtr(0), 1200, map[string]any{"type": "text", "text": "new first"})

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-empty-kept",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-empty-kept: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)
	if sess.ActiveHeadID != "m3" {
		t.Fatalf("ActiveHeadID = %q, want m3", sess.ActiveHeadID)
	}
	for _, n := range sess.Nodes {
		if cp, ok := n.Payload.(*domain.CompactPayload); ok && cp.FirstKeptNodeID != "m2" {
			t.Fatalf("non-ancestor preservedSegment should fall back to self m2, got %q", cp.FirstKeptNodeID)
		}
	}
}

func TestR8_SubagentForkAndSideChatClassification(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)
	scopeKey := domain.ScopeKey(config.NormalizePath(dbPath))
	parentSessionID := domain.DeriveSessionID(domain.SourceKindZCode, scopeKey, "s-parent")

	td.insertSession(sessInsert{ID: "s-parent", TaskType: "interactive", Directory: "/repo"})
	td.insertSession(sessInsert{ID: "s-sub", ParentID: strPtr("s-parent"), TaskType: "subagent_child", Directory: "/repo"})
	td.insertSession(sessInsert{ID: "s-fork", ParentID: strPtr("s-parent"), TaskType: "fork", Directory: "/repo"})
	td.insertSession(sessInsert{ID: "s-side", ParentID: strPtr("s-parent"), TaskType: "selection_side_chat", Directory: "/repo"})

	for _, sid := range []string{"s-parent", "s-sub", "s-fork", "s-side"} {
		td.insertMessage("m-"+sid, sid, intPtr(0), 1000, visUserMsg(1000))
		td.insertPart("p-"+sid, "m-"+sid, sid, intPtr(0), 1000, map[string]any{"type": "text", "text": "hello " + sid})
	}

	adapter := New()
	parseOne := func(rawID string) domain.Session {
		out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
			Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: scopeKey, SourcePath: dbPath},
			RawSessionID: domain.RawSessionID(rawID),
			Fidelity:     domain.SourceFidelityFull,
		}, nil)
		if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
			t.Fatalf("parse %s: out=%+v err=%v", rawID, out, err)
		}
		return assertValidDraft(t, out.Draft)
	}

	sParent := parseOne("s-parent")
	if sParent.Identity.Kind != domain.SessionIdentityPrimary || sParent.Origin.Kind != domain.SessionOriginDirect || sParent.Mode != domain.SessionModeStandard {
		t.Fatalf("interactive session misclassified: %+v %+v %q", sParent.Identity, sParent.Origin, sParent.Mode)
	}

	sSub := parseOne("s-sub")
	if sSub.Identity.Kind != domain.SessionIdentitySubagent ||
		sSub.Identity.ParentSessionID != parentSessionID ||
		sSub.Identity.ParentRawID != "s-parent" ||
		sSub.Identity.ParentToolCallID != "" ||
		sSub.Origin.Kind != domain.SessionOriginDirect ||
		sSub.Mode != domain.SessionModeStandard {
		t.Fatalf("subagent_child misclassified: id=%+v orig=%+v mode=%q", sSub.Identity, sSub.Origin, sSub.Mode)
	}

	sFork := parseOne("s-fork")
	if sFork.Identity.Kind != domain.SessionIdentityPrimary ||
		sFork.Origin.Kind != domain.SessionOriginForkedFrom ||
		sFork.Origin.SourceSessionID != parentSessionID ||
		sFork.Origin.SourceNodeID != "" ||
		sFork.Mode != domain.SessionModeStandard {
		t.Fatalf("fork misclassified: id=%+v orig=%+v mode=%q", sFork.Identity, sFork.Origin, sFork.Mode)
	}

	sSide := parseOne("s-side")
	if sSide.Identity.Kind != domain.SessionIdentityPrimary ||
		sSide.Origin.Kind != domain.SessionOriginDirect ||
		sSide.Mode != domain.SessionModeSideChat {
		t.Fatalf("selection_side_chat misclassified: id=%+v orig=%+v mode=%q", sSide.Identity, sSide.Origin, sSide.Mode)
	}
}

func TestR9_ModelShapeAuthorityAndTokenNormalization(t *testing.T) {
	// Unit-test readModelSelection directly for all combinations.
	cases := []struct {
		name   string
		data   map[string]any
		expect *domain.ModelIdentity
	}{
		{
			name: "assistant fresh only",
			data: map[string]any{"role": "assistant", "providerId": "acct:z", "modelId": "GLM-5.3", "reasoningLevel": "max"},
			expect: &domain.ModelIdentity{Provider: "acct:z", ModelID: "GLM-5.3", Variant: "max"},
		},
		{
			name: "assistant legacy only",
			data: map[string]any{"role": "assistant", "providerID": "legacy:p", "modelID": "GLM-4.7", "variant": "high"},
			expect: &domain.ModelIdentity{Provider: "legacy:p", ModelID: "GLM-4.7", Variant: "high"},
		},
		{
			name: "assistant dual written uses fresh only (no legacy variant borrow)",
			data: map[string]any{
				"role":       "assistant",
				"providerId": "acct:new",
				"modelId":    "GLM-5.3",
				"providerID": "acct:old",
				"modelID":    "GLM-4.7",
				"variant":    "low",
			},
			expect: &domain.ModelIdentity{Provider: "acct:new", ModelID: "GLM-5.3", Variant: ""},
		},
		{
			name: "assistant invalid fresh + valid legacy MUST return nil",
			data: map[string]any{
				"role":       "assistant",
				"providerId": "acct:new",
				"modelId":    nil,
				"providerID": "acct:old",
				"modelID":    "GLM-4.7",
				"variant":    "high",
			},
			expect: nil,
		},
		{
			name: "user modelSelection with options.reasoningLevel",
			data: map[string]any{
				"role": "user",
				"modelSelection": map[string]any{
					"providerId": "acct:z",
					"modelId":    "GLM-5.3",
					"options":    map[string]any{"reasoningLevel": "max"},
				},
				"model": map[string]any{"providerID": "old", "modelID": "GLM-4.7", "variant": "low"},
			},
			expect: &domain.ModelIdentity{Provider: "acct:z", ModelID: "GLM-5.3", Variant: "max"},
		},
		{
			name: "user invalid modelSelection + valid legacy model MUST return nil",
			data: map[string]any{
				"role":           "user",
				"modelSelection": map[string]any{"options": map[string]any{"reasoningLevel": "max"}},
				"model":          map[string]any{"providerID": "old", "modelID": "GLM-4.7", "variant": "low"},
			},
			expect: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractMessageModel(tc.data)
			if tc.expect == nil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || *got != *tc.expect {
				t.Fatalf("got %+v, want %+v", got, tc.expect)
			}
		})
	}

	// End-to-end test in SQLite for tokens.input - cache.read (normal & floor at 0) and invalid fresh model.
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	td.insertSession(sessInsert{ID: "s-r9", Directory: "/repo"})
	td.insertMessage("u1", "s-r9", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("pu1", "u1", "s-r9", intPtr(0), 1000, map[string]any{"type": "text", "text": "check tokens"})

	a1 := visAssistantMsg("u1", 1100, 1200)
	a1["providerId"] = "acct"
	a1["modelId"] = "GLM-5.3"
	a1["tokens"] = map[string]any{
		"input":     35098,
		"output":    52,
		"reasoning": 17,
		"cache":     map[string]any{"read": 34944, "write": 100},
	}
	td.insertMessage("a1", "s-r9", intPtr(1), 1100, a1)
	td.insertPart("pa1", "a1", "s-r9", intPtr(0), 1100, map[string]any{"type": "text", "text": "ok 1"})

	// a2: invalid fresh model + valid legacy model -> Model == nil; cache.read > input -> InputTokens == 0.
	a2 := visAssistantMsg("u1", 1300, 1400)
	a2["providerId"] = "acct"
	a2["modelId"] = ""
	a2["providerID"] = "old"
	a2["modelID"] = "GLM-4.7"
	a2["tokens"] = map[string]any{
		"input":  100,
		"output": 10,
		"cache":  map[string]any{"read": 150, "write": 0},
	}
	td.insertMessage("a2", "s-r9", intPtr(2), 1300, a2)
	td.insertPart("pa2", "a2", "s-r9", intPtr(0), 1300, map[string]any{"type": "text", "text": "ok 2"})

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-r9",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-r9: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)

	ap1 := sess.Nodes[1].Payload.(*domain.AssistantPayload)
	if ap1.Usage == nil ||
		ap1.Usage.InputTokens != 154 ||
		ap1.Usage.OutputTokens != 52 ||
		ap1.Usage.CacheReadTokens != 34944 ||
		ap1.Usage.CacheWriteTokens != 100 ||
		ap1.Usage.ReasoningTokens != 17 {
		t.Fatalf("a1 usage unexpected: %+v", ap1.Usage)
	}

	ap2 := sess.Nodes[2].Payload.(*domain.AssistantPayload)
	if ap2.Model != nil {
		t.Fatalf("a2 invalid fresh model must not fall back to legacy, got %+v", ap2.Model)
	}
	if ap2.Usage == nil || ap2.Usage.InputTokens != 0 || ap2.Usage.CacheReadTokens != 150 || ap2.Usage.OutputTokens != 10 {
		t.Fatalf("a2 underflow usage unexpected: %+v", ap2.Usage)
	}
}

func TestR10_FilePartMediaSplitAndTextReferences(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	imgBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02}
	existingImgPath := filepath.Join(tmp, "shot.png")
	if err := os.WriteFile(existingImgPath, imgBytes, 0o644); err != nil {
		t.Fatalf("write shot.png: %v", err)
	}
	missingImgPath := filepath.Join(tmp, "gone.png")

	td.insertSession(sessInsert{ID: "s-r10", Directory: "/repo"})
	td.insertMessage("u1", "s-r10", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("p-text", "u1", "s-r10", intPtr(0), 1000, map[string]any{"type": "text", "text": "Inspect these files"})
	// 1. text/plain README.md -> ReferencedFiles ONLY, no RawAttachmentRef.
	td.insertPart("p-readme", "u1", "s-r10", intPtr(1), 1000, map[string]any{
		"type":     "file",
		"mime":     "text/plain",
		"filename": "README.md",
		"url":      "/repo/README.md",
		"source":   map[string]any{"type": "file", "path": "/repo/README.md"},
	})
	// 2. Inline base64 image -> InlineAttachmentSource.
	td.insertPart("p-inline", "u1", "s-r10", intPtr(2), 1000, map[string]any{
		"type":     "file",
		"mime":     "image/png",
		"filename": "inline.png",
		"url":      "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes),
	})
	// 3. Existing local image -> LocalFileAttachmentSource.
	td.insertPart("p-local", "u1", "s-r10", intPtr(3), 1000, map[string]any{
		"type":     "file",
		"mime":     "image/png",
		"filename": "shot.png",
		"source":   map[string]any{"type": "file", "path": existingImgPath},
	})
	// 4. Missing local image -> still LocalFileAttachmentSource (non-blocking parse; Vault marks MissingOnSource).
	td.insertPart("p-missing", "u1", "s-r10", intPtr(4), 1000, map[string]any{
		"type":     "file",
		"mime":     "image/png",
		"filename": "gone.png",
		"url":      missingImgPath,
	})

	// Session with ONLY a text/plain file reference (no prompt text) -> still substantive, 0 attachments.
	td.insertSession(sessInsert{ID: "s-ref-only", Directory: "/repo"})
	td.insertMessage("ur1", "s-ref-only", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("pr1", "ur1", "s-ref-only", intPtr(0), 1000, map[string]any{
		"type":     "file",
		"mime":     "text/plain",
		"filename": "README.md",
		"source":   map[string]any{"path": "/repo/README.md"},
	})

	adapter := New()
	out, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-r10",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || out.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-r10: out=%+v err=%v", out, err)
	}
	sess := assertValidDraft(t, out.Draft)

	up := sess.Nodes[0].Payload.(*domain.UserPayload)
	if len(up.ReferencedFiles) != 1 || up.ReferencedFiles[0].Filename != "README.md" || up.ReferencedFiles[0].Path != "/repo/README.md" || up.ReferencedFiles[0].MediaType != "text/plain" {
		t.Fatalf("ReferencedFiles unexpected: %+v", up.ReferencedFiles)
	}
	if len(up.AttachmentIDs) != 3 || len(out.Draft.RawAttachments) != 3 {
		t.Fatalf("expected 3 multimedia attachments, got ids=%d raw=%d", len(up.AttachmentIDs), len(out.Draft.RawAttachments))
	}

	byAtt := make(map[domain.AttachmentID]domain.RawAttachmentRef)
	for _, r := range out.Draft.RawAttachments {
		byAtt[r.AttachmentID] = r
	}
	inlineRef := byAtt["u1:att:p-inline"]
	if inlineRef.Source.Kind != domain.AttachmentSourceInlineBytes || string(inlineRef.Source.Bytes) != string(imgBytes) {
		t.Fatalf("inline attachment unexpected: %+v", inlineRef)
	}
	localRef := byAtt["u1:att:p-local"]
	if localRef.Source.Kind != domain.AttachmentSourceLocalFile || localRef.Source.Path != existingImgPath {
		t.Fatalf("local attachment unexpected: %+v", localRef)
	}
	missingRef := byAtt["u1:att:p-missing"]
	if missingRef.Source.Kind != domain.AttachmentSourceLocalFile || missingRef.Source.Path != missingImgPath {
		t.Fatalf("missing local attachment unexpected: %+v", missingRef)
	}

	// Verify ref-only session is substantive and emits 0 RawAttachmentRefs.
	outRefOnly, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-ref-only",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || outRefOnly.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-ref-only: out=%+v err=%v", outRefOnly, err)
	}
	if len(outRefOnly.Draft.RawAttachments) != 0 {
		t.Fatalf("expected 0 RawAttachments for text-only file ref, got %d", len(outRefOnly.Draft.RawAttachments))
	}
	assertValidDraft(t, outRefOnly.Draft)
}

func TestEdgeCases_TargetedPathAutoDetectVanishedErrorAndLegacyPostCompactRevert(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "db.sqlite")
	td := newTestDB(t, dbPath)

	// 1. Legacy revert AFTER compaction boundary -> branching IS allowed after compact node.
	revertPostCompact := `{"keptMessageIDs":["m1","m2"],"targetMessageID":"m3","createdMessageID":"m4"}`
	td.insertSession(sessInsert{ID: "s-legacy-post", Directory: "/repo", Revert: strPtr(revertPostCompact)})
	td.insertMessage("m1", "s-legacy-post", intPtr(0), 1000, visUserMsg(1000))
	td.insertPart("p1", "m1", "s-legacy-post", intPtr(0), 1000, map[string]any{"type": "text", "text": "before"})
	td.insertMessage("m2", "s-legacy-post", intPtr(1), 1100, map[string]any{
		"role":    "user",
		"time":    map[string]any{"created": 1100},
		"summary": map[string]any{"body": "compact summary"},
		"semantics": map[string]any{
			"kind":                 "compact_summary",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	td.insertPart("p2", "m2", "s-legacy-post", intPtr(0), 1100, map[string]any{"type": "compaction", "compactBoundary": map[string]any{"boundaryId": "b1"}})
	td.insertMessage("m3", "s-legacy-post", intPtr(2), 1200, visUserMsg(1200))
	td.insertPart("p3", "m3", "s-legacy-post", intPtr(0), 1200, map[string]any{"type": "text", "text": "reverted post-compact"})
	td.insertMessage("m4", "s-legacy-post", intPtr(3), 1300, visUserMsg(1300))
	td.insertPart("p4", "m4", "s-legacy-post", intPtr(0), 1300, map[string]any{"type": "text", "text": "active post-compact"})

	// 2. Non-cancelled assistant error + remote unresolved attachment + legacy timeline model.
	td.insertSession(sessInsert{ID: "s-err", Directory: "/repo"})
	td.insertMessage("e0", "s-err", intPtr(0), 1000, map[string]any{
		"role": "assistant",
		"time": map[string]any{"created": 1000},
		"semantics": map[string]any{
			"kind":                 "timeline_event",
			"uiVisibility":         "visible",
			"providerVisibility":   "hidden",
			"transcriptVisibility": "visible",
		},
	})
	td.insertPart("pe0", "e0", "s-err", intPtr(0), 1000, map[string]any{
		"type":      "timeline",
		"fromModel": map[string]any{"providerID": "old", "modelID": "GLM-4.6"},
		"toModel":   map[string]any{"providerID": "old", "modelID": "GLM-4.7"},
	})
	td.insertMessage("e1", "s-err", intPtr(1), 1100, visUserMsg(1100))
	td.insertPart("pe1", "e1", "s-err", intPtr(0), 1100, map[string]any{"type": "text", "text": "check remote"})
	td.insertPart("pe1f", "e1", "s-err", intPtr(1), 1100, map[string]any{
		"type":     "file",
		"mime":     "application/pdf",
		"filename": "spec.pdf",
		"url":      "https://example.com/spec.pdf",
	})
	errAsst := visAssistantMsg("e1", 1200, 1250)
	delete(errAsst, "finish")
	errAsst["error"] = map[string]any{"name": "RateLimitError", "data": map[string]any{"message": "429"}}
	td.insertMessage("e2", "s-err", intPtr(2), 1200, errAsst)

	adapter := New()

	// TargetedPath with empty SourceKind ignores unrelated .jsonl file.
	unrelated := filepath.Join(tmp, "transcript.jsonl")
	if err := os.WriteFile(unrelated, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}
	ignoredScopes, err := adapter.Discover(ctx, domain.TargetedPathScope("", unrelated), domain.SourceConfig{})
	if err != nil || len(ignoredScopes) != 0 {
		t.Fatalf("expected empty scopes for unrelated .jsonl, got %+v err=%v", ignoredScopes, err)
	}

	// TargetedPath with empty SourceKind discovers directory containing db.sqlite.
	dirScopes, err := adapter.Discover(ctx, domain.TargetedPathScope("", tmp), domain.SourceConfig{})
	if err != nil || len(dirScopes) != 1 || len(dirScopes[0].Candidates) != 2 {
		t.Fatalf("expected 2 candidates from auto-detected dir, got %+v err=%v", dirScopes, err)
	}

	// Verify legacy post-compact revert creates branch point at m2 with heads [m3, m4].
	outPost, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-legacy-post",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || outPost.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-legacy-post: out=%+v err=%v", outPost, err)
	}
	sessPost := assertValidDraft(t, outPost.Draft)
	bps := sessPost.BranchPoints()
	if len(bps) != 1 || bps[0].ForkNodeID != "m2" || fmt.Sprint(bps[0].BranchHeadIDs) != fmt.Sprint([]domain.NodeID{"m3", "m4"}) {
		t.Fatalf("unexpected post-compact legacy branch points: %+v", bps)
	}

	// Verify s-err: legacy timeline text, Unresolved remote attachment, StopReasonError & TerminalStatusErrorAborted.
	outErr, err := adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "s-err",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if err != nil || outErr.Kind != domain.SourceParseOutcomeDraft {
		t.Fatalf("parse s-err: out=%+v err=%v", outErr, err)
	}
	sessErr := assertValidDraft(t, outErr.Draft)
	if sessErr.TerminalStatus != domain.TerminalStatusErrorAborted {
		t.Fatalf("TerminalStatus = %q, want error_aborted", sessErr.TerminalStatus)
	}
	if sp := sessErr.Nodes[0].Payload.(*domain.SystemPayload); sp.Content != "model GLM-4.6 -> GLM-4.7" {
		t.Fatalf("legacy timeline content = %q", sp.Content)
	}
	if len(outErr.Draft.RawAttachments) != 1 || outErr.Draft.RawAttachments[0].Source.Kind != domain.AttachmentSourceUnresolved {
		t.Fatalf("expected 1 unresolved attachment for remote URL, got %+v", outErr.Draft.RawAttachments)
	}
	if ap := sessErr.Nodes[2].Payload.(*domain.AssistantPayload); ap.StopReason == nil || ap.StopReason.Kind != domain.StopReasonError {
		t.Fatalf("expected StopReasonError, got %+v", ap.StopReason)
	}

	// Vanished session returns ErrSourceMissing / ErrSourceUnreadable.
	_, err = adapter.Parse(ctx, domain.DiscoveredCandidate{
		Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: domain.ScopeKey(dbPath), SourcePath: dbPath},
		RawSessionID: "does-not-exist",
		Fidelity:     domain.SourceFidelityFull,
	}, nil)
	if !errors.Is(err, domain.ErrSourceMissing) || !errors.Is(err, domain.ErrSourceUnreadable) {
		t.Fatalf("vanished session err = %v, want ErrSourceMissing & ErrSourceUnreadable", err)
	}
}
