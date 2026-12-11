package ingestion_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/bamecho/engram/internal/adapter/antigravity"
	"github.com/bamecho/engram/internal/adapter/zcode"
	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/ingestion"
	"github.com/bamecho/engram/internal/vault"
)

const (
	agUUID1 = "11111111-1111-4111-8111-111111111111"
	agUUID2 = "22222222-2222-4222-8222-222222222222"
	agUUID3 = "33333333-3333-4333-8333-333333333333"
)

type testEnv struct {
	t           *testing.T
	tmpDir      string
	desktopRoot string
	cliRoot     string
	zcodeDBPath string
	vault       *vault.Vault
	store       *archive.Store
	engine      *ingestion.Engine
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	v, err := vault.New(filepath.Join(tmp, "engram", "blobs"))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	s, err := archive.Open(filepath.Join(tmp, "engram", "archive.db"), v)
	if err != nil {
		t.Fatalf("archive.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	desktopRoot := filepath.Join(tmp, "ag-desktop")
	cliRoot := filepath.Join(tmp, "ag-cli")
	zcodeDBPath := filepath.Join(tmp, "zcode", "db.sqlite")

	eng := ingestion.New(s, v, antigravity.NewDesktop(), antigravity.NewCLI(), zcode.New())
	return &testEnv{
		t:           t,
		tmpDir:      tmp,
		desktopRoot: desktopRoot,
		cliRoot:     cliRoot,
		zcodeDBPath: zcodeDBPath,
		vault:       v,
		store:       s,
		engine:      eng,
	}
}

func (e *testEnv) sourceConfig(excluded ...string) domain.SourceConfig {
	return domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindAntigravityDesktop: {e.desktopRoot},
			domain.SourceKindAntigravityCLI:     {e.cliRoot},
			domain.SourceKindZCode:              {e.zcodeDBPath},
		},
		ExcludedProjects: excluded,
	}
}

