package cli_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/vault"
	_ "modernc.org/sqlite"
)

const (
	e2eUUID1     = "11111111-1111-4111-8111-111111111111"
	e2eUUID2     = "22222222-2222-4222-8222-222222222222"
	e2eUUID3     = "33333333-3333-4333-8333-333333333333"
	e2eParentUID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

func writeAGTranscript(t *testing.T, root, uuid, filename, content string) string {
	t.Helper()
	dir := filepath.Join(root, "brain", uuid, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir ag logs: %v", err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write ag transcript: %v", err)
	}
	return p
}

type agSummaryRow struct {
	id           string
	title        string
	workspaceURI string
	parentID     string
	nestingDepth int
}

func createAGSummaryDB(t *testing.T, root string, rows []agSummaryRow) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir ag root: %v", err)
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
		_, err := db.Exec(
			`INSERT OR REPLACE INTO conversation_summaries (conversation_id, title, workspace_uris, parent_conversation_id, nesting_depth) VALUES (?, ?, ?, ?, ?)`,
			r.id, r.title, r.workspaceURI, r.parentID, r.nestingDepth,
		)
		if err != nil {
			t.Fatalf("insert summary row: %v", err)
		}
	}
	return dbPath
}

type zcodeFixtureDB struct {
	t    *testing.T
	path string
	db   *sql.DB
}

func newZCodeFixtureDB(t *testing.T, path string) *zcodeFixtureDB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir zcode dir: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open zcode sqlite: %v", err)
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
);`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("init zcode schema: %v", err)
	}
	return &zcodeFixtureDB{t: t, path: path, db: db}
}

type zcSession struct {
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

func (z *zcodeFixtureDB) insertSession(s zcSession) {
	z.t.Helper()
	if s.TaskType == "" {
		s.TaskType = "interactive"
	}
	if s.TimeCreated == 0 {
		s.TimeCreated = 1767600000000
	}
	if s.TimeUpdated == 0 {
		s.TimeUpdated = s.TimeCreated + 1000
	}
	_, err := z.db.Exec(
		`INSERT INTO session (id, parent_id, task_type, directory, title, version, revert, time_created, time_updated, time_archived) VALUES (?, ?, ?, ?, ?, '0.16.9', ?, ?, ?, ?)`,
		s.ID, s.ParentID, s.TaskType, s.Directory, s.Title, s.Revert, s.TimeCreated, s.TimeUpdated, s.TimeArchived,
	)
	if err != nil {
		z.t.Fatalf("insert zcode session %s: %v", s.ID, err)
	}
}

func (z *zcodeFixtureDB) insertMessage(id, sessionID string, seq *int, created int64, data map[string]any) {
	z.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		z.t.Fatalf("marshal msg: %v", err)
	}
	_, err = z.db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, created, created, string(raw), seq,
	)
	if err != nil {
		z.t.Fatalf("insert zcode msg %s: %v", id, err)
	}
}

func (z *zcodeFixtureDB) insertPart(id, messageID, sessionID string, seq *int, created int64, data map[string]any) {
	z.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		z.t.Fatalf("marshal part: %v", err)
	}
	_, err = z.db.Exec(
		`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data, sequence) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, messageID, sessionID, created, created, string(raw), seq,
	)
	if err != nil {
		z.t.Fatalf("insert zcode part %s: %v", id, err)
	}
}

func (z *zcodeFixtureDB) checkpoint() {
	z.t.Helper()
	if _, err := z.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		z.t.Fatalf("wal_checkpoint: %v", err)
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }
func i64Ptr(v int64) *int64   { return &v }

func zcUserMsg(created int64) map[string]any {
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

func zcAssistantMsg(parentID string, created, completed int64) map[string]any {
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

func mustExtractJSON(t *testing.T, home string, extraArgs ...string) domain.ExtractReport {
	t.Helper()
	args := append([]string{"extract", "--json"}, extraArgs...)
	res := runCLI(t, home, false, "", args...)
	if res.code != 0 {
		t.Fatalf("extract %v failed: code=%d stderr=%q stdout=%q", args, res.code, res.stderr, res.stdout)
	}
	var report domain.ExtractReport
	if err := json.Unmarshal([]byte(res.stdout), &report); err != nil {
		t.Fatalf("unmarshal extract report: %v (raw=%q)", err, res.stdout)
	}
	return report
}

func mustListJSON(t *testing.T, home string, extraArgs ...string) []domain.SessionSummary {
	t.Helper()
	args := append([]string{"list", "--json"}, extraArgs...)
	res := runCLI(t, home, false, "", args...)
	if res.code != 0 {
		t.Fatalf("list %v failed: code=%d stderr=%q", args, res.code, res.stderr)
	}
	var out []domain.SessionSummary
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
		t.Fatalf("unmarshal list: %v (raw=%q)", err, res.stdout)
	}
	return out
}

func mustInspectJSON(t *testing.T, home string, sessionID domain.SessionID, extraArgs ...string) domain.InspectView {
	t.Helper()
	args := append([]string{"inspect", string(sessionID), "--json"}, extraArgs...)
	res := runCLI(t, home, false, "", args...)
	if res.code != 0 {
		t.Fatalf("inspect %v failed: code=%d stderr=%q", args, res.code, res.stderr)
	}
	var view domain.InspectView
	if err := json.Unmarshal([]byte(res.stdout), &view); err != nil {
		t.Fatalf("unmarshal inspect view: %v (raw=%q)", err, res.stdout)
	}
	return view
}

type fileDigest struct {
	modTime time.Time
	sha256  string
}

func snapshotDir(t *testing.T, root string) map[string]fileDigest {
	t.Helper()
	out := make(map[string]fileDigest)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(root, p)
		out[rel] = fileDigest{modTime: info.ModTime().UTC(), sha256: hex.EncodeToString(sum[:])}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotDir %s: %v", root, err)
	}
	return out
}

func chmodTree(t *testing.T, root string, dirMode, fileMode fs.FileMode) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			if err := os.Chmod(p, fileMode); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("chmodTree files %s: %v", root, err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], dirMode); err != nil {
			t.Fatalf("chmodTree dir %s: %v", dirs[i], err)
		}
	}
}

func restoreWritableTree(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			_ = os.Chmod(p, 0o755)
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}

