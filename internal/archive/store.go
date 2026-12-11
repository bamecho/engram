package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bamecho/engram/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	defaultLockTimeout = 5 * time.Second
	// Fixed-width UTC nanosecond format preserves chronological order under SQLite text sorting.
	storedTimeFormat = "2006-01-02T15:04:05.000000000Z"
)

type Option func(*Store)

func WithLockTimeout(d time.Duration) Option {
	return func(s *Store) {
		if d < 0 {
			d = 0
		}
		s.lockTimeout = d
	}
}

func WithClock(fn func() time.Time) Option {
	return func(s *Store) {
		if fn != nil {
			s.now = fn
		}
	}
}

type Store struct {
	db          *sql.DB
	dbPath      string
	vault       domain.AttachmentVault
	lock        *archiveLock
	lockTimeout time.Duration
	now         func() time.Time
}

var _ domain.SessionArchive = (*Store)(nil)

func Open(dbPath string, vault domain.AttachmentVault, opts ...Option) (*Store, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, fmt.Errorf("archive db path is required")
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve archive db path %s: %w", dbPath, err)
	}
	absPath = filepath.Clean(absPath)
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("create archive directory %s: %w", filepath.Dir(absPath), err)
	}

	s := &Store{
		dbPath:      absPath,
		vault:       vault,
		lockTimeout: defaultLockTimeout,
		now:         func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	lock, err := newArchiveLock(absPath+".lock", s.lockTimeout)
	if err != nil {
		return nil, err
	}
	s.lock = lock

	dsn := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)",
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		_ = lock.close()
		return nil, fmt.Errorf("open sqlite %s: %w", absPath, err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	s.db = db

	if err := s.initSchema(context.Background()); err != nil {
		_ = db.Close()
		_ = lock.close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var dbErr, lockErr error
	if s.db != nil {
		dbErr = s.db.Close()
	}
	if s.lock != nil {
		lockErr = s.lock.close()
	}
	return errors.Join(dbErr, lockErr)
}

func (s *Store) initSchema(ctx context.Context) error {
	unlock, err := s.lock.acquire(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	if _, err := s.db.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("initialize archive schema: %w", err)
	}
	return nil
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	source_kind TEXT NOT NULL,
	scope_key TEXT NOT NULL,
	raw_session_id TEXT NOT NULL,
	source_path TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	project_dir TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT,
	terminal_status TEXT NOT NULL,
	source_status TEXT NOT NULL,
	mode TEXT NOT NULL DEFAULT 'standard',
	identity_kind TEXT NOT NULL,
	parent_session_id TEXT NOT NULL DEFAULT '',
	parent_raw_id TEXT NOT NULL DEFAULT '',
	parent_tool_call_id TEXT NOT NULL DEFAULT '',
	origin_kind TEXT NOT NULL,
	origin_source_session_id TEXT NOT NULL DEFAULT '',
	origin_source_node_id TEXT NOT NULL DEFAULT '',
	root_node_id TEXT NOT NULL,
	active_head_id TEXT NOT NULL,
	sync_fingerprint TEXT NOT NULL,
	sync_fidelity TEXT NOT NULL,
	sync_cursor TEXT NOT NULL DEFAULT '',
	sync_last_synced_at TEXT NOT NULL,
	UNIQUE(source_kind, scope_key, raw_session_id)
);

CREATE TABLE IF NOT EXISTS nodes (
	session_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	parent_id TEXT NOT NULL DEFAULT '',
	ordinal INTEGER NOT NULL,
	created_at TEXT,
	context_cues_json TEXT,
	visibility TEXT NOT NULL,
	in_model_context INTEGER NOT NULL,
	payload_kind TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	PRIMARY KEY (session_id, node_id),
	FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS attachments (
	session_id TEXT NOT NULL,
	attachment_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	node_id TEXT NOT NULL,
	media_type TEXT NOT NULL,
	original_name TEXT NOT NULL DEFAULT '',
	original_path TEXT NOT NULL DEFAULT '',
	state_kind TEXT NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	byte_size INTEGER NOT NULL DEFAULT 0,
	missing_reason TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (session_id, attachment_id),
	FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS bookmarks (
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	node_id TEXT NOT NULL,
	label TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (session_id, seq),
	FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_sessions_scope_status ON sessions (source_kind, scope_key, source_status);
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions (identity_kind, parent_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_started_at ON sessions (started_at DESC, id ASC);
CREATE INDEX IF NOT EXISTS idx_sessions_mode ON sessions (mode);
CREATE INDEX IF NOT EXISTS idx_sessions_project_dir ON sessions (project_dir);
CREATE INDEX IF NOT EXISTS idx_nodes_session_seq ON nodes (session_id, seq);
CREATE INDEX IF NOT EXISTS idx_nodes_session_payload ON nodes (session_id, payload_kind);
CREATE INDEX IF NOT EXISTS idx_attachments_state_hash ON attachments (state_kind, content_hash);
CREATE INDEX IF NOT EXISTS idx_attachments_session_seq ON attachments (session_id, seq);
CREATE INDEX IF NOT EXISTS idx_attachments_session_state ON attachments (session_id, state_kind);
`

func formatTime(t time.Time) string {
	return t.UTC().Format(storedTimeFormat)
}

func formatTimePtr(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func parseTime(raw string) (time.Time, error) {
	if len(raw) == len(storedTimeFormat) &&
		raw[4] == '-' && raw[7] == '-' && raw[10] == 'T' &&
		raw[13] == ':' && raw[16] == ':' && raw[19] == '.' && raw[29] == 'Z' {
		year, ok1 := parseDigits(raw[0:4])
		month, ok2 := parseDigits(raw[5:7])
		day, ok3 := parseDigits(raw[8:10])
		hour, ok4 := parseDigits(raw[11:13])
		min, ok5 := parseDigits(raw[14:16])
		sec, ok6 := parseDigits(raw[17:19])
		nsec, ok7 := parseDigits(raw[20:29])
		if ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 &&
			month >= 1 && month <= 12 && day >= 1 && day <= 31 &&
			hour <= 23 && min <= 59 && sec <= 59 {
			return time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC), nil
		}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func parseDigits(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func parseTimePtr(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	t, err := parseTime(raw.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