func writeAGTranscript(t testing.TB, root, uuid, filename, content string) string {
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

func basicAGLines(prompt, reply string) string {
	return strings.Join([]string{
		fmt.Sprintf(`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\n%s\n</USER_REQUEST>"}`, prompt),
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"%s","status":"DONE","input_tokens":100,"output_tokens":40,"cache_read_tokens":20}`, reply),
	}, "\n") + "\n"
}

type agSummary struct {
	id           string
	title        string
	workspaceURI string
	parentID     string
	nestingDepth int
}

func writeAGSummaryDB(t testing.TB, root string, rows []agSummary) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	dbPath := filepath.Join(root, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open summary db: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS conversation_summaries (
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
		wsJSON := ""
		if r.workspaceURI != "" {
			raw, _ := json.Marshal([]string{r.workspaceURI})
			wsJSON = string(raw)
		}
		_, err := db.Exec(
			`INSERT OR REPLACE INTO conversation_summaries (conversation_id, title, workspace_uris, parent_conversation_id, nesting_depth) VALUES (?, ?, ?, ?, ?)`,
			r.id, r.title, wsJSON, r.parentID, r.nestingDepth,
		)
		if err != nil {
			t.Fatalf("insert summary row: %v", err)
		}
	}
	return dbPath
}

type zcodeFixtureDB struct {
	t    testing.TB
	path string
	db   *sql.DB
}

func newZCodeFixtureDB(t testing.TB, path string) *zcodeFixtureDB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir zcode dir: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open zcode db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const schema = `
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
		t.Fatalf("init zcode schema: %v", err)
	}
	return &zcodeFixtureDB{t: t, path: path, db: db}
}

func (z *zcodeFixtureDB) addSimpleSession(id, taskType, dir, title, userText, assistantText string, fileParts ...map[string]any) {
	z.t.Helper()
	if taskType == "" {
		taskType = "interactive"
	}
	created := int64(1767600000000)
	_, err := z.db.Exec(
		`INSERT INTO session (id, task_type, directory, title, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
		id, taskType, dir, title, created, created+2000,
	)
	if err != nil {
		z.t.Fatalf("insert zcode session %s: %v", id, err)
	}

	uMsgID := id + "_m1"
	aMsgID := id + "_m2"

	uData, _ := json.Marshal(map[string]any{
		"role": "user",
		"time": map[string]any{"created": created},
	})
	aData, _ := json.Marshal(map[string]any{
		"role":     "assistant",
		"parentID": uMsgID,
		"model":    map[string]any{"providerID": "anthropic", "modelID": "claude-sonnet-4"},
		"tokens": map[string]any{
			"input":  150,
			"output": 50,
			"cache":  map[string]any{"read": 100, "write": 10},
		},
		"finish": "stop",
		"time":   map[string]any{"created": created + 1000, "completed": created + 2000},
	})

	if _, err := z.db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, 1), (?, ?, ?, ?, ?, 2)`,
		uMsgID, id, created, created, string(uData),
		aMsgID, id, created+1000, created+2000, string(aData),
	); err != nil {
		z.t.Fatalf("insert zcode messages: %v", err)
	}

	uPartData, _ := json.Marshal(map[string]any{"type": "text", "text": userText})
	aPartData, _ := json.Marshal(map[string]any{"type": "text", "text": assistantText})
	if _, err := z.db.Exec(
		`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?, 1), (?, ?, ?, ?, ?, ?, 1)`,
		id+"_p1", uMsgID, id, created, created, string(uPartData),
		id+"_p2", aMsgID, id, created+1000, created+2000, string(aPartData),
	); err != nil {
		z.t.Fatalf("insert zcode parts: %v", err)
	}

	for idx, fp := range fileParts {
		raw, _ := json.Marshal(fp)
		if _, err := z.db.Exec(
			`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("%s_pf%d", id, idx), uMsgID, id, created, created, string(raw), idx+2,
		); err != nil {
			z.t.Fatalf("insert zcode file part: %v", err)
		}
	}
}

func TestExtractMultiSourceAndIdempotentNoop(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	// R2: Desktop and CLI share the exact same raw UUID and must remain isolated.
	desktopTx := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("Desktop task", "Desktop done"))
	writeAGSummaryDB(t, env.desktopRoot, []agSummary{{id: agUUID1, title: "Desktop Session", workspaceURI: "file:///repo/app"}})

	writeAGTranscript(t, env.cliRoot, agUUID1, "transcript_full.jsonl", basicAGLines("CLI task", "CLI done"))
	writeAGSummaryDB(t, env.cliRoot, []agSummary{{id: agUUID1, title: "CLI Session", workspaceURI: "file:///repo/app"}})

	imgPath := filepath.Join(env.tmpDir, "shot.png")
	imgBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	if err := os.WriteFile(imgPath, imgBytes, 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}

	zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
	zdb.addSimpleSession("zc-1", "interactive", "/repo/app", "ZCode Main", "Check screenshot", "Looks good",
		map[string]any{"type": "file", "mime": "image/png", "url": "file://" + imgPath, "filename": "shot.png"},
		map[string]any{"type": "file", "mime": "text/markdown", "url": "file:///repo/app/README.md", "filename": "README.md"},
	)
	zdb.addSimpleSession("zc-side", "selection_side_chat", "/repo/app", "Side Chat", "Explain line", "It loops")

	desktopStatBefore, err := os.Stat(desktopTx)
	if err != nil {
		t.Fatalf("stat desktop tx: %v", err)
	}

	cfg := env.sourceConfig()
	rep1, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("Extract #1: %v", err)
	}
	if rep1.Added != 4 || rep1.Updated != 0 || rep1.Skipped != 0 || rep1.Ignored != 0 || rep1.MarkedMissing != 0 {
		t.Fatalf("unexpected report #1: %+v", rep1)
	}
	if len(rep1.Failed) != 0 || len(rep1.Warnings) != 0 {
		t.Fatalf("unexpected failures/warnings #1: failed=%+v warnings=%+v", rep1.Failed, rep1.Warnings)
	}

	// R1: source file untouched.
	desktopStatAfter, err := os.Stat(desktopTx)
	if err != nil {
		t.Fatalf("stat desktop tx after: %v", err)
	}
	if !desktopStatBefore.ModTime().Equal(desktopStatAfter.ModTime()) || desktopStatBefore.Size() != desktopStatAfter.Size() {
		t.Fatalf("source transcript modified during extract")
	}

	// Verify R2 isolation and ZCode SideChat + ReferencedFiles + Vault attachment.
	desktopID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID1)
	cliID := domain.DeriveSessionID(domain.SourceKindAntigravityCLI, domain.ScopeKey(env.cliRoot), agUUID1)
	if desktopID == cliID {
		t.Fatalf("expected distinct SessionIDs for desktop vs cli with same UUID")
	}
	desktopSess, err := env.store.Get(ctx, desktopID)
	if err != nil || desktopSess.Title != "Desktop Session" {
		t.Fatalf("get desktop session: %v %+v", err, desktopSess)
	}
	cliSess, err := env.store.Get(ctx, cliID)
	if err != nil || cliSess.Title != "CLI Session" {
		t.Fatalf("get cli session: %v %+v", err, cliSess)
	}

	zcSideID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(env.zcodeDBPath), "zc-side")
	zcSideSess, err := env.store.Get(ctx, zcSideID)
	if err != nil {
		t.Fatalf("get zcode side_chat: %v", err)
	}
	if zcSideSess.Mode != domain.SessionModeSideChat {
		t.Fatalf("expected SideChat mode, got %q", zcSideSess.Mode)
	}

	zcMainID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(env.zcodeDBPath), "zc-1")
	zcMainSess, err := env.store.Get(ctx, zcMainID)
	if err != nil {
		t.Fatalf("get zcode main: %v", err)
	}
	if len(zcMainSess.Attachments) != 1 || zcMainSess.Attachments[0].State.Kind != domain.AttachmentStateArchived {
		t.Fatalf("expected 1 archived attachment, got %+v", zcMainSess.Attachments)
	}
	// Delete source image and verify offline read from vault (R8).
	if err := os.Remove(imgPath); err != nil {
		t.Fatalf("remove source image: %v", err)
	}
	blob, err := env.vault.Read(ctx, zcMainSess.Attachments[0].State.ContentHash)
	if err != nil || string(blob) != string(imgBytes) {
		t.Fatalf("offline vault read failed: err=%v len=%d", err, len(blob))
	}

	// R4: Second run is fully idempotent no-op.
	rep2, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("Extract #2: %v", err)
	}
	if rep2.Skipped != 4 || rep2.Added != 0 || rep2.Updated != 0 || rep2.MarkedMissing != 0 || len(rep2.Failed) != 0 {
		t.Fatalf("expected all 4 skipped on #2, got %+v", rep2)
	}

	// R4: Incremental append advances activeHeadId.
	appended := basicAGLines("Desktop task", "Desktop done") +
		`{"type":"USER_INPUT","step_index":2,"created_at":"2026-04-01T10:01:00Z","content":"<USER_REQUEST>\nFollow up\n</USER_REQUEST>"}` + "\n" +
		`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-04-01T10:01:05Z","content":"Done follow up.","status":"DONE"}` + "\n"
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", appended)

	rep3, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("Extract #3: %v", err)
	}
	if rep3.Updated != 1 || rep3.Added != 0 || rep3.Skipped != 0 {
		t.Fatalf("expected 1 updated on incremental append, got %+v", rep3)
	}
	updatedDesktop, err := env.store.Get(ctx, desktopID)
	if err != nil {
		t.Fatalf("get updated desktop session: %v", err)
	}
	if len(updatedDesktop.Nodes) <= len(desktopSess.Nodes) || updatedDesktop.ActiveHeadID == desktopSess.ActiveHeadID {
		t.Fatalf("expected active head to advance and nodes to grow: before=%d/%s after=%d/%s",
			len(desktopSess.Nodes), desktopSess.ActiveHeadID, len(updatedDesktop.Nodes), updatedDesktop.ActiveHeadID)
	}

	// Force extract rebuilds all sessions.
	repForce, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: cfg,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Extract force: %v", err)
	}
	if repForce.Updated != 4 || repForce.Added != 0 || repForce.Skipped != 0 {
		t.Fatalf("expected 4 rebuilt/updated on force extract, got %+v", repForce)
	}
}

func TestExtractProjectExclusion(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("Keep", "Ok"))
	writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", basicAGLines("Skip me", "Ok"))
	writeAGSummaryDB(t, env.desktopRoot, []agSummary{
		{id: agUUID1, title: "Allowed", workspaceURI: "file:///work/public"},
		{id: agUUID2, title: "Secret", workspaceURI: "file:///work/secret/subproject"},
	})

	zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
	zdb.addSimpleSession("zc-ok", "interactive", "/work/public", "Public", "hi", "hello")
	zdb.addSimpleSession("zc-secret", "interactive", "/work/secret", "Secret", "hi", "hello")

	// Also verify engine-level post-Parse exclusion when an adapter does not filter during Discover.
	mockAdapter := &stubAdapter{
		kind: domain.SourceKindAntigravityCLI,
		discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
			return []domain.ScopeDiscovery{{
				SourceKind: domain.SourceKindAntigravityCLI,
				ScopeKey:   "/mock-cli",
				Status:     domain.CompleteInventory(),
				Candidates: []domain.DiscoveredCandidate{{
					Locator:      domain.SourceLocator{SourceKind: domain.SourceKindAntigravityCLI, ScopeKey: "/mock-cli", SourcePath: "/mock-cli/s1"},
					RawSessionID: "mock-excl",
					Fidelity:     domain.SourceFidelityFull,
				}},
			}}, nil
		},
		parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
			d := makeValidDraft(cand.Locator, cand.RawSessionID, "/work/secret/nested", "hash-excl", domain.SourceFidelityFull)
			return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeDraft, Draft: &d}, nil
		},
	}

	eng := ingestion.New(env.store, env.vault, antigravity.NewDesktop(), mockAdapter, zcode.New())
	rep, err := eng.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: env.sourceConfig("/work/secret"),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if rep.Added != 2 || rep.Ignored != 0 || rep.Skipped != 0 || len(rep.Failed) != 0 {
		t.Fatalf("expected only 2 non-excluded sessions added, got %+v", rep)
	}

	all, err := env.store.List(ctx, domain.SessionFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 archived sessions, got %d", len(all))
	}
}

