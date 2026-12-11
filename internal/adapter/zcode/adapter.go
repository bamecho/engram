package zcode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

const (
	messageOrderSQL = "sequence IS NULL, sequence, time_created, rowid"
	partOrderSQL    = "sequence IS NULL, sequence, time_created, id"
)

var _ domain.SourceAdapter = (*Adapter)(nil)

type Adapter struct{}

func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Kind() domain.SourceKind {
	return domain.SourceKindZCode
}

type sessionRow struct {
	ID           string
	ParentID     sql.NullString
	TaskType     sql.NullString
	Directory    sql.NullString
	Title        sql.NullString
	Version      sql.NullString
	Revert       sql.NullString
	TimeCreated  sql.NullInt64
	TimeUpdated  sql.NullInt64
	TimeArchived sql.NullInt64
}

type messageRow struct {
	ID          string
	SessionID   string
	TimeCreated sql.NullInt64
	TimeUpdated sql.NullInt64
	Sequence    sql.NullInt64
	Data        sql.NullString
}

type partRow struct {
	ID          string
	MessageID   string
	SessionID   string
	TimeCreated sql.NullInt64
	TimeUpdated sql.NullInt64
	Sequence    sql.NullInt64
	Data        sql.NullString
}

type zcodeCursor struct {
	TimeUpdatedMs int64              `json:"time_updated_ms"`
	MessageCount  int                `json:"message_count"`
	ContentHash   domain.ContentHash `json:"content_hash"`
}

func (a *Adapter) Discover(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	targets, err := resolveDiscoverTargets(scope, cfg)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}

	results := make([]domain.ScopeDiscovery, 0, len(targets))
	for _, dbPath := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		results = append(results, discoverDatabase(ctx, dbPath, cfg))
	}
	return results, nil
}

func resolveDiscoverTargets(scope domain.ExtractScope, cfg domain.SourceConfig) ([]string, error) {
	var rawPaths []string
	strictTarget := false

	switch scope.Kind {
	case domain.ExtractScopeAllConfigured:
		rawPaths = config.ResolveRoots(cfg, domain.SourceKindZCode)
	case domain.ExtractScopeBySource:
		if scope.SourceKind != domain.SourceKindZCode {
			return nil, nil
		}
		rawPaths = config.ResolveRoots(cfg, domain.SourceKindZCode)
	case domain.ExtractScopeTargetedPath:
		if scope.SourceKind != "" && scope.SourceKind != domain.SourceKindZCode {
			return nil, nil
		}
		if strings.TrimSpace(scope.Path) == "" {
			return nil, nil
		}
		rawPaths = []string{scope.Path}
		strictTarget = scope.SourceKind == domain.SourceKindZCode
	default:
		return nil, nil
	}

	seen := make(map[string]struct{}, len(rawPaths))
	targets := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		dbPath, matched := resolveDBPath(raw, strictTarget || scope.Kind != domain.ExtractScopeTargetedPath)
		if !matched || dbPath == "" {
			continue
		}
		if _, dup := seen[dbPath]; dup {
			continue
		}
		seen[dbPath] = struct{}{}
		targets = append(targets, dbPath)
	}
	return targets, nil
}

// resolveDBPath keeps the configured/symlink path without EvalSymlinks (R1).
func resolveDBPath(raw string, alwaysMatch bool) (string, bool) {
	norm := config.NormalizePath(raw)
	if norm == "" {
		return "", false
	}

	info, err := os.Stat(norm)
	if err == nil && info.IsDir() {
		nested := filepath.Join(norm, "db", "db.sqlite")
		if _, nerr := os.Stat(nested); nerr == nil || !errors.Is(nerr, os.ErrNotExist) {
			return nested, true
		}
		direct := filepath.Join(norm, "db.sqlite")
		if _, derr := os.Stat(direct); derr == nil || !errors.Is(derr, os.ErrNotExist) {
			return direct, true
		}
		if !alwaysMatch {
			return "", false
		}
		return nested, true
	}

	if !alwaysMatch {
		ext := strings.ToLower(filepath.Ext(norm))
		if ext != ".sqlite" && ext != ".sqlite3" && ext != ".db" {
			return "", false
		}
	}
	return norm, true
}