func basicAGLines(prompt, reply string) string {
	return strings.Join([]string{
		fmt.Sprintf(`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\n%s\n</USER_REQUEST>"}`, prompt),
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"%s","status":"DONE","input_tokens":100,"output_tokens":40,"cache_read_tokens":50}`, reply),
	}, "\n") + "\n"
}

// Covers 01-R1, 01-R2, 02-R1:
// - Read-only (0555/0444) Antigravity & ZCode sources: extract + reextract succeed with zero source mutations.
// - LocalStore schema has no raw log snapshot table/column.
// - Same raw UUID across Desktop, CLI, and a second Desktop root yields 3 isolated SessionIDs.
// - ZCode symlink target switch keeps SessionID stable without duplicate archiving.
func TestE2E_01R1_01R2_02R1_ReadOnlySameUUIDAndSymlinkStability(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()

	agDesktop1 := filepath.Join(tmp, "ag-desktop-1")
	agDesktop2 := filepath.Join(tmp, "ag-desktop-2")
	agCLI := filepath.Join(tmp, "ag-cli")
	writeAGTranscript(t, agDesktop1, e2eUUID1, "transcript_full.jsonl", basicAGLines("from desktop 1", "ok d1"))
	createAGSummaryDB(t, agDesktop1, []agSummaryRow{{id: e2eUUID1, title: "Desktop1", workspaceURI: `["file:///repo/d1"]`}})
	writeAGTranscript(t, agDesktop2, e2eUUID1, "transcript_full.jsonl", basicAGLines("from desktop 2", "ok d2"))
	createAGSummaryDB(t, agDesktop2, []agSummaryRow{{id: e2eUUID1, title: "Desktop2", workspaceURI: `["file:///repo/d2"]`}})
	writeAGTranscript(t, agCLI, e2eUUID1, "transcript_full.jsonl", basicAGLines("from cli", "ok cli"))
	createAGSummaryDB(t, agCLI, []agSummaryRow{{id: e2eUUID1, title: "CLI1", workspaceURI: `["file:///repo/cli"]`}})

	zcTargetA := filepath.Join(tmp, "zcode-disk-a")
	zcTargetB := filepath.Join(tmp, "zcode-disk-b")
	dbA := newZCodeFixtureDB(t, filepath.Join(zcTargetA, "db.sqlite"))
	dbA.insertSession(zcSession{ID: "zc-same", Directory: "/repo/zc", Title: "ZCode Disk A"})
	dbA.insertMessage("m1", "zc-same", intPtr(0), 1767600001000, zcUserMsg(1767600001000))
	dbA.insertPart("p1", "m1", "zc-same", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "hello disk A"})
	dbA.checkpoint()
	_ = dbA.db.Close()

	dbB := newZCodeFixtureDB(t, filepath.Join(zcTargetB, "db.sqlite"))
	dbB.insertSession(zcSession{ID: "zc-same", Directory: "/repo/zc", Title: "ZCode Disk B"})
	dbB.insertMessage("m1", "zc-same", intPtr(0), 1767600001000, zcUserMsg(1767600001000))
	dbB.insertPart("p1", "m1", "zc-same", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "hello disk B"})
	dbB.checkpoint()
	_ = dbB.db.Close()

	zcLink := filepath.Join(tmp, "zcode-active")
	if err := os.Symlink(zcTargetA, zcLink); err != nil {
		t.Fatalf("symlink A: %v", err)
	}

	// Snapshot read-only directories before making them 0555/0444.
	snapAG := snapshotDir(t, agDesktop1)
	snapZC := snapshotDir(t, zcTargetA)
	chmodTree(t, agDesktop1, 0o555, 0o444)
	chmodTree(t, zcTargetA, 0o555, 0o444)
	t.Cleanup(func() {
		restoreWritableTree(agDesktop1)
		restoreWritableTree(zcTargetA)
	})

	// Configure roots via CLI.
	for _, cmd := range [][]string{
		{"config", "add-root", "antigravity_desktop", agDesktop1},
		{"config", "add-root", "antigravity_desktop", agDesktop2},
		{"config", "add-root", "antigravity_cli", agCLI},
		{"config", "add-root", "zcode", filepath.Join(zcLink, "db.sqlite")},
	} {
		if r := runCLI(t, home, false, "", cmd...); r.code != 0 {
			t.Fatalf("config %v failed: %+v", cmd, r)
		}
	}

	rep := mustExtractJSON(t, home)
	if rep.Added != 4 || len(rep.Failed) != 0 {
		t.Fatalf("expected 4 added (0 failed), got %+v", rep)
	}

	// Verify 3 distinct SessionIDs for same UUID across Desktop1, Desktop2, CLI1 + 1 ZCode session.
	all := mustListJSON(t, home)
	if len(all) != 4 {
		t.Fatalf("expected 4 distinct sessions, got %d", len(all))
	}
	byTitle := map[string]domain.SessionSummary{}
	for _, s := range all {
		byTitle[s.Title] = s
	}
	d1ID := byTitle["Desktop1"].ID
	d2ID := byTitle["Desktop2"].ID
	cliID := byTitle["CLI1"].ID
	zcID := byTitle["ZCode Disk A"].ID
	if d1ID == "" || d2ID == "" || cliID == "" || zcID == "" {
		t.Fatalf("missing expected sessions: %+v", byTitle)
	}
	if d1ID == d2ID || d1ID == cliID || d2ID == cliID {
		t.Fatalf("same raw UUID across sources/scopes collided: d1=%s d2=%s cli=%s", d1ID, d2ID, cliID)
	}

	// Force re-extract on both read-only sources.
	for _, id := range []domain.SessionID{d1ID, zcID} {
		res := runCLI(t, home, false, "", "reextract", string(id), "--json")
		if res.code != 0 {
			t.Fatalf("reextract read-only %s failed: %+v", id, res)
		}
		var out domain.UpsertOutcome
		if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || out.Kind != domain.UpsertOutcomeRebuilt {
			t.Fatalf("unexpected reextract outcome: %q err=%v", res.stdout, err)
		}
	}

	// Confirm zero source modifications (mtime + SHA-256).
	if got := snapshotDir(t, agDesktop1); fmt.Sprint(got) != fmt.Sprint(snapAG) {
		t.Fatalf("read-only Antigravity dir mutated: before=%+v after=%+v", snapAG, got)
	}
	if got := snapshotDir(t, zcTargetA); fmt.Sprint(got) != fmt.Sprint(snapZC) {
		t.Fatalf("read-only ZCode dir mutated: before=%+v after=%+v", snapZC, got)
	}

	// Confirm archive.db stores no raw log snapshot table/column (R1).
	archDB, err := sql.Open("sqlite", config.ArchiveDBPath(home))
	if err != nil {
		t.Fatalf("open archive.db: %v", err)
	}
	defer archDB.Close()
	rows, err := archDB.Query(`SELECT sql FROM sqlite_master WHERE type = 'table' AND sql IS NOT NULL`)
	if err != nil {
		t.Fatalf("query archive schema: %v", err)
	}
	for rows.Next() {
		var ddl string
		_ = rows.Scan(&ddl)
		lower := strings.ToLower(ddl)
		if strings.Contains(lower, "raw_log") || strings.Contains(lower, "raw_snapshot") || strings.Contains(lower, "transcript_raw") {
			t.Fatalf("archive schema unexpectedly contains raw snapshot column: %s", ddl)
		}
	}
	_ = rows.Close()

	// Switch ZCode symlink from targetA to targetB -> same SessionID updated in-place, no duplicates!
	if err := os.Remove(zcLink); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if err := os.Symlink(zcTargetB, zcLink); err != nil {
		t.Fatalf("symlink B: %v", err)
	}
	repSwitch := mustExtractJSON(t, home, "--source", "zcode")
	if repSwitch.Added != 0 || repSwitch.Updated != 1 || repSwitch.MarkedMissing != 0 {
		t.Fatalf("expected symlink switch to update in-place without duplicates: %+v", repSwitch)
	}
	zcList := mustListJSON(t, home, "--source", "zcode")
	if len(zcList) != 1 || zcList[0].ID != zcID || zcList[0].Title != "ZCode Disk B" {
		t.Fatalf("symlink switch broke SessionID stability: %+v (want id=%s)", zcList, zcID)
	}
}

// Covers 01-R3, 02-R3, 02-R5:
// - >25KB un-truncated output, embedded NUL cleanup, incomplete trailing line ignored & completed on 2nd run.
// - Corrupt sibling isolated into report.Failed while healthy session succeeds.
// - Antigravity <USER_REQUEST> stripping, dedup, out-of-order tool pairing, double-JSON args, orphan output, CHECKPOINT.
func TestE2E_01R3_02R3_02R5_LongOutputTailNULCorruptAndAGSemantics(t *testing.T) {
	home := newIsolatedHome(t)
	root := filepath.Join(t.TempDir(), "ag-cli")
	longOut := strings.Repeat("Z", 25000)

	linesPart1 := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>\n<USER_REQUEST>\nAudit` + "\x00" + ` logs\n</USER_REQUEST>"}`,
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"<USER_REQUEST>\nAudit logs\n</USER_REQUEST>"}`,
		fmt.Sprintf(`{"type":"VIEW_FILE","source":"MODEL","step_index":2,"created_at":"2026-04-01T10:00:03Z","content":%q}`, longOut),
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:02Z","thinking":"Inspecting big file","content":"Reading now","input_tokens":1200,"output_tokens":300,"cache_read_tokens":800,"tool_calls":[{"name":"VIEW_FILE","args":{"AbsolutePath":"\"/repo/big.log\""}}]}`,
		`{"type":"GENERIC","step_index":99,"created_at":"2026-04-01T10:00:04Z","content":"orphan output"}`,
		`{"type":"CHECKPOINT","step_index":3,"created_at":"2026-04-01T10:00:05Z","content":"Checkpoint summary","input_tokens":50,"output_tokens":20}`,
	}, "\n") + "\n"
	incompleteTail := `{"type":"USER_INPUT","step_index":4,"content":"still writing...`

	txPath := writeAGTranscript(t, root, e2eUUID1, "transcript_full.jsonl", linesPart1+incompleteTail)
	// Corrupt sibling in the same root.
	writeAGTranscript(t, root, e2eUUID2, "transcript_full.jsonl", "{broken json line\n{\"type\":\"USER_INPUT\",\"content\":\"x\"}\n")

	if r := runCLI(t, home, false, "", "config", "add-root", "antigravity_cli", root); r.code != 0 {
		t.Fatalf("add-root failed: %+v", r)
	}

	// Run 1: healthy session added (incomplete tail ignored), corrupt sibling isolated into Failed.
	rep1 := mustExtractJSON(t, home, "--source", "antigravity_cli")
	if rep1.Added != 1 || len(rep1.Failed) != 1 || rep1.Failed[0].RawSessionID != e2eUUID2 {
		t.Fatalf("unexpected run 1 report: %+v", rep1)
	}

	sessions := mustListJSON(t, home, "--source", "antigravity_cli")
	if len(sessions) != 1 {
		t.Fatalf("expected 1 healthy session archived, got %d", len(sessions))
	}
	sid := sessions[0].ID

	view1 := mustInspectJSON(t, home, sid, "--view", "full", "--include-hidden")
	// Verify long output un-truncated, NUL stripped, dedup, out-of-order pairing, orphan System(Other), CHECKPOINT Compact.
	var foundLongOut, foundOrphan, foundCompact bool
	userCount := 0
	for _, it := range view1.Items {
		if it.Kind != domain.ProjectedItemOriginalNode || it.Node == nil {
			continue
		}
		switch p := it.Node.Payload.(type) {
		case *domain.UserPayload:
			userCount++
			if strings.ContainsRune(p.Input.Text, '\x00') || p.Input.Text != "Audit logs" {
				t.Fatalf("unexpected cleaned user text: %q", p.Input.Text)
			}
		case *domain.AssistantPayload:
			if p.Model != nil {
				t.Fatalf("antigravity model must be nil, got %+v", p.Model)
			}
			if p.Usage == nil || p.Usage.InputTokens != 1200 || p.Usage.CacheReadTokens != 800 {
				t.Fatalf("antigravity usage should keep input/cache separate: %+v", p.Usage)
			}
		case *domain.ToolResultPayload:
			if p.OutputText == longOut {
				foundLongOut = true
			}
		case *domain.SystemPayload:
			if p.Kind == domain.SystemEventOther && p.Content == "orphan output" {
				foundOrphan = true
			}
		case *domain.CompactPayload:
			if p.FirstKeptNodeID == it.Node.ID && p.Summary == "Checkpoint summary" {
				foundCompact = true
			}
		}
	}
	if userCount != 1 || !foundLongOut || !foundOrphan || !foundCompact {
		t.Fatalf("semantics mismatch: userCount=%d longOut=%v orphan=%v compact=%v", userCount, foundLongOut, foundOrphan, foundCompact)
	}

	// Complete the trailing line and add an assistant reply -> Run 2 updates session & advances active head.
	completedLine := `{"type":"USER_INPUT","step_index":4,"created_at":"2026-04-01T10:01:00Z","content":"Completed follow-up"}` + "\n"
	if err := os.WriteFile(txPath, []byte(linesPart1+completedLine), 0o644); err != nil {
		t.Fatalf("rewrite completed transcript: %v", err)
	}
	rep2 := mustExtractJSON(t, home, "--source", "antigravity_cli")
	if rep2.Updated != 1 || rep2.Added != 0 {
		t.Fatalf("expected updated=1 after completing tail, got %+v", rep2)
	}
	view2 := mustInspectJSON(t, home, sid, "--view", "full", "--include-hidden")
	if len(view2.Items) != len(view1.Items)+1 {
		t.Fatalf("expected 1 appended node after tail completion: before=%d after=%d", len(view1.Items), len(view2.Items))
	}
}