func TestExtractFaultIsolationAndEmptyShells(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	// Healthy session, corrupted JSONL session, and empty-shell session in the same Antigravity root.
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("Healthy", "Done"))
	corruptPath := writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", "{corrupted-json\n")
	writeAGTranscript(t, env.desktopRoot, agUUID3, "transcript_full.jsonl",
		`{"type":"SYSTEM_MESSAGE","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"heartbeat"}`+"\n")

	// Failing Discover on CLI + invalid tree draft on ZCode must not abort Desktop or healthy ZCode siblings.
	failingDiscoverCLI := &stubAdapter{
		kind: domain.SourceKindAntigravityCLI,
		discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
			return nil, errors.New("cli root boom")
		},
	}
	mixedZCode := &stubAdapter{
		kind: domain.SourceKindZCode,
		discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
			return []domain.ScopeDiscovery{{
				SourceKind: domain.SourceKindZCode,
				ScopeKey:   "/mock-zcode",
				Status:     domain.CompleteInventory(),
				Candidates: []domain.DiscoveredCandidate{
					{
						Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/mock-zcode", SourcePath: "/mock-zcode/bad-tree"},
						RawSessionID: "bad-tree",
						Fidelity:     domain.SourceFidelityFull,
					},
					{
						Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/mock-zcode", SourcePath: "/mock-zcode/good"},
						RawSessionID: "good",
						Fidelity:     domain.SourceFidelityFull,
					},
				},
			}}, nil
		},
		parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
			d := makeValidDraft(cand.Locator, cand.RawSessionID, "/repo", domain.ContentHash("h-"+cand.RawSessionID), domain.SourceFidelityFull)
			if cand.RawSessionID == "bad-tree" {
				d.ActiveHeadID = "nonexistent-head" // triggers ErrTreeInvariantViolation
			}
			return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeDraft, Draft: &d}, nil
		},
	}

	eng := ingestion.New(env.store, env.vault, antigravity.NewDesktop(), failingDiscoverCLI, mixedZCode)
	rep, err := eng.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: env.sourceConfig(),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if rep.Added != 2 {
		t.Fatalf("expected 2 healthy sessions added, got %+v", rep)
	}
	if rep.Ignored != 1 {
		t.Fatalf("expected 1 empty shell ignored, got %+v", rep)
	}
	if len(rep.Failed) != 3 {
		t.Fatalf("expected 3 failed items (corrupt JSONL, CLI discover, bad tree), got %+v", rep.Failed)
	}

	foundCorrupt := false
	for _, f := range rep.Failed {
		if f.SourcePath == corruptPath && f.RawSessionID == agUUID2 {
			foundCorrupt = true
		}
	}
	if !foundCorrupt {
		t.Fatalf("expected corrupt transcript in report.Failed, got %+v", rep.Failed)
	}
}

func TestExtractFidelityDowngradeBlocked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	fullPath := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("Full prompt", "Full answer"))
	cfg := env.sourceConfig()

	rep1, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil || rep1.Added != 1 {
		t.Fatalf("initial extract: err=%v rep=%+v", err, rep1)
	}

	// Remove transcript_full.jsonl and leave only truncated transcript.jsonl, plus add a new healthy sibling.
	if err := os.Remove(fullPath); err != nil {
		t.Fatalf("remove full transcript: %v", err)
	}
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript.jsonl", basicAGLines("Truncated prompt", "Truncated answer"))
	writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", basicAGLines("Healthy sibling", "Sibling answer"))

	rep2, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("Extract #2: %v", err)
	}
	if rep2.Added != 1 || rep2.Updated != 0 || len(rep2.Failed) != 1 {
		t.Fatalf("expected 1 added sibling and 1 downgrade failure, got %+v", rep2)
	}
	if !strings.Contains(rep2.Failed[0].Reason, domain.ErrFidelityDowngradeBlocked.Error()) {
		t.Fatalf("expected fidelity downgrade error in failed reason, got %q", rep2.Failed[0].Reason)
	}

	// Verify Full archive was preserved intact and stayed Online.
	id1 := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID1)
	sess1, err := env.store.Get(ctx, id1)
	if err != nil {
		t.Fatalf("get sess1: %v", err)
	}
	if sess1.SyncState.Fidelity != domain.SourceFidelityFull || sess1.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected Full/Online preserved, got fidelity=%s status=%s", sess1.SyncState.Fidelity, sess1.SourceStatus)
	}
}