func discoverDatabase(ctx context.Context, dbPath string, cfg domain.SourceConfig) domain.ScopeDiscovery {
	scopeKey := domain.ScopeKey(config.NormalizePath(dbPath))
	disc := domain.ScopeDiscovery{
		SourceKind: domain.SourceKindZCode,
		ScopeKey:   scopeKey,
		Status:     domain.CompleteInventory(),
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return disc
		}
		reason := fmt.Sprintf("stat database: %v", err)
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}
	if info.IsDir() {
		reason := "configured zcode database path is a directory"
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}

	db, err := openReadOnlyDB(ctx, dbPath)
	if err != nil {
		reason := fmt.Sprintf("open read-only database: %v", err)
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}
	defer db.Close()

	if err := verifyCoreTables(ctx, db); err != nil {
		reason := err.Error()
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		reason := fmt.Sprintf("begin read-only transaction: %v", err)
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}
	defer tx.Rollback()

	sessions, err := queryAllSessions(ctx, tx)
	if err != nil {
		reason := fmt.Sprintf("query sessions: %v", err)
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}

	msgCounts, err := queryMessageCounts(ctx, tx)
	if err != nil {
		reason := fmt.Sprintf("query message counts: %v", err)
		disc.Status = domain.IncompleteInventory(reason)
		disc.FailedItems = []domain.FailedItem{{SourcePath: dbPath, Reason: reason}}
		return disc
	}

	filtered := make([]sessionRow, 0, len(sessions))
	for _, s := range sessions {
		if s.ID == "" {
			continue
		}
		if s.Directory.Valid && config.IsProjectExcluded(cfg, s.Directory.String) {
			continue
		}
		filtered = append(filtered, s)
	}

	sortSessionsParentFirst(filtered)

	candidates := make([]domain.DiscoveredCandidate, 0, len(filtered))
	for _, s := range filtered {
		count := msgCounts[s.ID]
		candidates = append(candidates, domain.DiscoveredCandidate{
			Locator: domain.SourceLocator{
				SourceKind: domain.SourceKindZCode,
				ScopeKey:   scopeKey,
				SourcePath: dbPath,
			},
			RawSessionID:     domain.RawSessionID(s.ID),
			QuickFingerprint: computeQuickFingerprint(s.ID, s.TimeUpdated.Int64, count),
			Fidelity:         domain.SourceFidelityFull,
		})
	}
	disc.Candidates = candidates
	return disc
}

func (a *Adapter) Parse(ctx context.Context, candidate domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return domain.SourceParseOutcome{}, err
	}

	dbPath := candidate.Locator.SourcePath
	rawID := string(candidate.RawSessionID)
	if strings.TrimSpace(dbPath) == "" || strings.TrimSpace(rawID) == "" {
		return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
			Path:   dbPath,
			Reason: "candidate requires source_path and raw_session_id",
		}
	}

	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
				Path:   dbPath,
				Reason: "database file not found",
				Err:    domain.ErrSourceMissing,
			}
		}
		return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
			Path:   dbPath,
			Reason: fmt.Sprintf("stat database: %v", err),
			Err:    err,
		}
	}

	db, err := openReadOnlyDB(ctx, dbPath)
	if err != nil {
		return domain.SourceParseOutcome{}, classifySQLiteOpenError(dbPath, err)
	}
	defer db.Close()

	if err := verifyCoreTables(ctx, db); err != nil {
		return domain.SourceParseOutcome{}, classifySQLiteError(dbPath, err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.SourceParseOutcome{}, classifySQLiteError(dbPath, err)
	}
	defer tx.Rollback()

	sess, err := querySession(ctx, tx, rawID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
				Path:   dbPath,
				Reason: fmt.Sprintf("session %q not found", rawID),
				Err:    domain.ErrSourceMissing,
			}
		}
		return domain.SourceParseOutcome{}, classifySQLiteError(dbPath, err)
	}

	messages, err := queryMessages(ctx, tx, rawID)
	if err != nil {
		return domain.SourceParseOutcome{}, classifySQLiteError(dbPath, err)
	}

	parts, err := queryParts(ctx, tx, rawID)
	if err != nil {
		return domain.SourceParseOutcome{}, classifySQLiteError(dbPath, err)
	}

	contentHash := computeContentHash(sess, messages, parts)
	if prev != nil && prev.Fingerprint == contentHash {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeUnchanged}, nil
	}

	cursorBytes, err := json.Marshal(zcodeCursor{
		TimeUpdatedMs: sess.TimeUpdated.Int64,
		MessageCount:  len(messages),
		ContentHash:   contentHash,
	})
	if err != nil {
		return domain.SourceParseOutcome{}, fmt.Errorf("encode zcode cursor: %w", err)
	}

	scopeKey := candidate.Locator.ScopeKey
	if scopeKey == "" {
		scopeKey = domain.ScopeKey(config.NormalizePath(dbPath))
	}

	draft, substantive := buildSessionDraft(
		domain.SourceLocator{
			SourceKind: domain.SourceKindZCode,
			ScopeKey:   scopeKey,
			SourcePath: dbPath,
		},
		sess,
		messages,
		parts,
		contentHash,
		domain.OpaqueCursor(cursorBytes),
	)
	if !substantive {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeEmptyShell}, nil
	}

	return domain.SourceParseOutcome{
		Kind:  domain.SourceParseOutcomeDraft,
		Draft: &draft,
	}, nil
}