// Covers 01-R4, 02-R4:
// - 2nd extract idempotent -> skipped.
// - Empty shells (AG + ZCode model_change-only side chat) -> ignored.
// - ZCode time_archived valid session archived; ZCode in-place part edit without time_updated -> updated.
// - Antigravity transcript_full.jsonl removed leaving transcript.jsonl -> FidelityDowngradeBlocked, full archive preserved.
func TestE2E_01R4_02R4_IdempotencyEmptyShellsL2EditAndAntiDowngrade(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()

	agRoot := filepath.Join(tmp, "ag")
	fullPath := writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"Turn 1"}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"Full detailed response","status":"DONE"}`,
		`{"type":"USER_INPUT","step_index":2,"created_at":"2026-04-01T10:00:10Z","content":"Turn 2"}`,
		`{"type":"PLANNER_RESPONSE","step_index":3,"created_at":"2026-04-01T10:00:15Z","content":"Second detailed response","status":"DONE"}`,
	}, "\n")+"\n")
	writeAGTranscript(t, agRoot, e2eUUID2, "transcript_full.jsonl", `{"type":"SYSTEM_MESSAGE","content":"only heartbeat"}`+"\n")

	zcPath := filepath.Join(tmp, "zcode", "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)
	zc.insertSession(zcSession{ID: "zc-live", Directory: "/repo/a", Title: "Live", TimeUpdated: 1767600005000})
	zc.insertMessage("m1", "zc-live", intPtr(0), 1767600001000, zcUserMsg(1767600001000))
	zc.insertPart("p1", "m1", "zc-live", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "original prompt"})

	zc.insertSession(zcSession{ID: "zc-archived", Directory: "/repo/a", Title: "Archived Valid", TimeArchived: i64Ptr(1767600009000)})
	zc.insertMessage("ma1", "zc-archived", intPtr(0), 1767600001000, zcUserMsg(1767600001000))
	zc.insertPart("pa1", "ma1", "zc-archived", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "archived still valid"})

	zc.insertSession(zcSession{ID: "zc-empty-side", TaskType: "selection_side_chat", Directory: "/repo/a", Title: "Empty Side"})
	zc.insertMessage("me1", "zc-empty-side", intPtr(0), 1767600001000, map[string]any{
		"role": "assistant",
		"time": map[string]any{"created": 1767600001000},
		"semantics": map[string]any{
			"kind":                 "timeline_event",
			"uiVisibility":         "visible",
			"providerVisibility":   "hidden",
			"transcriptVisibility": "visible",
		},
	})
	zc.insertPart("pe1", "me1", "zc-empty-side", intPtr(0), 1767600001000, map[string]any{"type": "timeline", "timelineType": "model_change"})

	runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", agRoot)
	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)

	// Run 1: 3 valid sessions added (ag full + zc-live + zc-archived), 2 empty shells ignored.
	rep1 := mustExtractJSON(t, home)
	if rep1.Added != 3 || rep1.Ignored != 2 || len(rep1.Failed) != 0 {
		t.Fatalf("run 1 unexpected: %+v", rep1)
	}

	// Run 2 (no changes): all 3 skipped, 2 empty shells still ignored.
	rep2 := mustExtractJSON(t, home)
	if rep2.Added != 0 || rep2.Updated != 0 || rep2.Skipped != 3 || rep2.Ignored != 2 {
		t.Fatalf("run 2 not idempotent: %+v", rep2)
	}

	// In-place ZCode part mutation WITHOUT changing session.time_updated or message count!
	if _, err := zc.db.Exec(`UPDATE part SET data = '{"type":"text","text":"mutated in place"}' WHERE id = 'p1'`); err != nil {
		t.Fatalf("in-place update: %v", err)
	}
	rep3 := mustExtractJSON(t, home, "--source", "zcode")
	if rep3.Updated != 1 || rep3.Skipped != 1 {
		t.Fatalf("L2 fingerprint did not detect in-place edit: %+v", rep3)
	}
	zcLiveID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(config.NormalizePath(zcPath)), "zc-live")
	vLive := mustInspectJSON(t, home, zcLiveID)
	if vLive.Items[0].Node.Payload.(*domain.UserPayload).Input.Text != "mutated in place" {
		t.Fatalf("in-place mutation not persisted")
	}

	// Remove transcript_full.jsonl leaving only truncated transcript.jsonl -> anti-downgrade guard!
	if err := os.Remove(fullPath); err != nil {
		t.Fatalf("remove full transcript: %v", err)
	}
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript.jsonl", basicAGLines("Truncated only", "short"))

	rep4 := mustExtractJSON(t, home, "--source", "antigravity_desktop")
	if len(rep4.Failed) != 1 || !strings.Contains(rep4.Failed[0].Reason, "fidelity downgrade blocked") {
		t.Fatalf("expected FidelityDowngradeBlocked in extract failed list, got %+v", rep4)
	}

	agID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(config.NormalizePath(agRoot)), e2eUUID1)
	reex := runCLI(t, home, false, "", "reextract", string(agID))
	if reex.code == 0 || !strings.Contains(reex.stderr, "fidelity downgrade blocked") {
		t.Fatalf("reextract should block fidelity downgrade: %+v", reex)
	}

	// Original 4-node Full archive must remain intact.
	vAG := mustInspectJSON(t, home, agID)
	if len(vAG.Items) != 4 {
		t.Fatalf("full archive was altered on blocked downgrade: got %d items, want 4", len(vAG.Items))
	}
}

// Covers 01-R5, 02-R2:
// - Locked Antigravity conversation_summaries.db -> InventoryIncomplete, no false Missing, cached metadata survives upgrade.
// - Corrupt ZCode DB / missing part table -> InventoryIncomplete, existing ZCode sessions stay Online.
// - TargetedPath does not mark other sessions Missing; full scan marks vanished source Missing;
//   reextract on Missing returns SourceMissing without altering archive; source restoration returns Online.
func TestE2E_01R5_02R2_MissingReconciliationTargetedPathAndFailClosedLocks(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()
	ctx := context.Background()

	agRoot := filepath.Join(tmp, "ag")
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript.jsonl", basicAGLines("Session 1", "Reply 1"))
	tx2 := writeAGTranscript(t, agRoot, e2eUUID2, "transcript_full.jsonl", basicAGLines("Session 2", "Reply 2"))
	sumDBPath := createAGSummaryDB(t, agRoot, []agSummaryRow{
		{id: e2eUUID1, title: "Preserved Title", workspaceURI: `["file:///repo/keep"]`},
		{id: e2eUUID2, title: "Sibling Session", workspaceURI: `["file:///repo/sib"]`},
	})

	zcPath := filepath.Join(tmp, "zcode", "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)
	zc.insertSession(zcSession{ID: "zc-1", Directory: "/repo/zc", Title: "ZCode Healthy"})
	zc.insertMessage("m1", "zc-1", intPtr(0), 1767600001000, zcUserMsg(1767600001000))
	zc.insertPart("p1", "m1", "zc-1", intPtr(0), 1767600001000, map[string]any{"type": "text", "text": "still online"})
	zc.checkpoint()

	runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", agRoot)
	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)

	rep1 := mustExtractJSON(t, home)
	if rep1.Added != 3 || len(rep1.Failed) != 0 {
		t.Fatalf("initial extract unexpected: %+v", rep1)
	}

	ag1ID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(config.NormalizePath(agRoot)), e2eUUID1)
	ag2ID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, domain.ScopeKey(config.NormalizePath(agRoot)), e2eUUID2)
	zc1ID := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(config.NormalizePath(zcPath)), "zc-1")

	// 02-R2: Exclusively lock conversation_summaries.db while upgrading e2eUUID1 to transcript_full.jsonl.
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", basicAGLines("Session 1 Upgraded", "Full Reply 1"))
	locker, err := sql.Open("sqlite", sumDBPath)
	if err != nil {
		t.Fatalf("open summary locker: %v", err)
	}
	conn, err := locker.Conn(ctx)
	if err != nil {
		t.Fatalf("summary locker conn: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("begin exclusive: %v", err)
	}

	repLocked := mustExtractJSON(t, home, "--source", "antigravity_desktop")
	_, _ = conn.ExecContext(ctx, "ROLLBACK")
	_ = conn.Close()
	_ = locker.Close()

	if repLocked.MarkedMissing != 0 || repLocked.Updated != 1 || len(repLocked.Failed) == 0 {
		t.Fatalf("locked summary DB should upgrade via cached meta and skip MarkMissing: %+v", repLocked)
	}
	v1 := mustInspectJSON(t, home, ag1ID)
	if v1.Session.Title != "Preserved Title" || v1.Session.ProjectDir != "/repo/keep" || v1.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("cached metadata lost during locked summary DB: %+v", v1.Session)
	}

	// 02-R2: Drop ZCode 'part' table -> InventoryIncomplete prevents marking zc-1 Missing!
	if _, err := zc.db.Exec(`DROP TABLE part`); err != nil {
		t.Fatalf("drop part table: %v", err)
	}
	zc.checkpoint()
	repBadZC := mustExtractJSON(t, home, "--source", "zcode")
	if repBadZC.MarkedMissing != 0 || len(repBadZC.Failed) == 0 {
		t.Fatalf("missing part table should fail-closed without marking missing: %+v", repBadZC)
	}
	if vZC := mustInspectJSON(t, home, zc1ID); vZC.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("zc-1 falsely marked missing on corrupt/incomplete DB: %s", vZC.Session.SourceStatus)
	}

	// Also test corrupted bytes in ZCode DB -> still fail-closed Online!
	_ = zc.db.Close()
	if err := os.WriteFile(zcPath, []byte("not-a-sqlite-database"), 0o644); err != nil {
		t.Fatalf("corrupt zcode db: %v", err)
	}
	repCorruptZC := mustExtractJSON(t, home, "--source", "zcode")
	if repCorruptZC.MarkedMissing != 0 || len(repCorruptZC.Failed) == 0 {
		t.Fatalf("corrupt zcode db should fail-closed: %+v", repCorruptZC)
	}
	if vZC := mustInspectJSON(t, home, zc1ID); vZC.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("zc-1 falsely marked missing on corrupted file: %s", vZC.Session.SourceStatus)
	}

	// 01-R5: Remove ag1 source dir on disk.
	ag1Dir := filepath.Join(agRoot, "brain", e2eUUID1)
	if err := os.RemoveAll(ag1Dir); err != nil {
		t.Fatalf("remove ag1 dir: %v", err)
	}

	// TargetedPath scan on ag2 must NOT mark ag1 Missing!
	repTargeted := mustExtractJSON(t, home, "--source", "antigravity_desktop", "--path", tx2)
	if repTargeted.MarkedMissing != 0 {
		t.Fatalf("targeted path must not mark other sessions missing: %+v", repTargeted)
	}
	if v := mustInspectJSON(t, home, ag1ID); v.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("ag1 should remain Online after targeted extract of ag2")
	}

	// Full source scan marks ag1 Missing while retaining full archived content.
	repFull := mustExtractJSON(t, home, "--source", "antigravity_desktop")
	if repFull.MarkedMissing != 1 {
		t.Fatalf("expected ag1 marked missing=1, got %+v", repFull)
	}
	missingList := mustListJSON(t, home, "--source-missing")
	if len(missingList) != 1 || missingList[0].ID != ag1ID || missingList[0].SourceStatus != domain.SourceStatusMissing {
		t.Fatalf("expected ag1 in --source-missing list, got %+v", missingList)
	}
	if v := mustInspectJSON(t, home, ag1ID); len(v.Items) != 2 {
		t.Fatalf("archived items lost after source missing: %d", len(v.Items))
	}

	// ForceReextract on Missing source returns SourceMissing and leaves archive intact.
	resReex := runCLI(t, home, false, "", "reextract", string(ag1ID))
	if resReex.code == 0 || !strings.Contains(resReex.stderr, "source missing") {
		t.Fatalf("expected source missing error on reextract: %+v", resReex)
	}

	// Restore ag1 source -> full scan restores Missing -> Online!
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", basicAGLines("Session 1 Upgraded", "Full Reply 1"))
	repRestore := mustExtractJSON(t, home, "--source", "antigravity_desktop")
	if repRestore.Updated != 1 || repRestore.MarkedMissing != 0 {
		t.Fatalf("expected restored session updated=1, got %+v", repRestore)
	}
	if v := mustInspectJSON(t, home, ag1ID); v.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected ag1 restored to Online, got %s", v.Session.SourceStatus)
	}
	if v := mustInspectJSON(t, home, ag2ID); v.Session.SourceStatus != domain.SourceStatusOnline {
		t.Fatalf("expected ag2 Online, got %s", v.Session.SourceStatus)
	}
}

// Covers 01-R6, 02-R6:
// - Tree invariants rejected with ErrTreeInvariantViolation (cycle, dangling parent, non-ancestor compact, missing attachment ref).
// - ZCode NULL-sequence ordering, self-referencing root parentID==id, and orthogonal semantics triples round-tripped via CLI.
func TestE2E_01R6_02R6_TreeInvariantsAndZCodeSemantics(t *testing.T) {
	home := newIsolatedHome(t)
	ctx := context.Background()

	// 01-R6: Direct archive invariant checks.
	v, err := vault.New(config.BlobsDir(home))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	store, err := archive.Open(config.ArchiveDBPath(home), v)
	if err != nil {
		t.Fatalf("archive.Open: %v", err)
	}
	baseDraft := func(rawID string, root, head domain.NodeID, nodes []domain.Node) domain.UpsertSessionCommand {
		return domain.UpsertSessionCommand{
			SessionDraft: domain.SessionDraft{
				Draft: domain.ExtractedSessionDraft{
					Locator:        domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/s", SourcePath: "/s"},
					RawSessionID:   domain.RawSessionID(rawID),
					StartedAt:      time.Now().UTC(),
					TerminalStatus: domain.TerminalStatusCompleted,
					Identity:       domain.PrimaryIdentity(),
					Origin:         domain.DirectOrigin(),
					Mode:           domain.SessionModeStandard,
					RootNodeID:     root,
					ActiveHeadID:   head,
					Fingerprint:    "fp",
					Fidelity:       domain.SourceFidelityFull,
					Nodes:          nodes,
				},
			},
		}
	}

	invalidCases := []struct {
		name string
		cmd  domain.UpsertSessionCommand
	}{
		{
			name: "cycle",
			cmd: baseDraft("bad-cycle", "n1", "n2", []domain.Node{
				{ID: "n1", ParentID: "n2", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("a")}},
				{ID: "n2", ParentID: "n1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("b")}},
			}),
		},
		{
			name: "dangling_parent",
			cmd: baseDraft("bad-parent", "n1", "n2", []domain.Node{
				{ID: "n1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("a")}},
				{ID: "n2", ParentID: "ghost", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("b")}},
			}),
		},
		{
			name: "non_ancestor_compact",
			cmd: baseDraft("bad-compact", "n1", "n3", []domain.Node{
				{ID: "n1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("a")}},
				{ID: "n2", ParentID: "n1", Ordinal: 0, Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("side")}},
				{ID: "n3", ParentID: "n1", Ordinal: 1, Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.CompactPayload{Summary: "s", FirstKeptNodeID: "n2"}},
			}),
		},
		{
			name: "missing_attachment_ref",
			cmd: baseDraft("bad-att", "n1", "n1", []domain.Node{
				{ID: "n1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("a"), AttachmentIDs: []domain.AttachmentID{"missing-att"}}},
			}),
		},
	}
	for _, tc := range invalidCases {
		if _, err := store.Upsert(ctx, tc.cmd); !errors.Is(err, domain.ErrTreeInvariantViolation) {
			t.Fatalf("case %s: expected ErrTreeInvariantViolation, got %v", tc.name, err)
		}
	}
	_ = store.Close()

	// 02-R6: ZCode fixture with self-ref root, NULL-seq ordering, and orthogonal semantics.
	zcPath := filepath.Join(t.TempDir(), "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)
	zc.insertSession(zcSession{ID: "s-sem", Directory: "/repo/sem", Title: "Orthogonal Semantics"})

	// m0: timeline_event with parentID == "m0" (Visible + !InModelContext).
	zc.insertMessage("m0", "s-sem", intPtr(0), 1000, map[string]any{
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
	zc.insertPart("p0", "m0", "s-sem", intPtr(0), 1000, map[string]any{
		"type":               "timeline",
		"timelineType":       "model_change",
		"fromModelSelection": map[string]any{"modelId": "GLM-4.7"},
		"toModelSelection":   map[string]any{"modelId": "GLM-5.3"},
	})

	// m1: system_reminder (Hidden + InModelContext).
	zc.insertMessage("m1", "s-sem", intPtr(1), 1100, map[string]any{
		"role": "user",
		"time": map[string]any{"created": 1100},
		"semantics": map[string]any{
			"kind":                 "system_reminder",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	zc.insertPart("p1", "m1", "s-sem", intPtr(0), 1100, map[string]any{"type": "text", "text": "hidden reminder"})

	// m2: unknown control-plane fork_notice -> fail-closed (Hidden + !InModelContext).
	zc.insertMessage("m2", "s-sem", intPtr(2), 1200, map[string]any{
		"role": "user",
		"time": map[string]any{"created": 1200},
		"semantics": map[string]any{
			"kind":                 "fork_notice",
			"uiVisibility":         "hidden",
			"providerVisibility":   "visible",
			"transcriptVisibility": "hidden",
		},
	})
	zc.insertPart("p2", "m2", "s-sem", intPtr(0), 1200, map[string]any{"type": "text", "text": "control plane"})

	// m3: NULL-seq user prompt with pz inserted before pa (tie-broken by id ASC).
	zc.insertMessage("m3", "s-sem", nil, 1300, zcUserMsg(1300))
	zc.insertPart("pz", "m3", "s-sem", nil, 1300, map[string]any{"type": "text", "text": "second"})
	zc.insertPart("pa", "m3", "s-sem", nil, 1300, map[string]any{"type": "text", "text": "first"})

	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)
	rep := mustExtractJSON(t, home, "--source", "zcode")
	if rep.Added != 1 || len(rep.Failed) != 0 {
		t.Fatalf("extract semantics failed: %+v", rep)
	}

	sid := domain.DeriveSessionID(domain.SourceKindZCode, domain.ScopeKey(config.NormalizePath(zcPath)), "s-sem")
	fullDefault := mustInspectJSON(t, home, sid, "--view", "full")
	if len(fullDefault.Items) != 2 || fullDefault.Items[0].NodeID != "m0" || fullDefault.Items[1].NodeID != "m3" {
		t.Fatalf("full view (without hidden) should show m0 & m3 only, got %+v", fullDefault.Items)
	}
	if fullDefault.Items[1].Node.Payload.(*domain.UserPayload).Input.Text != "first\nsecond" {
		t.Fatalf("NULL-seq part ordering mismatch: %q", fullDefault.Items[1].Node.Payload.(*domain.UserPayload).Input.Text)
	}

	fullAll := mustInspectJSON(t, home, sid, "--view", "full", "--include-hidden")
	if len(fullAll.Items) != 4 {
		t.Fatalf("full --include-hidden expected 4 nodes, got %d", len(fullAll.Items))
	}

	modelView := mustInspectJSON(t, home, sid, "--view", "model")
	// Model view includes m1 (Hidden+inCtx) and m3, excludes m0 (Visible+!inCtx) and m2 (Hidden+!inCtx).
	if len(modelView.Items) != 2 || modelView.Items[0].NodeID != "m1" || modelView.Items[1].NodeID != "m3" {
		t.Fatalf("model view mismatch: got %+v", modelView.Items)
	}
}

// Covers 01-R7, 02-R7, 02-R9:
// - ZCode new revert across compaction + dual compaction parts + preservedSegment -> branch points, dual views, side-branch --head.
// - ZCode legacy revert does not resurrect compacted history.
// - ZCode model shape authority + normalized inputTokens (input - cache.read, floored at 0).
// - Multi-compaction + ContextEdit (omit/replace) retains original & billing in full view, edits/omits in model view.
func TestE2E_01R7_02R7_02R9_BranchingCompactionDualViewsAndUsage(t *testing.T) {
	home := newIsolatedHome(t)
	zcPath := filepath.Join(t.TempDir(), "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)

	// 1) New-format revert across compaction with normalized usage on both branches.
	revertNew := `{"keptMessageIDs":["m1","m2","m3"],"targetMessageID":"m4","branchCutAfterMessageID":"m8"}`
	zc.insertSession(zcSession{ID: "s-branch", Directory: "/repo", Title: "Rewind Across Compact", Revert: strPtr(revertNew)})

	addUser := func(sid, id string, seq int, text string) {
		zc.insertMessage(id, sid, intPtr(seq), int64(1000+seq*100), zcUserMsg(int64(1000+seq*100)))
		zc.insertPart("p-"+id, id, sid, intPtr(0), int64(1000+seq*100), map[string]any{"type": "text", "text": text})
	}
	addAssistant := func(sid, id string, seq int, text string, extra map[string]any) {
		m := zcAssistantMsg("", int64(1000+seq*100), int64(1050+seq*100))
		for k, v := range extra {
			m[k] = v
		}
		zc.insertMessage(id, sid, intPtr(seq), int64(1000+seq*100), m)
		zc.insertPart("p-"+id, id, sid, intPtr(0), int64(1000+seq*100), map[string]any{"type": "text", "text": text})
	}

	addUser("s-branch", "m1", 0, "turn 1")
	addAssistant("s-branch", "m2", 1, "reply 1", map[string]any{
		"providerId": "acct:new", "modelId": "GLM-5.3", "providerID": "acct:old", "modelID": "GLM-4.7", "variant": "low",
		"tokens": map[string]any{"input": 35098, "output": 52, "reasoning": 17, "cache": map[string]any{"read": 34944, "write": 100}},
	})
	addUser("s-branch", "m3", 2, "turn 2")
	// Old branch: m4 (with invalid fresh model + underflow cache.read), m5 (UI sep), m6 (real compact), m7, m8
	addAssistant("s-branch", "m4", 3, "old reply 2", map[string]any{
		"providerId": "acct:new", "modelId": "", "providerID": "acct:old", "modelID": "GLM-4.7",
		"tokens": map[string]any{"input": 100, "output": 20, "cache": map[string]any{"read": 150, "write": 0}},
	})
	zc.insertMessage("m5", "s-branch", intPtr(4), 1400, map[string]any{
		"role": "assistant", "time": map[string]any{"created": 1400},
		"semantics": map[string]any{"kind": "timeline_event", "uiVisibility": "visible", "providerVisibility": "hidden", "transcriptVisibility": "visible"},
	})
	zc.insertPart("p-m5", "m5", "s-branch", intPtr(0), 1400, map[string]any{"type": "compaction", "timelineStatus": "completed", "timelineDisplay": "separator"})

	zc.insertMessage("m6", "s-branch", intPtr(5), 1500, map[string]any{
		"role": "user", "time": map[string]any{"created": 1500},
		"summary":   map[string]any{"body": "Old branch compact summary"},
		"semantics": map[string]any{"kind": "compact_summary", "uiVisibility": "hidden", "providerVisibility": "visible", "transcriptVisibility": "hidden"},
	})
	zc.insertPart("p-m6", "m6", "s-branch", intPtr(0), 1500, map[string]any{
		"type":            "compaction",
		"compactBoundary": map[string]any{"boundaryId": "cb1", "preservedSegment": map[string]any{"headMessageId": "m2", "tailMessageId": "m4"}},
	})
	addUser("s-branch", "m7", 6, "old post-compact")
	addAssistant("s-branch", "m8", 7, "old leaf", map[string]any{
		"tokens": map[string]any{"input": 500, "output": 80, "cache": map[string]any{"read": 400, "write": 0}},
	})
	// New active branch off m3: m9 -> m10
	addUser("s-branch", "m9", 8, "new branch user")
	addAssistant("s-branch", "m10", 9, "new branch leaf", map[string]any{
		"tokens": map[string]any{"input": 250, "output": 30, "cache": map[string]any{"read": 50, "write": 0}},
	})

	// 2) Legacy revert before compaction must NOT resurrect compacted history.
	revertLegacy := `{"keptMessageIDs":["lm1"],"targetMessageID":"lm2","createdMessageID":"lm5"}`
	zc.insertSession(zcSession{ID: "s-legacy", Directory: "/repo", Title: "Legacy Rewind", Revert: strPtr(revertLegacy)})
	addUser("s-legacy", "lm1", 0, "pre-compact u")
	addAssistant("s-legacy", "lm2", 1, "pre-compact a", nil)
	zc.insertMessage("lm3", "s-legacy", intPtr(2), 1200, map[string]any{
		"role": "user", "time": map[string]any{"created": 1200},
		"summary":   map[string]any{"body": "Legacy compact summary"},
		"semantics": map[string]any{"kind": "compact_summary", "uiVisibility": "hidden", "providerVisibility": "visible", "transcriptVisibility": "hidden"},
	})
	zc.insertPart("p-lm3", "lm3", "s-legacy", intPtr(0), 1200, map[string]any{"type": "compaction", "compactBoundary": map[string]any{"boundaryId": "cb-leg"}})
	addUser("s-legacy", "lm4", 3, "post-compact u")
	addAssistant("s-legacy", "lm5", 4, "post-compact a", nil)

	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)
	rep := mustExtractJSON(t, home, "--source", "zcode")
	if rep.Added != 2 || len(rep.Failed) != 0 {
		t.Fatalf("extract branch fixtures failed: %+v", rep)
	}

	scopeKey := domain.ScopeKey(config.NormalizePath(zcPath))
	branchID := domain.DeriveSessionID(domain.SourceKindZCode, scopeKey, "s-branch")
	legacyID := domain.DeriveSessionID(domain.SourceKindZCode, scopeKey, "s-legacy")

	// Inspect active branch (m1 -> m2 -> m3 -> m9 -> m10).
	vActive := mustInspectJSON(t, home, branchID, "--view", "full")
	if len(vActive.BranchPoints) != 1 || vActive.BranchPoints[0].ForkNodeID != "m3" {
		t.Fatalf("unexpected branch points: %+v", vActive.BranchPoints)
	}
	if vActive.Session.CompactionCount != 1 {
		t.Fatalf("expected 1 real compaction (UI separator excluded), got %d", vActive.Session.CompactionCount)
	}
	// Check 02-R9 model authority on m2: dual-written fresh takes over without legacy variant borrow.
	m2Model := vActive.Items[1].Node.Payload.(*domain.AssistantPayload).Model
	if m2Model == nil || m2Model.Provider != "acct:new" || m2Model.ModelID != "GLM-5.3" || m2Model.Variant != "" {
		t.Fatalf("m2 model authority mismatch: %+v", m2Model)
	}
	// Usage ActiveBranch: m2 (in=154, out=52, cr=34944, cw=100, r=17) + m10 (in=200, out=30, cr=50) = in:354 out:82 cr:34994 cw:100 r:17.
	if vActive.Usage.ActiveBranch.InputTokens != 354 || vActive.Usage.ActiveBranch.OutputTokens != 82 || vActive.Usage.ActiveBranch.CacheReadTokens != 34994 {
		t.Fatalf("ActiveBranch usage mismatch: %+v", vActive.Usage.ActiveBranch)
	}
	// Usage FullTree adds old branch m4 (in=0 floor, out=20, cr=150) + m8 (in=100, out=80, cr=400) => in:454 out:182 cr:35544.
	if vActive.Usage.FullTree.InputTokens != 454 || vActive.Usage.FullTree.OutputTokens != 182 || vActive.Usage.FullTree.CacheReadTokens != 35544 {
		t.Fatalf("FullTree usage mismatch: %+v", vActive.Usage.FullTree)
	}

	// Inspect old side branch (--head m8) in model view: compaction summary m6 (firstKept=m2) + m2, m3, m4, m7, m8 (m1 truncated, m5 !inCtx excluded)!
	vOldModel := mustInspectJSON(t, home, branchID, "--view", "model", "--head", "m8")
	if len(vOldModel.Items) != 6 || vOldModel.Items[0].Kind != domain.ProjectedItemCompactionSummary || vOldModel.Items[0].FirstKeptNodeID != "m2" {
		t.Fatalf("old branch model view mismatch: %+v", vOldModel.Items)
	}
	// Verify m4 invalid fresh model returned nil (no legacy fallback).
	if m4Payload := vOldModel.Items[3].Node.Payload.(*domain.AssistantPayload); m4Payload.Model != nil {
		t.Fatalf("m4 invalid fresh model should be nil, got %+v", m4Payload.Model)
	}

	// Inspect legacy revert in model view: must start at lm3 compaction summary, NOT resurrect lm1/lm2!
	vLegacyModel := mustInspectJSON(t, home, legacyID, "--view", "model")
	if len(vLegacyModel.Items) != 3 || vLegacyModel.Items[0].Kind != domain.ProjectedItemCompactionSummary || vLegacyModel.Items[0].NodeID != "lm3" {
		t.Fatalf("legacy revert resurrected pre-compact history: %+v", vLegacyModel.Items)
	}

	// 01-R7: Multi-compaction + ContextEdit (omit) retains original text & billing in full view while omitting in model view.
	ctx := context.Background()
	v, _ := vault.New(config.BlobsDir(home))
	store, _ := archive.Open(config.ArchiveDBPath(home), v)
	editDraft := domain.ExtractedSessionDraft{
		Locator:        domain.SourceLocator{SourceKind: domain.SourceKindZCode, ScopeKey: "/edit", SourcePath: "/edit"},
		RawSessionID:   "raw-multi-compact-edit",
		Title:          "Multi Compact Edit",
		StartedAt:      time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		TerminalStatus: domain.TerminalStatusCompleted,
		Identity:       domain.PrimaryIdentity(),
		Origin:         domain.DirectOrigin(),
		Mode:           domain.SessionModeStandard,
		RootNodeID:     "e1",
		ActiveHeadID:   "e7",
		Fingerprint:    "fp-edit",
		Fidelity:       domain.SourceFidelityFull,
		Nodes: []domain.Node{
			{ID: "e1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("early prompt")}},
			{ID: "e2", ParentID: "e1", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.CompactPayload{Summary: "compact 1", FirstKeptNodeID: "e2", Usage: &domain.TokenUsage{InputTokens: 10, OutputTokens: 5}}},
			{ID: "e3", ParentID: "e2", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("kept prompt")}},
			{ID: "e4", ParentID: "e3", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.CompactPayload{Summary: "compact 2", FirstKeptNodeID: "e3", Usage: &domain.TokenUsage{InputTokens: 20, OutputTokens: 10}}},
			{ID: "e5", ParentID: "e4", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.AssistantPayload{Blocks: []domain.AssistantBlock{domain.TextBlock("will be omitted from model")}, Usage: &domain.TokenUsage{InputTokens: 77, OutputTokens: 33}}},
			{ID: "e6", ParentID: "e5", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.ContextEditPayload{TargetNodeID: "e5", Operation: domain.OmitEdit()}},
			{ID: "e7", ParentID: "e6", Visibility: domain.VisibilityVisible, InModelContext: true, Payload: &domain.UserPayload{Input: domain.PromptInput("final prompt")}},
		},
	}
	editOut, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: domain.SessionDraft{Draft: editDraft}})
	if err != nil {
		t.Fatalf("upsert multi-compact edit: %v", err)
	}
	_ = store.Close()

	vEditFull := mustInspectJSON(t, home, editOut.SessionID, "--view", "full")
	if len(vEditFull.Items) != 7 || vEditFull.Session.CompactionCount != 2 {
		t.Fatalf("full view should retain all 7 nodes & 2 compactions: items=%d comp=%d", len(vEditFull.Items), vEditFull.Session.CompactionCount)
	}
	// Billing of omitted node e5 (77/33) + e2 (10/5) + e4 (20/10) = 107/48 MUST be preserved!
	if vEditFull.Usage.ActiveBranch.InputTokens != 107 || vEditFull.Usage.ActiveBranch.OutputTokens != 48 {
		t.Fatalf("omitted node billing not preserved: %+v", vEditFull.Usage.ActiveBranch)
	}
	vEditModel := mustInspectJSON(t, home, editOut.SessionID, "--view", "model")
	// Model view: [e4 CompactionSummary, e3 kept prompt, e7 final prompt] (e1, e2 truncated; e5 omitted by e6).
	if len(vEditModel.Items) != 3 || vEditModel.Items[0].NodeID != "e4" || vEditModel.Items[1].NodeID != "e3" || vEditModel.Items[2].NodeID != "e7" {
		t.Fatalf("multi-compact + omit model view mismatch: %+v", vEditModel.Items)
	}
}

// Covers 01-R8, 02-R10:
// - ZCode inline PNG + local PNG + missing PNG + README.md text reference (zero blob, zero warning).
// - Antigravity unknown step.media -> MissingOnSource + warning, non-blocking.
// - Delete source local PNG -> offline attachment read via CLI still returns exact PNG bytes.
// - Fork shares same PNG blob: deleting parent preserves Fork's blob; deleting Fork + prune --immediate reclaims orphan.
func TestE2E_01R8_02R10_AttachmentsOfflineTextRefsSharedForkAndPrune(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()

	sharedPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'S', 'H', 'A', 'R', 'E', 'D'}
	inlinePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'I', 'N', 'L', 'I', 'N', 'E'}
	localPNGPath := filepath.Join(tmp, "diagram.png")
	if err := os.WriteFile(localPNGPath, sharedPNG, 0o644); err != nil {
		t.Fatalf("write diagram.png: %v", err)
	}
	missingPNGPath := filepath.Join(tmp, "deleted-before-extract.png")

	zcPath := filepath.Join(tmp, "zcode", "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)
	zc.insertSession(zcSession{ID: "s-att-parent", Directory: "/repo", Title: "Parent Attachments"})
	zc.insertMessage("u1", "s-att-parent", intPtr(0), 1000, zcUserMsg(1000))
	zc.insertPart("p0", "u1", "s-att-parent", intPtr(0), 1000, map[string]any{"type": "text", "text": "Review attachments"})
	zc.insertPart("p1", "u1", "s-att-parent", intPtr(1), 1000, map[string]any{
		"type": "file", "mime": "text/plain", "filename": "README.md",
		"source": map[string]any{"type": "file", "path": "/repo/README.md"},
	})
	zc.insertPart("p2", "u1", "s-att-parent", intPtr(2), 1000, map[string]any{
		"type": "file", "mime": "image/png", "filename": "diagram.png",
		"source": map[string]any{"type": "file", "path": localPNGPath},
	})
	zc.insertPart("p3", "u1", "s-att-parent", intPtr(3), 1000, map[string]any{
		"type": "file", "mime": "image/png", "filename": "inline.png",
		"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(inlinePNG),
	})
	zc.insertPart("p4", "u1", "s-att-parent", intPtr(4), 1000, map[string]any{
		"type": "file", "mime": "image/png", "filename": "gone.png",
		"url": missingPNGPath,
	})

	// Fork session sharing the exact same diagram.png bytes.
	zc.insertSession(zcSession{ID: "s-att-fork", ParentID: strPtr("s-att-parent"), TaskType: "fork", Directory: "/repo", Title: "Fork Shared Attachment"})
	zc.insertMessage("fu1", "s-att-fork", intPtr(0), 1100, zcUserMsg(1100))
	zc.insertPart("fp0", "fu1", "s-att-fork", intPtr(0), 1100, map[string]any{"type": "text", "text": "Forked with same diagram"})
	zc.insertPart("fp1", "fu1", "s-att-fork", intPtr(1), 1100, map[string]any{
		"type": "file", "mime": "image/png", "filename": "diagram.png",
		"source": map[string]any{"type": "file", "path": localPNGPath},
	})

	// Antigravity session with unknown step.media payload -> MissingOnSource + warning, non-blocking.
	agRoot := filepath.Join(tmp, "ag")
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0,"created_at":"2026-04-01T10:00:00Z","content":"Look at opaque media","media":[{"opaque_id":"abc-123"}]}`,
		`{"type":"PLANNER_RESPONSE","step_index":1,"created_at":"2026-04-01T10:00:05Z","content":"Noted","status":"DONE"}`,
	}, "\n")+"\n")

	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)
	runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", agRoot)

	rep := mustExtractJSON(t, home)
	if rep.Added != 3 || len(rep.Failed) != 0 {
		t.Fatalf("expected 3 added 0 failed, got %+v", rep)
	}
	// Exactly 2 missing-attachment warnings (missingPNGPath + AG opaque media; README.md produces ZERO warnings).
	if len(rep.Warnings) != 2 {
		t.Fatalf("expected 2 warnings (missing PNG + AG opaque media), got %+v", rep.Warnings)
	}

	zcScope := domain.ScopeKey(config.NormalizePath(zcPath))
	parentID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "s-att-parent")
	forkID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "s-att-fork")

	// Delete source diagram.png on disk and verify offline read via CLI!
	if err := os.Remove(localPNGPath); err != nil {
		t.Fatalf("remove source png: %v", err)
	}

	vParent := mustInspectJSON(t, home, parentID)
	up := vParent.Items[0].Node.Payload.(*domain.UserPayload)
	if len(up.ReferencedFiles) != 1 || up.ReferencedFiles[0].Filename != "README.md" {
		t.Fatalf("README.md should be in ReferencedFiles only, got %+v", up.ReferencedFiles)
	}
	if len(vParent.Attachments) != 3 {
		t.Fatalf("expected 3 attachments (diagram, inline, missing; NOT README.md), got %+v", vParent.Attachments)
	}

	var diagramAttID domain.AttachmentID
	for _, att := range vParent.Attachments {
		if att.OriginalName == "diagram.png" {
			diagramAttID = att.AttachmentID
		}
	}
	if diagramAttID == "" {
		t.Fatalf("diagram.png attachment not found")
	}
	resOffline := runCLI(t, home, false, "", "inspect", string(parentID), "--attachment", string(diagramAttID))
	if resOffline.code != 0 || resOffline.stdout != string(sharedPNG) {
		t.Fatalf("offline read after deleting source failed: code=%d got=%q", resOffline.code, resOffline.stdout)
	}

	// Delete parent with --immediate: inline.png (unique to parent) is reclaimed, shared diagram.png survives for Fork!
	delParent := runCLI(t, home, false, "", "delete", string(parentID), "--immediate", "--json")
	if delParent.code != 0 {
		t.Fatalf("delete parent failed: %+v", delParent)
	}
	var delParentOut domain.DeleteSessionOutcome
	if err := json.Unmarshal([]byte(delParent.stdout), &delParentOut); err != nil {
		t.Fatalf("unmarshal delete parent: %v", err)
	}
	if delParentOut.ReclaimedBlobCount != 1 {
		t.Fatalf("expected only parent-unique inline blob reclaimed (1), got %d", delParentOut.ReclaimedBlobCount)
	}

	// Fork's shared diagram.png must STILL be readable offline!
	vFork := mustInspectJSON(t, home, forkID)
	if len(vFork.Attachments) != 1 {
		t.Fatalf("fork attachments unexpected: %+v", vFork.Attachments)
	}
	resForkAtt := runCLI(t, home, false, "", "inspect", string(forkID), "--attachment", string(vFork.Attachments[0].AttachmentID))
	if resForkAtt.code != 0 || resForkAtt.stdout != string(sharedPNG) {
		t.Fatalf("shared attachment did not survive parent deletion: code=%d got=%q", resForkAtt.code, resForkAtt.stdout)
	}

	// Delete Fork with --no-prune, then run `engram prune --immediate` to reclaim the last shared blob!
	if r := runCLI(t, home, false, "", "delete", string(forkID), "--no-prune"); r.code != 0 {
		t.Fatalf("delete fork --no-prune failed: %+v", r)
	}
	resPrune := runCLI(t, home, false, "", "prune", "--immediate", "--json")
	if resPrune.code != 0 {
		t.Fatalf("prune --immediate failed: %+v", resPrune)
	}
	var pruneOut domain.PruneOutcome
	if err := json.Unmarshal([]byte(resPrune.stdout), &pruneOut); err != nil {
		t.Fatalf("unmarshal prune: %v", err)
	}
	if pruneOut.ReclaimedBlobCount != 1 || pruneOut.ReclaimedBytes != int64(len(sharedPNG)) {
		t.Fatalf("expected 1 reclaimed shared blob (%d bytes), got %+v", len(sharedPNG), pruneOut)
	}
}