func TestExtractAttachmentsAndMissingWarnings(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	// ZCode session with: 1 valid image, 1 missing image, and 1 README.md text reference.
	validImg := filepath.Join(env.tmpDir, "ok.png")
	if err := os.WriteFile(validImg, []byte("png-data"), 0o644); err != nil {
		t.Fatalf("write ok.png: %v", err)
	}
	missingImg := filepath.Join(env.tmpDir, "gone.png")

	zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
	zdb.addSimpleSession("zc-att", "interactive", "/repo/app", "With attachments", "Inspect these", "Done",
		map[string]any{"type": "file", "mime": "image/png", "url": "file://" + validImg, "filename": "ok.png"},
		map[string]any{"type": "file", "mime": "image/png", "url": "file://" + missingImg, "filename": "gone.png"},
		map[string]any{"type": "file", "mime": "text/markdown", "url": "file:///repo/app/README.md", "filename": "README.md"},
	)

	// Antigravity session with unknown step.media -> Unresolved -> MissingOnSource + warning (02-R10).
	mediaTranscript := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\nSee media\n</USER_REQUEST>","media":[{"unknown_blob":123}]}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"Acknowledged.","status":"DONE"}`,
	}, "\n") + "\n"
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", mediaTranscript)

	rep, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.AllConfiguredScope(),
		Config: env.sourceConfig(),
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if rep.Added != 2 || len(rep.Failed) != 0 {
		t.Fatalf("expected 2 sessions added without errors, got %+v", rep)
	}
	if len(rep.Warnings) != 2 {
		t.Fatalf("expected 2 MissingAttachmentWarnings (missing png + unresolved AG media), got %+v", rep.Warnings)
	}

	zcID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(env.zcodeDBPath), "zc-att")
	zcSess, err := env.store.Get(ctx, zcID)
	if err != nil {
		t.Fatalf("get zcode session: %v", err)
	}
	if len(zcSess.Attachments) != 2 {
		t.Fatalf("expected 2 attachments (excluding README.md), got %+v", zcSess.Attachments)
	}
	archivedCount, missingCount := 0, 0
	for _, a := range zcSess.Attachments {
		switch a.State.Kind {
		case domain.AttachmentStateArchived:
			archivedCount++
		case domain.AttachmentStateMissingOnSource:
			missingCount++
		}
	}
	if archivedCount != 1 || missingCount != 1 {
		t.Fatalf("expected 1 archived + 1 missing attachment, got archived=%d missing=%d", archivedCount, missingCount)
	}

	// Verify README.md landed in UserPayload.ReferencedFiles without creating an attachment or warning.
	foundRef := false
	for _, n := range zcSess.Nodes {
		if up, ok := n.Payload.(*domain.UserPayload); ok {
			for _, ref := range up.ReferencedFiles {
				if ref.Filename == "README.md" {
					foundRef = true
				}
			}
		}
	}
	if !foundRef {
		t.Fatalf("expected README.md in UserPayload.ReferencedFiles")
	}
}

func TestExtractScopedMissingReconciliationAndRestore(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	tx1Content := basicAGLines("AG One", "Reply One")
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", tx1Content)
	tx2Path := writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", basicAGLines("AG Two", "Reply Two"))
	summaryPath := writeAGSummaryDB(t, env.desktopRoot, []agSummary{
		{id: agUUID1, title: "Title One", workspaceURI: "file:///repo/one"},
		{id: agUUID2, title: "Title Two", workspaceURI: "file:///repo/two"},
	})

	zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
	zdb.addSimpleSession("zc-1", "interactive", "/repo/z", "Z1", "p1", "a1")
	zdb.addSimpleSession("zc-2", "interactive", "/repo/z", "Z2", "p2", "a2")

	cfg := env.sourceConfig()
	rep1, err := env.engine.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope(), Config: cfg})
	if err != nil || rep1.Added != 4 {
		t.Fatalf("initial extract: err=%v rep=%+v", err, rep1)
	}

	agID1 := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID1)
	agID2 := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID2)
	zcID1 := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(env.zcodeDBPath), "zc-1")

	// Remove AG session 1 from disk.
	if err := os.RemoveAll(filepath.Join(env.desktopRoot, "brain", agUUID1)); err != nil {
		t.Fatalf("remove agUUID1: %v", err)
	}

	// R5: TargetedPath scan must NOT mark other sessions Missing.
	repTargeted, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.TargetedPathScope(domain.SourceKindAntigravityDesktop, tx2Path),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("targeted extract: %v", err)
	}
	if repTargeted.MarkedMissing != 0 {
		t.Fatalf("targeted path must not mark missing, got %+v", repTargeted)
	}
	s1, err := env.store.Get(ctx, agID1)
	if err != nil || s1.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("agID1 should still be Online after targeted scan: err=%v status=%s", err, s1.SourceStatus)
	}

	// R5: BySource(ZCode) must NOT mark Antigravity sessions Missing.
	repZCode, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindZCode),
		Config: cfg,
	})
	if err != nil || repZCode.MarkedMissing != 0 {
		t.Fatalf("zcode scan should not mark AG missing: err=%v rep=%+v", err, repZCode)
	}

	// R5: BySource(AntigravityDesktop) with complete inventory marks agID1 Missing while preserving archive.
	repAG, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("by-source AG extract: %v", err)
	}
	if repAG.MarkedMissing != 1 || repAG.Skipped != 1 {
		t.Fatalf("expected 1 marked missing + 1 skipped, got %+v", repAG)
	}
	s1, err = env.store.Get(ctx, agID1)
	if err != nil || s1.SourceStatus != domain.SourceStatusMissing || len(s1.Nodes) == 0 {
		t.Fatalf("expected agID1 Missing with nodes preserved, got err=%v status=%s nodes=%d", err, s1.SourceStatus, len(s1.Nodes))
	}

	// Lifecycle: restoring agID1 with unchanged content transitions Missing -> Online.
	writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", tx1Content)
	repRestore, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("restore extract: %v", err)
	}
	if repRestore.Updated != 1 || repRestore.Skipped != 1 || repRestore.MarkedMissing != 0 {
		t.Fatalf("expected 1 updated (restored) + 1 skipped, got %+v", repRestore)
	}
	s1, err = env.store.Get(ctx, agID1)
	if err != nil || s1.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected agID1 back Online, got err=%v status=%s", err, s1.SourceStatus)
	}

	// Next scan is idempotent again.
	repNoop, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	if err != nil || repNoop.Skipped != 2 || repNoop.Updated != 0 {
		t.Fatalf("expected idempotent 2 skipped after restore, got err=%v rep=%+v", err, repNoop)
	}

	// 02-R2: Exclusively lock conversation_summaries.db and remove agUUID1; InventoryIncomplete must prevent MarkMissingOutside,
	// while updated agUUID2 still preserves its cached Title/ProjectDir via Cursor!
	lockDB, err := sql.Open("sqlite", summaryPath)
	if err != nil {
		t.Fatalf("open summary db for lock: %v", err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire summary db conn: %v", err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("begin exclusive on summary db: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(env.desktopRoot, "brain", agUUID1)); err != nil {
		t.Fatalf("remove agUUID1 while summary locked: %v", err)
	}
	writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", basicAGLines("AG Two updated", "Reply Two updated"))

	repLocked, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindAntigravityDesktop),
		Config: cfg,
	})
	_, _ = lockConn.ExecContext(ctx, "ROLLBACK")
	if err != nil {
		t.Fatalf("extract with locked summary db: %v", err)
	}
	if repLocked.MarkedMissing != 0 {
		t.Fatalf("02-R2 violated: locked summary DB must not mark sessions missing, got %+v", repLocked)
	}
	if repLocked.Updated != 1 || len(repLocked.Failed) == 0 {
		t.Fatalf("expected updated agUUID2 + summary DB failure item, got %+v", repLocked)
	}
	s1, err = env.store.Get(ctx, agID1)
	if err != nil || s1.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected agID1 to remain Online on InventoryIncomplete, got %s", s1.SourceStatus)
	}
	s2, err := env.store.Get(ctx, agID2)
	if err != nil || s2.Title != "Title Two" || s2.ProjectDir != "/repo/two" {
		t.Fatalf("expected cached cursor metadata preserved during summary DB lock, got title=%q projectDir=%q", s2.Title, s2.ProjectDir)
	}

	// 02-R2: Corrupt ZCode db.sqlite (drop part table) must NOT mark archived ZCode sessions Missing.
	if _, err := zdb.db.Exec(`DROP TABLE part`); err != nil {
		t.Fatalf("drop part table: %v", err)
	}
	repCorruptZCode, err := env.engine.Extract(ctx, domain.ExtractCommand{
		Scope:  domain.BySourceScope(domain.SourceKindZCode),
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("extract corrupted zcode db: %v", err)
	}
	if repCorruptZCode.MarkedMissing != 0 || len(repCorruptZCode.Failed) == 0 {
		t.Fatalf("02-R2 violated on corrupt zcode db: %+v", repCorruptZCode)
	}
	zc1, err := env.store.Get(ctx, zcID1)
	if err != nil || zc1.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected zcID1 to remain Online on corrupt zcode db, got err=%v status=%s", err, zc1.SourceStatus)
	}
}

