package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	summaryDBFile      = "conversation_summaries.db"
	summaryBusyTimeout = 500
)

type CachedSummaryMeta struct {
	Title       string              `json:"title,omitempty"`
	ProjectDir  string              `json:"project_dir,omitempty"`
	ParentRawID domain.RawSessionID `json:"parent_raw_id,omitempty"`
	IsSubagent  bool                `json:"is_subagent,omitempty"`
}

type Cursor struct {
	TranscriptKind domain.SourceFidelity `json:"transcript_kind"`
	CachedMeta     CachedSummaryMeta     `json:"cached_meta"`
}

func encodeCursor(fidelity domain.SourceFidelity, meta CachedSummaryMeta) domain.OpaqueCursor {
	raw, err := json.Marshal(Cursor{
		TranscriptKind: fidelity,
		CachedMeta:     meta,
	})
	if err != nil {
		return ""
	}
	return domain.OpaqueCursor(raw)
}

func decodeCursorMeta(prev *domain.SyncState) (CachedSummaryMeta, bool) {
	if prev == nil || prev.Cursor == "" {
		return CachedSummaryMeta{}, false
	}
	var c Cursor
	if err := json.Unmarshal([]byte(prev.Cursor), &c); err != nil {
		return CachedSummaryMeta{}, false
	}
	return c.CachedMeta, true
}

func readOnlySQLiteDSN(dbPath string) string {
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(dbPath),
	}
	return fmt.Sprintf("%s?mode=ro&_pragma=busy_timeout(%d)", u.String(), summaryBusyTimeout)
}

var summaryColumnOrder = []string{
	"conversation_id",
	"title",
	"workspace_uris",
	"parent_conversation_id",
	"nesting_depth",
}

func openSummaryDB(ctx context.Context, rootDir string) (*sql.DB, map[string]bool, bool, error) {
	dbPath := filepath.Join(rootDir, summaryDBFile)
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil
		}
		return nil, nil, true, err
	}

	db, err := sql.Open("sqlite", readOnlySQLiteDSN(dbPath))
	if err != nil {
		return nil, nil, true, err
	}
	db.SetMaxOpenConns(1)

	present, err := probeSummaryColumns(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, nil, true, err
	}
	return db, present, true, nil
}

func probeSummaryColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info(conversation_summaries)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	present := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   sql.NullString
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return present, nil
}

func selectedSummaryColumns(present map[string]bool) []string {
	var cols []string
	for _, col := range summaryColumnOrder {
		if present[col] {
			cols = append(cols, col)
		}
	}
	return cols
}

func readAllSummaries(ctx context.Context, rootDir string) (map[domain.RawSessionID]CachedSummaryMeta, error) {
	out := make(map[domain.RawSessionID]CachedSummaryMeta)
	db, present, exists, err := openSummaryDB(ctx, rootDir)
	if err != nil {
		return nil, err
	}
	if !exists {
		return out, nil
	}
	defer db.Close()

	if !present["conversation_id"] {
		return out, nil
	}
	cols := selectedSummaryColumns(present)
	query := "SELECT " + strings.Join(cols, ", ") + " FROM conversation_summaries"
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		rawID, meta, ok, err := scanSummaryRow(rows, cols)
		if err != nil {
			return nil, err
		}
		if ok {
			out[rawID] = meta
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func readSingleSummary(ctx context.Context, rootDir string, rawID domain.RawSessionID) (CachedSummaryMeta, error) {
	db, present, exists, err := openSummaryDB(ctx, rootDir)
	if err != nil {
		return CachedSummaryMeta{}, err
	}
	if !exists || !present["conversation_id"] {
		return CachedSummaryMeta{}, nil
	}
	defer db.Close()

	cols := selectedSummaryColumns(present)
	query := "SELECT " + strings.Join(cols, ", ") + " FROM conversation_summaries WHERE conversation_id = ? LIMIT 1"
	rows, err := db.QueryContext(ctx, query, string(rawID))
	if err != nil {
		return CachedSummaryMeta{}, err
	}
	defer rows.Close()

	if !rows.Next() {
		return CachedSummaryMeta{}, rows.Err()
	}
	_, meta, _, err := scanSummaryRow(rows, cols)
	if err != nil {
		return CachedSummaryMeta{}, err
	}
	return meta, rows.Err()
}

func scanSummaryRow(rows *sql.Rows, cols []string) (domain.RawSessionID, CachedSummaryMeta, bool, error) {
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", CachedSummaryMeta{}, false, err
	}

	var (
		rawID        domain.RawSessionID
		meta         CachedSummaryMeta
		nestingDepth int64
	)
	for i, col := range cols {
		switch col {
		case "conversation_id":
			rawID = domain.RawSessionID(strings.TrimSpace(stripNul(anyToString(vals[i]))))
		case "title":
			meta.Title = strings.TrimSpace(stripNul(anyToString(vals[i])))
		case "workspace_uris":
			meta.ProjectDir = firstLocalWorkspacePath(stripNul(anyToString(vals[i])))
		case "parent_conversation_id":
			meta.ParentRawID = domain.RawSessionID(strings.TrimSpace(stripNul(anyToString(vals[i]))))
		case "nesting_depth":
			nestingDepth = anyToInt64(vals[i])
		}
	}
	if rawID == "" {
		return "", CachedSummaryMeta{}, false, nil
	}
	meta.IsSubagent = meta.ParentRawID != "" || nestingDepth > 0
	return rawID, meta, true, nil
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err == nil {
			return n
		}
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		if err == nil {
			return n
		}
	}
	return 0
}

func firstLocalWorkspacePath(rawJSON string) string {
	rawJSON = strings.TrimSpace(rawJSON)
	if rawJSON == "" {
		return ""
	}
	var uris []any
	if err := json.Unmarshal([]byte(rawJSON), &uris); err != nil {
		return ""
	}
	for _, item := range uris {
		s, ok := item.(string)
		if !ok {
			continue
		}
		if local := fileURIToLocalPath(s); local != "" {
			return local
		}
	}
	return ""
}

func fileURIToLocalPath(raw string) string {
	raw = strings.TrimSpace(stripNul(raw))
	if !strings.HasPrefix(strings.ToLower(raw), "file:") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return ""
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return ""
	}
	p := u.Path
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		p = strings.ToUpper(p[1:2]) + p[2:]
	}
	return config.NormalizePath(p)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