func sqliteReadOnlyDSN(dbPath string, immutable bool) string {
	slashPath := filepath.ToSlash(dbPath)
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	dsn := "file:" + r.Replace(slashPath) + "?mode=ro&_pragma=busy_timeout(500)&_pragma=query_only(1)"
	if immutable {
		dsn += "&immutable=1"
	}
	return dsn
}

func openReadOnlyDB(ctx context.Context, dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		// A checkpointed WAL database inside a read-only (0555) directory fails
		// with SQLITE_READONLY_CANTINIT because SQLite cannot create -shm;
		// fall back to immutable=1 only when no non-empty -wal sidecar exists.
		if canFallbackImmutable(dbPath, err) {
			immDB, immErr := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath, true))
			if immErr != nil {
				return nil, err
			}
			immDB.SetMaxOpenConns(1)
			if pingErr := immDB.PingContext(ctx); pingErr == nil {
				return immDB, nil
			}
			_ = immDB.Close()
		}
		return nil, err
	}
	return db, nil
}

func canFallbackImmutable(dbPath string, openErr error) bool {
	if openErr == nil {
		return false
	}
	msg := strings.ToLower(openErr.Error())
	if !strings.Contains(msg, "readonly database") && !strings.Contains(msg, "1544") {
		return false
	}
	walInfo, err := os.Stat(dbPath + "-wal")
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return walInfo.Size() == 0
}