func TestForceReextract(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)

	txPath := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("Initial", "Reply 1"))
	writeAGSummaryDB(t, env.desktopRoot, []agSummary{{id: agUUID1, title: "Original Title", workspaceURI: "file:///repo/app"}})

	zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
	zdb.addSimpleSession("zc-1", "interactive", "/repo/app", "Z1", "Hello", "World")

	cfg := env.sourceConfig()
	if _, err := env.engine.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope(), Config: cfg}); err != nil {
		t.Fatalf("initial extract: %v", err)
	}

	agID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID1)
	zcID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(env.zcodeDBPath), "zc-1")

	// Unknown session -> ErrSessionNotFound.
	if _, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{
		SessionID: "0000000000000000000000000000000000000000000000000000000000000000",
		Config:    cfg,
	}); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}

	// Online Antigravity session -> Rebuilt (even with unchanged content).
	outcome, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: agID, Config: cfg})
	if err != nil {
		t.Fatalf("ForceReextract online AG: %v", err)
	}
	if outcome.Kind != domain.UpsertOutcomeRebuilt || outcome.SessionID != agID {
		t.Fatalf("expected Rebuilt for %s, got %+v", agID, outcome)
	}

	// Online ZCode session -> Rebuilt.
	zcOutcome, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: zcID, Config: cfg})
	if err != nil || zcOutcome.Kind != domain.UpsertOutcomeRebuilt {
		t.Fatalf("ForceReextract online ZCode: err=%v outcome=%+v", err, zcOutcome)
	}

	// TruncatedOnly source over Full archive -> ErrFidelityDowngradeBlocked.
	if err := os.Remove(txPath); err != nil {
		t.Fatalf("remove full transcript: %v", err)
	}
	truncPath := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript.jsonl", basicAGLines("Truncated", "Short"))
	beforeDowngrade, err := env.store.Get(ctx, agID)
	if err != nil {
		t.Fatalf("get before downgrade: %v", err)
	}
	if _, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: agID, Config: cfg}); !errors.Is(err, domain.ErrFidelityDowngradeBlocked) {
		t.Fatalf("expected ErrFidelityDowngradeBlocked, got %v", err)
	}
	afterDowngrade, err := env.store.Get(ctx, agID)
	if err != nil || afterDowngrade.SyncState.Fidelity != domain.SourceFidelityFull || !afterDowngrade.SyncState.LastSyncedAt.Equal(beforeDowngrade.SyncState.LastSyncedAt) {
		t.Fatalf("archive modified after blocked fidelity downgrade")
	}

	// Corrupted source -> ErrSourceCorrupted.
	if err := os.Remove(truncPath); err != nil {
		t.Fatalf("remove trunc transcript: %v", err)
	}
	corruptPath := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", "{broken\n")
	if _, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: agID, Config: cfg}); !errors.Is(err, domain.ErrSourceCorrupted) {
		t.Fatalf("expected ErrSourceCorrupted, got %v", err)
	}

	// Vanished source -> ErrSourceMissing with zero archive modification (R5).
	if err := os.Remove(corruptPath); err != nil {
		t.Fatalf("remove corrupt transcript: %v", err)
	}
	beforeMissing, err := env.store.Get(ctx, agID)
	if err != nil {
		t.Fatalf("get before missing: %v", err)
	}
	if _, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: agID, Config: cfg}); !errors.Is(err, domain.ErrSourceMissing) {
		t.Fatalf("expected ErrSourceMissing, got %v", err)
	}
	afterMissing, err := env.store.Get(ctx, agID)
	if err != nil || !afterMissing.SyncState.LastSyncedAt.Equal(beforeMissing.SyncState.LastSyncedAt) || afterMissing.SyncState.Fingerprint != beforeMissing.SyncState.Fingerprint {
		t.Fatalf("R5 violated: archive mutated when source missing")
	}

	// ZCode session row deleted -> ErrSourceMissing.
	if _, err := zdb.db.Exec(`DELETE FROM session WHERE id = ?`, "zc-1"); err != nil {
		t.Fatalf("delete zcode row: %v", err)
	}
	if _, err := env.engine.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: zcID, Config: cfg}); !errors.Is(err, domain.ErrSourceMissing) {
		t.Fatalf("expected ErrSourceMissing for deleted zcode row, got %v", err)
	}
}