// Covers 01-R9, 02-R8:
// - Subagent imported before parent (ParentMissing) -> auto-Linked after parent arrives, usage rolled up.
// - selection_side_chat -> mode=side_chat, Primary+Direct, excluded from parent children & rollup, filterable via --mode side_chat.
// - Fork replays independently after parent deleted.
// - Parent delete with children: non-interactive blocked, interactive abort/detach/cascade, and flags --detach-children/--cascade-children.
func TestE2E_01R9_02R8_SubagentOrphanLinkDeletePoliciesSideChatAndFork(t *testing.T) {
	home := newIsolatedHome(t)
	tmp := t.TempDir()

	// 1) Antigravity subagent imported BEFORE parent.
	agRoot := filepath.Join(tmp, "ag")
	writeAGTranscript(t, agRoot, e2eUUID1, "transcript_full.jsonl", basicAGLines("Subagent task", "Subagent done"))
	createAGSummaryDB(t, agRoot, []agSummaryRow{
		{id: e2eUUID1, title: "AG Child", workspaceURI: `["file:///repo/ag"]`, parentID: e2eParentUID, nestingDepth: 1},
		{id: e2eParentUID, title: "AG Parent", workspaceURI: `["file:///repo/ag"]`},
	})

	runCLI(t, home, false, "", "config", "add-root", "antigravity_desktop", agRoot)
	if rep := mustExtractJSON(t, home, "--source", "antigravity_desktop"); rep.Added != 1 {
		t.Fatalf("expected 1 AG child added, got %+v", rep)
	}

	agScope := domain.ScopeKey(config.NormalizePath(agRoot))
	agChildID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, agScope, e2eUUID1)
	agParentID := domain.DeriveSessionID(domain.SourceKindAntigravityDesktop, agScope, e2eParentUID)

	vChildOrphan := mustInspectJSON(t, home, agChildID)
	if vChildOrphan.ParentStatus.Kind != domain.ParentLinkMissing || vChildOrphan.ParentStatus.ExpectedParentID != agParentID {
		t.Fatalf("expected ParentMissing before parent arrives, got %+v", vChildOrphan.ParentStatus)
	}

	// Now parent arrives -> next extract adds parent, child auto-links without rewriting child!
	writeAGTranscript(t, agRoot, e2eParentUID, "transcript_full.jsonl", basicAGLines("Parent task", "Parent done"))
	if rep := mustExtractJSON(t, home, "--source", "antigravity_desktop"); rep.Added != 1 || rep.Skipped != 1 {
		t.Fatalf("expected parent added=1 child skipped=1, got %+v", rep)
	}
	vChildLinked := mustInspectJSON(t, home, agChildID)
	if vChildLinked.ParentStatus.Kind != domain.ParentLinkLinked || vChildLinked.ParentStatus.ParentID != agParentID {
		t.Fatalf("expected child auto-linked, got %+v", vChildLinked.ParentStatus)
	}
	vParentAG := mustInspectJSON(t, home, agParentID)
	if len(vParentAG.ChildSubagents) != 1 || vParentAG.Usage.SubagentsRollup.InputTokens != 100 {
		t.Fatalf("parent should see child subagent and rollup usage: children=%d rollup=%+v", len(vParentAG.ChildSubagents), vParentAG.Usage.SubagentsRollup)
	}

	// 2) ZCode parent + subagent_child + fork + selection_side_chat.
	zcPath := filepath.Join(tmp, "zcode", "db.sqlite")
	zc := newZCodeFixtureDB(t, zcPath)
	zc.insertSession(zcSession{ID: "zp", Directory: "/repo/z", Title: "ZCode Parent"})
	zc.insertSession(zcSession{ID: "zsub", ParentID: strPtr("zp"), TaskType: "subagent_child", Directory: "/repo/z", Title: "ZCode Sub"})
	zc.insertSession(zcSession{ID: "zfork", ParentID: strPtr("zp"), TaskType: "fork", Directory: "/repo/z", Title: "ZCode Fork"})
	zc.insertSession(zcSession{ID: "zside", ParentID: strPtr("zp"), TaskType: "selection_side_chat", Directory: "/repo/z", Title: "ZCode Side"})

	for _, s := range []struct {
		id     string
		inTok  int
		outTok int
	}{
		{"zp", 100, 50},
		{"zsub", 200, 80},
		{"zfork", 100, 50},
		{"zside", 500, 90},
	} {
		zc.insertMessage("u-"+s.id, s.id, intPtr(0), 1000, zcUserMsg(1000))
		zc.insertPart("pu-"+s.id, "u-"+s.id, s.id, intPtr(0), 1000, map[string]any{"type": "text", "text": "prompt " + s.id})
		a := zcAssistantMsg("u-"+s.id, 1100, 1200)
		a["tokens"] = map[string]any{"input": s.inTok, "output": s.outTok, "cache": map[string]any{"read": 0, "write": 0}}
		zc.insertMessage("a-"+s.id, s.id, intPtr(1), 1100, a)
		zc.insertPart("pa-"+s.id, "a-"+s.id, s.id, intPtr(0), 1100, map[string]any{"type": "text", "text": "reply " + s.id})
	}

	runCLI(t, home, false, "", "config", "add-root", "zcode", zcPath)
	if rep := mustExtractJSON(t, home, "--source", "zcode"); rep.Added != 4 {
		t.Fatalf("expected 4 zcode sessions added, got %+v", rep)
	}

	zcScope := domain.ScopeKey(config.NormalizePath(zcPath))
	zpID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "zp")
	zsubID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "zsub")
	zforkID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "zfork")
	zsideID := domain.DeriveSessionID(domain.SourceKindZCode, zcScope, "zside")

	// Verify side_chat filter & non-pollution of parent child list/usage.
	sideList := mustListJSON(t, home, "--mode", "side_chat")
	if len(sideList) != 1 || sideList[0].ID != zsideID || sideList[0].Mode != domain.SessionModeSideChat {
		t.Fatalf("side_chat filter mismatch: %+v", sideList)
	}
	vZP := mustInspectJSON(t, home, zpID)
	if len(vZP.ChildSubagents) != 1 || vZP.ChildSubagents[0].ID != zsubID {
		t.Fatalf("parent should have ONLY subagent_child (not fork or side_chat): %+v", vZP.ChildSubagents)
	}
	if vZP.Usage.SubagentsRollup.InputTokens != 200 || vZP.Usage.SubagentsRollup.OutputTokens != 80 {
		t.Fatalf("side_chat or fork polluted parent subagentsRollup: %+v", vZP.Usage.SubagentsRollup)
	}

	// Non-interactive delete of parent with child subagent MUST fail with actionable flags.
	resBlocked := runCLI(t, home, false, "", "delete", string(zpID))
	if resBlocked.code == 0 || !strings.Contains(resBlocked.stderr, "--detach-children") || !strings.Contains(resBlocked.stderr, "--cascade-children") {
		t.Fatalf("non-interactive delete with children should fail with actionable choices: %+v", resBlocked)
	}

	// Interactive abort ("a") -> exit 1, nothing deleted.
	resAbort := runCLI(t, home, true, "a\n", "delete", string(zpID))
	if resAbort.code == 0 || !strings.Contains(resAbort.stderr, "Aborted.") {
		t.Fatalf("interactive abort failed: %+v", resAbort)
	}
	_ = mustInspectJSON(t, home, zpID)

	// Interactive detach ("d") -> deletes parent, child becomes ParentMissing, Fork still replays completely!
	resIntDetach := runCLI(t, home, true, "d\n", "delete", string(zpID))
	if resIntDetach.code != 0 || !strings.Contains(resIntDetach.stdout, "Detached children (1):") {
		t.Fatalf("interactive detach failed: %+v", resIntDetach)
	}
	if vSub := mustInspectJSON(t, home, zsubID); vSub.ParentStatus.Kind != domain.ParentLinkMissing {
		t.Fatalf("detached child should be ParentMissing, got %+v", vSub.ParentStatus)
	}
	if vFork := mustInspectJSON(t, home, zforkID); len(vFork.Items) != 2 {
		t.Fatalf("fork session failed independent replay after parent deleted: %+v", vFork.Items)
	}

	// Re-extract parent, test flag --detach-children --json.
	if rep := mustExtractJSON(t, home, "--source", "zcode"); rep.Added != 1 {
		t.Fatalf("re-extract parent expected added=1, got %+v", rep)
	}
	resFlagDetach := runCLI(t, home, false, "", "delete", string(zpID), "--detach-children", "--json")
	if resFlagDetach.code != 0 {
		t.Fatalf("--detach-children failed: %+v", resFlagDetach)
	}
	var detachOut domain.DeleteSessionOutcome
	if err := json.Unmarshal([]byte(resFlagDetach.stdout), &detachOut); err != nil {
		t.Fatalf("unmarshal detach outcome: %v", err)
	}
	if len(detachOut.DeletedSessionIDs) != 1 || len(detachOut.DetachedChildIDs) != 1 || detachOut.DetachedChildIDs[0] != zsubID {
		t.Fatalf("unexpected detach outcome: %+v", detachOut)
	}

	// Re-extract parent, test interactive cascade ("c").
	if rep := mustExtractJSON(t, home, "--source", "zcode"); rep.Added != 1 {
		t.Fatalf("re-extract parent expected added=1, got %+v", rep)
	}
	resIntCascade := runCLI(t, home, true, "c\n", "delete", string(zpID))
	if resIntCascade.code != 0 || !strings.Contains(resIntCascade.stdout, "Deleted sessions (2):") {
		t.Fatalf("interactive cascade failed: %+v", resIntCascade)
	}
	if r := runCLI(t, home, false, "", "inspect", string(zsubID)); r.code == 0 {
		t.Fatalf("expected child deleted after interactive cascade")
	}

	// Re-extract both, test flag --cascade-children --json.
	if rep := mustExtractJSON(t, home, "--source", "zcode"); rep.Added != 2 {
		t.Fatalf("re-extract parent+child expected added=2, got %+v", rep)
	}
	resFlagCascade := runCLI(t, home, false, "", "delete", string(zpID), "--cascade-children", "--json")
	if resFlagCascade.code != 0 {
		t.Fatalf("--cascade-children failed: %+v", resFlagCascade)
	}
	var cascadeOut domain.DeleteSessionOutcome
	if err := json.Unmarshal([]byte(resFlagCascade.stdout), &cascadeOut); err != nil {
		t.Fatalf("unmarshal cascade outcome: %v", err)
	}
	if len(cascadeOut.DeletedSessionIDs) != 2 {
		t.Fatalf("expected 2 deleted sessions in cascade outcome, got %+v", cascadeOut)
	}
}