func verifyCoreTables(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('session', 'message', 'part')")
	if err != nil {
		return fmt.Errorf("inspect sqlite_master: %w", err)
	}
	defer rows.Close()

	found := make(map[string]bool, 3)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("scan table name: %w", err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate sqlite_master: %w", err)
	}

	var missing []string
	for _, req := range []string{"session", "message", "part"} {
		if !found[req] {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required zcode tables: %s", strings.Join(missing, ", "))
	}
	return nil
}

func queryAllSessions(ctx context.Context, tx *sql.Tx) ([]sessionRow, error) {
	const q = `SELECT id, parent_id, task_type, directory, title, version, revert, time_created, time_updated, time_archived FROM session`
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []sessionRow
	for rows.Next() {
		var s sessionRow
		if err := rows.Scan(
			&s.ID, &s.ParentID, &s.TaskType, &s.Directory, &s.Title,
			&s.Version, &s.Revert, &s.TimeCreated, &s.TimeUpdated, &s.TimeArchived,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func querySession(ctx context.Context, tx *sql.Tx, rawID string) (sessionRow, error) {
	const q = `SELECT id, parent_id, task_type, directory, title, version, revert, time_created, time_updated, time_archived FROM session WHERE id = ?`
	var s sessionRow
	err := tx.QueryRowContext(ctx, q, rawID).Scan(
		&s.ID, &s.ParentID, &s.TaskType, &s.Directory, &s.Title,
		&s.Version, &s.Revert, &s.TimeCreated, &s.TimeUpdated, &s.TimeArchived,
	)
	return s, err
}

func queryMessageCounts(ctx context.Context, tx *sql.Tx) (map[string]int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id, COUNT(*) FROM message GROUP BY session_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var sid string
		var cnt int
		if err := rows.Scan(&sid, &cnt); err != nil {
			return nil, err
		}
		counts[sid] = cnt
	}
	return counts, rows.Err()
}

func queryMessages(ctx context.Context, tx *sql.Tx, sessionID string) ([]messageRow, error) {
	q := `SELECT id, session_id, time_created, time_updated, sequence, data FROM message WHERE session_id = ? ORDER BY ` + messageOrderSQL
	rows, err := tx.QueryContext(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []messageRow
	for rows.Next() {
		var m messageRow
		if err := rows.Scan(&m.ID, &m.SessionID, &m.TimeCreated, &m.TimeUpdated, &m.Sequence, &m.Data); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func queryParts(ctx context.Context, tx *sql.Tx, sessionID string) ([]partRow, error) {
	q := `SELECT id, message_id, session_id, time_created, time_updated, sequence, data FROM part WHERE session_id = ? ORDER BY ` + partOrderSQL
	rows, err := tx.QueryContext(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []partRow
	for rows.Next() {
		var p partRow
		if err := rows.Scan(&p.ID, &p.MessageID, &p.SessionID, &p.TimeCreated, &p.TimeUpdated, &p.Sequence, &p.Data); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func sortSessionsParentFirst(sessions []sessionRow) {
	byID := make(map[string]sessionRow, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}

	depths := make(map[string]int, len(sessions))
	var depthOf func(id string, visiting map[string]bool) int
	depthOf = func(id string, visiting map[string]bool) int {
		if d, ok := depths[id]; ok {
			return d
		}
		s, ok := byID[id]
		if !ok || !s.ParentID.Valid || s.ParentID.String == "" || s.ParentID.String == id {
			depths[id] = 0
			return 0
		}
		if _, exists := byID[s.ParentID.String]; !exists || visiting[s.ParentID.String] {
			depths[id] = 0
			return 0
		}
		visiting[id] = true
		d := depthOf(s.ParentID.String, visiting) + 1
		delete(visiting, id)
		depths[id] = d
		return d
	}

	for _, s := range sessions {
		depthOf(s.ID, make(map[string]bool))
	}

	sort.Slice(sessions, func(i, j int) bool {
		di, dj := depths[sessions[i].ID], depths[sessions[j].ID]
		if di != dj {
			return di < dj
		}
		return sessions[i].ID < sessions[j].ID
	})
}

func computeQuickFingerprint(sessionID string, timeUpdated int64, msgCount int) domain.ContentHash {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "zcode:l1:v1:%s:%d:%d", sessionID, timeUpdated, msgCount)
	return domain.ContentHash(hex.EncodeToString(h.Sum(nil)))
}

func computeContentHash(s sessionRow, messages []messageRow, parts []partRow) domain.ContentHash {
	h := sha256.New()
	writeNullStr := func(v sql.NullString) {
		if !v.Valid {
			_, _ = h.Write([]byte{0})
			return
		}
		_, _ = fmt.Fprintf(h, "\x01%d:", len(v.String))
		_, _ = h.Write([]byte(v.String))
	}
	writeNullInt := func(v sql.NullInt64) {
		if !v.Valid {
			_, _ = h.Write([]byte{0})
			return
		}
		_, _ = fmt.Fprintf(h, "\x01%d;", v.Int64)
	}
	writeStr := func(v string) {
		_, _ = fmt.Fprintf(h, "%d:", len(v))
		_, _ = h.Write([]byte(v))
	}

	_, _ = h.Write([]byte("zcode:l2:v1\n"))
	writeStr(s.ID)
	writeNullStr(s.ParentID)
	writeNullStr(s.TaskType)
	writeNullStr(s.Directory)
	writeNullStr(s.Title)
	writeNullStr(s.Version)
	writeNullStr(s.Revert)
	writeNullInt(s.TimeCreated)
	writeNullInt(s.TimeUpdated)
	writeNullInt(s.TimeArchived)

	for _, m := range messages {
		_, _ = h.Write([]byte("\nm:"))
		writeStr(m.ID)
		writeNullInt(m.Sequence)
		writeNullInt(m.TimeCreated)
		writeNullInt(m.TimeUpdated)
		writeNullStr(m.Data)
	}
	for _, p := range parts {
		_, _ = h.Write([]byte("\np:"))
		writeStr(p.ID)
		writeStr(p.MessageID)
		writeNullInt(p.Sequence)
		writeNullInt(p.TimeCreated)
		writeNullInt(p.TimeUpdated)
		writeNullStr(p.Data)
	}
	return domain.ContentHash(hex.EncodeToString(h.Sum(nil)))
}

func classifySQLiteOpenError(dbPath string, err error) error {
	if isCorruptionError(err) {
		return &domain.SourceCorruptedError{Path: dbPath, Reason: err.Error(), Err: err}
	}
	return &domain.SourceUnreadableError{Path: dbPath, Reason: err.Error(), Err: err}
}

func classifySQLiteError(dbPath string, err error) error {
	if isCorruptionError(err) {
		return &domain.SourceCorruptedError{Path: dbPath, Reason: err.Error(), Err: err}
	}
	return &domain.SourceUnreadableError{Path: dbPath, Reason: err.Error(), Err: err}
}

func isCorruptionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "missing required zcode tables") ||
		strings.Contains(msg, "no such table")
}