func TestWriteLockBusyPropagation(t *testing.T) {
	ctx := context.Background()
	v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	adapter := &stubAdapter{
		kind: domain.SourceKindZCode,
		discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
			return []domain.ScopeDiscovery{{
				SourceKind: domain.SourceKindZCode,
				ScopeKey:   "/db.sqlite",
				Status:     domain.CompleteInventory(),
				Candidates: []domain.DiscoveredCandidate{{
					Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/db.sqlite", SourcePath: "/db.sqlite"},
					RawSessionID: "s1",
					Fidelity:     domain.SourceFidelityFull,
				}},
			}}, nil
		},
		parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
			d := makeValidDraft(cand.Locator, cand.RawSessionID, "/repo", "fp-1", domain.SourceFidelityFull)
			return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeDraft, Draft: &d}, nil
		},
	}

	// Lock busy on Upsert must abort Extract immediately.
	busyUpsert := &stubArchive{
		upsertErr: domain.ErrArchiveWriteLockBusy,
	}
	eng1 := ingestion.New(busyUpsert, v, adapter)
	if _, err := eng1.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope()}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("expected ErrArchiveWriteLockBusy from Extract.Upsert, got %v", err)
	}

	// Lock busy on MarkMissingOutside must abort Extract immediately.
	busyMarkMissing := &stubArchive{
		markMissingErr: domain.ErrArchiveWriteLockBusy,
	}
	eng2 := ingestion.New(busyMarkMissing, v, adapter)
	if _, err := eng2.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope()}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("expected ErrArchiveWriteLockBusy from Extract.MarkMissingOutside, got %v", err)
	}

	// Lock busy on ForceReextract.Upsert must propagate.
	sessID := domain.DeriveSessionID(domain.SourceKindZCode, "/db.sqlite", "s1")
	busyForce := &stubArchive{
		getSession: &domain.Session{
			ID:           sessID,
			SourceKind:   domain.SourceKindZCode,
			ScopeKey:     "/db.sqlite",
			RawSessionID: "s1",
			SyncState:    domain.SyncState{Fingerprint: "old", Fidelity: domain.SourceFidelityFull},
		},
		upsertErr: domain.ErrArchiveWriteLockBusy,
	}
	eng3 := ingestion.New(busyForce, v, adapter)
	if _, err := eng3.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: sessID}); !errors.Is(err, domain.ErrArchiveWriteLockBusy) {
		t.Fatalf("expected ErrArchiveWriteLockBusy from ForceReextract, got %v", err)
	}
}

func TestScopeValidationAndCanonicalAdapterOrder(t *testing.T) {
	ctx := context.Background()
	v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	var callOrder []domain.SourceKind
	makeRecorder := func(kind domain.SourceKind) domain.SourceAdapter {
		return &stubAdapter{
			kind: kind,
			discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
				callOrder = append(callOrder, kind)
				return nil, nil
			},
		}
	}

	// Register in non-canonical order and verify canonical execution order.
	eng := ingestion.New(
		&stubArchive{},
		v,
		makeRecorder(domain.SourceKindZCode),
		makeRecorder(domain.SourceKindAntigravityCLI),
		makeRecorder(domain.SourceKindAntigravityDesktop),
	)

	if _, err := eng.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope()}); err != nil {
		t.Fatalf("Extract AllConfigured: %v", err)
	}
	want := domain.AllSourceKinds()
	if len(callOrder) != len(want) {
		t.Fatalf("expected %v, got %v", want, callOrder)
	}
	for i := range want {
		if callOrder[i] != want[i] {
			t.Fatalf("adapter order[%d]: want %s, got %s", i, want[i], callOrder[i])
		}
	}

	// Validation errors.
	engOnlyZCode := ingestion.New(&stubArchive{}, v, makeRecorder(domain.SourceKindZCode))
	if _, err := engOnlyZCode.Extract(ctx, domain.ExtractCommand{Scope: domain.BySourceScope(domain.SourceKindAntigravityDesktop)}); err == nil {
		t.Fatalf("expected error for unregistered BySource adapter")
	}
	if _, err := engOnlyZCode.Extract(ctx, domain.ExtractCommand{Scope: domain.ExtractScope{Kind: "bogus"}}); err == nil {
		t.Fatalf("expected error for invalid scope kind")
	}
	if _, err := engOnlyZCode.Extract(ctx, domain.ExtractCommand{Scope: domain.TargetedPathScope("", "")}); err == nil {
		t.Fatalf("expected error for empty targeted path")
	}
	if _, err := engOnlyZCode.Extract(ctx, domain.ExtractCommand{Scope: domain.TargetedPathScope(domain.SourceKindAntigravityCLI, "/tmp/x")}); err == nil {
		t.Fatalf("expected error for unregistered targeted source kind")
	}
}

func TestEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("targeted path with empty source kind routes across adapters without marking missing", func(t *testing.T) {
		env := newTestEnv(t)
		tx1 := writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("One", "R1"))
		writeAGTranscript(t, env.desktopRoot, agUUID2, "transcript_full.jsonl", basicAGLines("Two", "R2"))
		zdb := newZCodeFixtureDB(t, env.zcodeDBPath)
		zdb.addSimpleSession("zc-1", "interactive", "/repo", "Z1", "hi", "yo")

		cfg := env.sourceConfig()
		rep, err := env.engine.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope(), Config: cfg})
		if err != nil || rep.Added != 3 {
			t.Fatalf("seed extract: err=%v rep=%+v", err, rep)
		}

		// Delete agUUID2 and run TargetedPathScope("", tx1) + TargetedPathScope("", zcodeDBPath).
		if err := os.RemoveAll(filepath.Join(env.desktopRoot, "brain", agUUID2)); err != nil {
			t.Fatalf("remove agUUID2: %v", err)
		}
		rep1, err := env.engine.Extract(ctx, domain.ExtractCommand{
			Scope:  domain.TargetedPathScope("", tx1),
			Config: cfg,
		})
		if err != nil || rep1.Skipped != 1 || rep1.MarkedMissing != 0 {
			t.Fatalf("targeted AG empty kind: err=%v rep=%+v", err, rep1)
		}
		rep2, err := env.engine.Extract(ctx, domain.ExtractCommand{
			Scope:  domain.TargetedPathScope("", env.zcodeDBPath),
			Config: cfg,
		})
		if err != nil || rep2.Skipped != 1 || rep2.MarkedMissing != 0 {
			t.Fatalf("targeted ZCode empty kind: err=%v rep=%+v", err, rep2)
		}

		agID2 := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID2)
		s2, err := env.store.Get(ctx, agID2)
		if err != nil || s2.SourceStatus != domain.SourceStatusOnline {
			t.Fatalf("agID2 should remain Online after TargetedPath: err=%v status=%s", err, s2.SourceStatus)
		}
	})

	t.Run("parse failure on existing online session does not mark it missing", func(t *testing.T) {
		env := newTestEnv(t)
		writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", basicAGLines("One", "R1"))
		cfg := env.sourceConfig()
		if _, err := env.engine.Extract(ctx, domain.ExtractCommand{Scope: domain.BySourceScope(domain.SourceKindAntigravityDesktop), Config: cfg}); err != nil {
			t.Fatalf("seed extract: %v", err)
		}

		// Corrupt the file on disk (source is still present, just corrupt).
		writeAGTranscript(t, env.desktopRoot, agUUID1, "transcript_full.jsonl", "{broken-json\n")
		rep, err := env.engine.Extract(ctx, domain.ExtractCommand{Scope: domain.BySourceScope(domain.SourceKindAntigravityDesktop), Config: cfg})
		if err != nil {
			t.Fatalf("extract corrupt: %v", err)
		}
		if len(rep.Failed) != 1 || rep.MarkedMissing != 0 {
			t.Fatalf("expected 1 failed and 0 marked missing, got %+v", rep)
		}
		agID1 := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(env.desktopRoot), agUUID1)
		s1, err := env.store.Get(ctx, agID1)
		if err != nil || s1.SourceStatus != domain.SourceStatusOnline {
			t.Fatalf("corrupted present source must remain Online, got err=%v status=%s", err, s1.SourceStatus)
		}
	})

	t.Run("vault error isolates single session without aborting batch", func(t *testing.T) {
		v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatalf("vault.New: %v", err)
		}
		s, err := archive.Open(filepath.Join(t.TempDir(), "archive.db"), v)
		if err != nil {
			t.Fatalf("archive.Open: %v", err)
		}
		defer s.Close()

		flakyVault := &stubVault{
			archiveFn: func(ctx context.Context, ref domain.RawAttachmentRef) (domain.SessionAttachment, error) {
				if ref.AttachmentID == "bad-att" {
					return domain.SessionAttachment{}, errors.New("disk full")
				}
				return v.Archive(ctx, ref)
			},
		}
		adapter := &stubAdapter{
			kind: domain.SourceKindZCode,
			discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
				return []domain.ScopeDiscovery{{
					SourceKind: domain.SourceKindZCode,
					ScopeKey:   "/db.sqlite",
					Status:     domain.CompleteInventory(),
					Candidates: []domain.DiscoveredCandidate{
						{Locator: domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/db.sqlite", SourcePath: "/db.sqlite"}, RawSessionID: "s-bad", Fidelity: domain.SourceFidelityFull},
						{Locator: domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/db.sqlite", SourcePath: "/db.sqlite"}, RawSessionID: "s-ok", Fidelity: domain.SourceFidelityFull},
					},
				}}, nil
			},
			parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
				d := makeValidDraft(cand.Locator, cand.RawSessionID, "/repo", domain.ContentHash("fp-"+cand.RawSessionID), domain.SourceFidelityFull)
				if cand.RawSessionID == "s-bad" {
					d.RawAttachments = []domain.RawAttachmentRef{{
						AttachmentID: "bad-att",
						NodeID:       "n1",
						Source:       domain.InlineAttachmentSource([]byte("x"), "image/png", "x.png"),
					}}
				}
				return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeDraft, Draft: &d}, nil
			},
		}

		eng := ingestion.New(s, flakyVault, adapter)
		rep, err := eng.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope()})
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if rep.Added != 1 || len(rep.Failed) != 1 {
			t.Fatalf("expected 1 added + 1 failed from vault error, got %+v", rep)
		}
	})

	t.Run("force reextract unregistered adapter, by-source fallback, unreadable parse, and canceled context", func(t *testing.T) {
		v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
		if err != nil {
			t.Fatalf("vault.New: %v", err)
		}
		sessID := domain.DeriveSessionID(domain.SourceKindZCode, "/db.sqlite", "s1")
		existing := &domain.Session{
			ID:           sessID,
			SourceKind:   domain.SourceKindZCode,
			ScopeKey:     "/db.sqlite",
			RawSessionID: "s1",
			SyncState:    domain.SyncState{Fingerprint: "old", Fidelity: domain.SourceFidelityFull},
		}

		// Unregistered adapter -> ErrSourceMissing.
		engNoAdapter := ingestion.New(&stubArchive{getSession: existing}, v)
		if _, err := engNoAdapter.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: sessID}); !errors.Is(err, domain.ErrSourceMissing) {
			t.Fatalf("expected ErrSourceMissing for unregistered adapter, got %v", err)
		}

		// TargetedPath returns empty, BySource fallback finds candidate -> Rebuilt.
		fallbackAdapter := &stubAdapter{
			kind: domain.SourceKindZCode,
			discoverFn: func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
				if scope.Kind == domain.ExtractScopeTargetedPath {
					return nil, nil
				}
				return []domain.ScopeDiscovery{{
					SourceKind: domain.SourceKindZCode,
					ScopeKey:   "/db.sqlite",
					Status:     domain.CompleteInventory(),
					Candidates: []domain.DiscoveredCandidate{{
						Locator:      domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/db.sqlite", SourcePath: "/db.sqlite"},
						RawSessionID: "s1",
						Fidelity:     domain.SourceFidelityFull,
					}},
				}}, nil
			},
			parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
				d := makeValidDraft(cand.Locator, cand.RawSessionID, "/repo", "fp-new", domain.SourceFidelityFull)
				return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeDraft, Draft: &d}, nil
			},
		}
		engFallback := ingestion.New(&stubArchive{getSession: existing}, v, fallbackAdapter)
		out, err := engFallback.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: sessID})
		if err != nil || out.Kind != domain.UpsertOutcomeRebuilt {
			t.Fatalf("expected BySource fallback rebuild, got out=%+v err=%v", out, err)
		}

		// Parse returns ErrSourceUnreadable -> maps to ErrSourceMissing.
		unreadableAdapter := &stubAdapter{
			kind:       domain.SourceKindZCode,
			discoverFn: fallbackAdapter.discoverFn,
			parseFn: func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
				return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{Path: cand.Locator.SourcePath, Reason: "vanished"}
			},
		}
		engUnreadable := ingestion.New(&stubArchive{getSession: existing}, v, unreadableAdapter)
		if _, err := engUnreadable.ForceReextract(ctx, domain.ForceReextractCommand{SessionID: sessID}); !errors.Is(err, domain.ErrSourceMissing) {
			t.Fatalf("expected ErrSourceMissing on unreadable parse, got %v", err)
		}

		// Canceled context propagates immediately.
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := engFallback.Extract(cctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope()}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Extract, got %v", err)
		}
		if _, err := engFallback.ForceReextract(cctx, domain.ForceReextractCommand{SessionID: sessID}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from ForceReextract, got %v", err)
		}
	})
}

func BenchmarkExtractIdempotentNoop(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()

	v, err := vault.New(filepath.Join(tmp, "engram", "blobs"))
	if err != nil {
		b.Fatalf("vault.New: %v", err)
	}
	s, err := archive.Open(filepath.Join(tmp, "engram", "archive.db"), v)
	if err != nil {
		b.Fatalf("archive.Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	desktopRoot := filepath.Join(tmp, "ag-desktop")
	cliRoot := filepath.Join(tmp, "ag-cli")
	zcodeDBPath := filepath.Join(tmp, "zcode", "db.sqlite")

	var desktopSummaries, cliSummaries []agSummary
	for i := 0; i < 4; i++ {
		uid := fmt.Sprintf("11111111-1111-4111-8111-0000000000%02d", i)
		writeAGTranscript(b, desktopRoot, uid, "transcript_full.jsonl", basicAGLines(fmt.Sprintf("Desktop %d", i), "Done"))
		desktopSummaries = append(desktopSummaries, agSummary{id: uid, title: fmt.Sprintf("D%d", i), workspaceURI: "file:///repo/app"})
	}
	writeAGSummaryDB(b, desktopRoot, desktopSummaries)

	for i := 0; i < 4; i++ {
		uid := fmt.Sprintf("22222222-2222-4222-8222-0000000000%02d", i)
		writeAGTranscript(b, cliRoot, uid, "transcript_full.jsonl", basicAGLines(fmt.Sprintf("CLI %d", i), "Done"))
		cliSummaries = append(cliSummaries, agSummary{id: uid, title: fmt.Sprintf("C%d", i), workspaceURI: "file:///repo/app"})
	}
	writeAGSummaryDB(b, cliRoot, cliSummaries)

	zdb := newZCodeFixtureDB(b, zcodeDBPath)
	for i := 0; i < 4; i++ {
		zdb.addSimpleSession(fmt.Sprintf("zc-%d", i), "interactive", "/repo/app", fmt.Sprintf("Z%d", i), "Prompt", "Answer")
	}

	eng := ingestion.New(s, v, antigravity.NewDesktop(), antigravity.NewCLI(), zcode.New())
	cfg := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindAntigravityDesktop: {desktopRoot},
			domain.SourceKindAntigravityCLI:     {cliRoot},
			domain.SourceKindZCode:              {zcodeDBPath},
		},
	}

	rep, err := eng.Extract(ctx, domain.ExtractCommand{Scope: domain.AllConfiguredScope(), Config: cfg})
	if err != nil || rep.Added != 12 || len(rep.Failed) != 0 {
		b.Fatalf("seed extract failed: err=%v rep=%+v", err, rep)
	}

	cmd := domain.ExtractCommand{Scope: domain.AllConfiguredScope(), Config: cfg}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := eng.Extract(ctx, cmd)
		if err != nil {
			b.Fatalf("Extract: %v", err)
		}
		if r.Skipped != 12 || r.Added != 0 || r.Updated != 0 || len(r.Failed) != 0 {
			b.Fatalf("unexpected noop report: %+v", r)
		}
	}
}

type stubAdapter struct {
	kind       domain.SourceKind
	discoverFn func(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error)
	parseFn    func(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error)
}

func (a *stubAdapter) Kind() domain.SourceKind { return a.kind }

func (a *stubAdapter) Discover(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
	if a.discoverFn == nil {
		return nil, nil
	}
	return a.discoverFn(ctx, scope, cfg)
}

func (a *stubAdapter) Parse(ctx context.Context, cand domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
	if a.parseFn == nil {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeEmptyShell}, nil
	}
	return a.parseFn(ctx, cand, prev)
}

type stubArchive struct {
	getSession     *domain.Session
	upsertErr      error
	markMissingErr error
}

func (s *stubArchive) Upsert(ctx context.Context, cmd domain.UpsertSessionCommand) (domain.UpsertOutcome, error) {
	if s.upsertErr != nil {
		return domain.UpsertOutcome{}, s.upsertErr
	}
	if cmd.Force {
		return domain.UpsertOutcome{Kind: domain.UpsertOutcomeRebuilt}, nil
	}
	return domain.UpsertOutcome{Kind: domain.UpsertOutcomeAdded}, nil
}

type stubVault struct {
	archiveFn func(ctx context.Context, ref domain.RawAttachmentRef) (domain.SessionAttachment, error)
}

func (v *stubVault) Archive(ctx context.Context, ref domain.RawAttachmentRef) (domain.SessionAttachment, error) {
	return v.archiveFn(ctx, ref)
}

func (v *stubVault) Read(ctx context.Context, hash domain.ContentHash) ([]byte, error) {
	return nil, nil
}

func (v *stubVault) PruneOrphans(ctx context.Context, activeHashes map[domain.ContentHash]struct{}) (domain.PruneOutcome, error) {
	return domain.PruneOutcome{}, nil
}

func (s *stubArchive) Get(ctx context.Context, id domain.SessionID) (*domain.Session, error) {
	if s.getSession != nil && s.getSession.ID == id {
		return s.getSession, nil
	}
	return nil, domain.ErrSessionNotFound
}

func (s *stubArchive) List(ctx context.Context, filter domain.SessionFilter) ([]domain.SessionSummary, error) {
	return nil, nil
}

func (s *stubArchive) FindChildren(ctx context.Context, parentID domain.SessionID) ([]domain.SessionSummary, error) {
	return nil, nil
}

func (s *stubArchive) MarkMissingOutside(ctx context.Context, sourceKind domain.SourceKind, scopeKey domain.ScopeKey, onlineIDs map[domain.SessionID]struct{}) (int, error) {
	if s.markMissingErr != nil {
		return 0, s.markMissingErr
	}
	return 0, nil
}

func (s *stubArchive) Delete(ctx context.Context, cmd domain.DeleteSessionCommand) (domain.DeleteSessionOutcome, error) {
	return domain.DeleteSessionOutcome{}, nil
}

func (s *stubArchive) PruneOrphans(ctx context.Context) (domain.PruneOutcome, error) {
	return domain.PruneOutcome{}, nil
}

func (s *stubArchive) GetSyncState(ctx context.Context, id domain.SessionID) (*domain.SyncState, error) {
	return nil, domain.ErrSessionNotFound
}

func makeValidDraft(loc domain.SourceLocator, rawID domain.RawSessionID, projectDir string, fp domain.ContentHash, fidelity domain.SourceFidelity) domain.ExtractedSessionDraft {
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	return domain.ExtractedSessionDraft{
		Locator:        loc,
		RawSessionID:   rawID,
		Title:          "Mock Session",
		ProjectDir:     projectDir,
		StartedAt:      now,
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
				CreatedAt:      &now,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload:        &domain.UserPayload{Input: domain.PromptInput("hello")},
			},
			{
				ID:             "n2",
				ParentID:       "n1",
				Ordinal:        0,
				CreatedAt:      &now,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload:        &domain.AssistantPayload{Blocks: []domain.AssistantBlock{domain.TextBlock("world")}},
			},
		},
		Fingerprint: fp,
		Fidelity:    fidelity,
	}
}
