package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bamecho/engram/internal/domain"
)

func (s *Store) Get(ctx context.Context, id domain.SessionID) (*domain.Session, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var (
		session         domain.Session
		startedAtRaw    string
		endedAtRaw      sql.NullString
		lastSyncedAtRaw string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT
			id, source_kind, scope_key, raw_session_id,
			title, project_dir, started_at, ended_at,
			terminal_status, source_status, mode,
			identity_kind, parent_session_id, parent_raw_id, parent_tool_call_id,
			origin_kind, origin_source_session_id, origin_source_node_id,
			root_node_id, active_head_id,
			sync_fingerprint, sync_fidelity, sync_cursor, sync_last_synced_at
		FROM sessions
		WHERE id = ?`, string(id),
	).Scan(
		&session.ID, &session.SourceKind, &session.ScopeKey, &session.RawSessionID,
		&session.Title, &session.ProjectDir, &startedAtRaw, &endedAtRaw,
		&session.TerminalStatus, &session.SourceStatus, &session.Mode,
		&session.Identity.Kind, &session.Identity.ParentSessionID, &session.Identity.ParentRawID, &session.Identity.ParentToolCallID,
		&session.Origin.Kind, &session.Origin.SourceSessionID, &session.Origin.SourceNodeID,
		&session.RootNodeID, &session.ActiveHeadID,
		&session.SyncState.Fingerprint, &session.SyncState.Fidelity, &session.SyncState.Cursor, &lastSyncedAtRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query session %s: %w", id, err)
	}

	if session.StartedAt, err = parseTime(startedAtRaw); err != nil {
		return nil, fmt.Errorf("parse started_at for %s: %w", id, err)
	}
	if session.EndedAt, err = parseTimePtr(endedAtRaw); err != nil {
		return nil, fmt.Errorf("parse ended_at for %s: %w", id, err)
	}
	if session.SyncState.LastSyncedAt, err = parseTime(lastSyncedAtRaw); err != nil {
		return nil, fmt.Errorf("parse sync_last_synced_at for %s: %w", id, err)
	}

	nodes, err := loadSessionNodes(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	session.Nodes = nodes

	attachments, err := loadSessionAttachments(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	session.Attachments = attachments

	bookmarks, err := loadSessionBookmarks(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	session.Bookmarks = bookmarks

	// R6 boundary invariant check on reload.
	if err := domain.ValidateSessionTree(&session); err != nil {
		return nil, err
	}
	return &session, nil
}

func (s *Store) GetSyncState(ctx context.Context, id domain.SessionID) (*domain.SyncState, error) {
	var (
		state           domain.SyncState
		lastSyncedAtRaw string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT sync_fingerprint, sync_fidelity, sync_cursor, sync_last_synced_at
		FROM sessions
		WHERE id = ?`, string(id),
	).Scan(&state.Fingerprint, &state.Fidelity, &state.Cursor, &lastSyncedAtRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query sync state for %s: %w", id, err)
	}
	if state.LastSyncedAt, err = parseTime(lastSyncedAtRaw); err != nil {
		return nil, fmt.Errorf("parse sync_last_synced_at for %s: %w", id, err)
	}
	return &state, nil
}

func (s *Store) List(ctx context.Context, filter domain.SessionFilter) ([]domain.SessionSummary, error) {
	var (
		where []string
		args  []any
	)

	if filter.SourceKind != nil {
		where = append(where, "s.source_kind = ?")
		args = append(args, string(*filter.SourceKind))
	}
	if filter.Mode != nil {
		where = append(where, "s.mode = ?")
		args = append(args, string(*filter.Mode))
	}
	if filter.From != nil {
		where = append(where, "s.started_at >= ?")
		args = append(args, formatTime(*filter.From))
	}
	if filter.To != nil {
		where = append(where, "s.started_at <= ?")
		args = append(args, formatTime(*filter.To))
	}
	if filter.SourceMissing != nil {
		if *filter.SourceMissing {
			where = append(where, "s.source_status = ?")
			args = append(args, string(domain.SourceStatusMissing))
		} else {
			where = append(where, "s.source_status = ?")
			args = append(args, string(domain.SourceStatusOnline))
		}
	}
	cleanFilterDir := ""
	if trimmed := strings.TrimSpace(filter.ProjectDir); trimmed != "" {
		cleanFilterDir = filepath.Clean(trimmed)
		sep := string(filepath.Separator)
		if cleanFilterDir == sep {
			where = append(where, "s.project_dir LIKE ?")
			args = append(args, sep+"%")
		} else {
			where = append(where, `(s.project_dir = ? OR s.project_dir LIKE ? ESCAPE '\')`)
			args = append(args, cleanFilterDir, escapeSQLiteLike(cleanFilterDir)+sep+"%")
		}
	}

	if filter.HasSubagents != nil {
		clause := `EXISTS (SELECT 1 FROM sessions c WHERE c.identity_kind = 'subagent' AND c.parent_session_id = s.id)`
		if !*filter.HasSubagents {
			clause = "NOT " + clause
		}
		where = append(where, clause)
	}
	if filter.HasCompactions != nil {
		clause := `EXISTS (SELECT 1 FROM nodes n WHERE n.session_id = s.id AND n.payload_kind = 'compact')`
		if !*filter.HasCompactions {
			clause = "NOT " + clause
		}
		where = append(where, clause)
	}
	if filter.HasMissingAttachments != nil {
		clause := `EXISTS (SELECT 1 FROM attachments a WHERE a.session_id = s.id AND a.state_kind = 'missing_on_source')`
		if !*filter.HasMissingAttachments {
			clause = "NOT " + clause
		}
		where = append(where, clause)
	}

	query := sessionSummarySelect
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY s.started_at DESC, s.id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	titleNeedle := strings.ToLower(strings.TrimSpace(filter.TitleQuery))

	var results []domain.SessionSummary
	for rows.Next() {
		summary, err := scanSessionSummary(rows)
		if err != nil {
			return nil, err
		}
		if cleanFilterDir != "" && !projectDirMatches(summary.ProjectDir, cleanFilterDir) {
			continue
		}
		if titleNeedle != "" && !strings.Contains(strings.ToLower(summary.Title), titleNeedle) {
			continue
		}
		results = append(results, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Store) FindChildren(ctx context.Context, parentID domain.SessionID) ([]domain.SessionSummary, error) {
	query := sessionSummarySelect + `
		WHERE s.identity_kind = ? AND s.parent_session_id = ?
		ORDER BY s.started_at ASC, s.id ASC`

	rows, err := s.db.QueryContext(ctx, query, string(domain.SessionIdentitySubagent), string(parentID))
	if err != nil {
		return nil, fmt.Errorf("find child subagents of %s: %w", parentID, err)
	}
	defer rows.Close()

	var children []domain.SessionSummary
	for rows.Next() {
		summary, err := scanSessionSummary(rows)
		if err != nil {
			return nil, err
		}
		children = append(children, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return children, nil
}

const sessionSummarySelect = `
	SELECT
		s.id,
		s.source_kind,
		s.title,
		s.project_dir,
		s.started_at,
		s.ended_at,
		s.terminal_status,
		s.source_status,
		s.mode,
		s.identity_kind,
		(SELECT COUNT(*) FROM sessions c WHERE c.identity_kind = 'subagent' AND c.parent_session_id = s.id),
		(SELECT COUNT(*) FROM nodes n WHERE n.session_id = s.id AND n.payload_kind = 'compact'),
		(SELECT COUNT(*) FROM attachments a WHERE a.session_id = s.id AND a.state_kind = 'missing_on_source')
	FROM sessions s`

func scanSessionSummary(rows *sql.Rows) (domain.SessionSummary, error) {
	var (
		summary      domain.SessionSummary
		startedAtRaw string
		endedAtRaw   sql.NullString
		identityKind domain.SessionIdentityKind
	)
	if err := rows.Scan(
		&summary.ID,
		&summary.SourceKind,
		&summary.Title,
		&summary.ProjectDir,
		&startedAtRaw,
		&endedAtRaw,
		&summary.TerminalStatus,
		&summary.SourceStatus,
		&summary.Mode,
		&identityKind,
		&summary.ChildSubagentCount,
		&summary.CompactionCount,
		&summary.MissingAttachmentCount,
	); err != nil {
		return domain.SessionSummary{}, err
	}
	var err error
	if summary.StartedAt, err = parseTime(startedAtRaw); err != nil {
		return domain.SessionSummary{}, err
	}
	if summary.EndedAt, err = parseTimePtr(endedAtRaw); err != nil {
		return domain.SessionSummary{}, err
	}
	summary.IsSubagent = identityKind == domain.SessionIdentitySubagent
	return summary, nil
}

func loadSessionNodes(ctx context.Context, tx *sql.Tx, sessionID domain.SessionID) ([]domain.Node, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT
			node_id, parent_id, ordinal, created_at, context_cues_json,
			visibility, in_model_context, payload_kind, payload_json
		FROM nodes
		WHERE session_id = ?
		ORDER BY seq ASC`, string(sessionID),
	)
	if err != nil {
		return nil, fmt.Errorf("load nodes for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var nodes []domain.Node
	for rows.Next() {
		var (
			node         domain.Node
			createdAtRaw sql.NullString
			cuesRaw      sql.NullString
			inCtx        int
			payloadKind  domain.NodePayloadKind
			payloadJSON  string
		)
		if err := rows.Scan(
			&node.ID, &node.ParentID, &node.Ordinal, &createdAtRaw, &cuesRaw,
			&node.Visibility, &inCtx, &payloadKind, &payloadJSON,
		); err != nil {
			return nil, err
		}
		var err error
		if node.CreatedAt, err = parseTimePtr(createdAtRaw); err != nil {
			return nil, fmt.Errorf("parse created_at for node %s: %w", node.ID, err)
		}
		if cuesRaw.Valid && cuesRaw.String != "" {
			var cues domain.NodeContextCues
			if err := json.Unmarshal([]byte(cuesRaw.String), &cues); err != nil {
				return nil, fmt.Errorf("unmarshal context_cues for node %s: %w", node.ID, err)
			}
			node.ContextCues = &cues
		}
		node.InModelContext = inCtx != 0
		payload, err := domain.UnmarshalNodePayload(payloadKind, []byte(payloadJSON))
		if err != nil {
			return nil, fmt.Errorf("unmarshal payload for node %s: %w", node.ID, err)
		}
		node.Payload = payload
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}

func loadSessionAttachments(ctx context.Context, tx *sql.Tx, sessionID domain.SessionID) ([]domain.SessionAttachment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT
			attachment_id, node_id, media_type, original_name, original_path,
			state_kind, content_hash, byte_size, missing_reason
		FROM attachments
		WHERE session_id = ?
		ORDER BY seq ASC`, string(sessionID),
	)
	if err != nil {
		return nil, fmt.Errorf("load attachments for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var attachments []domain.SessionAttachment
	for rows.Next() {
		var a domain.SessionAttachment
		if err := rows.Scan(
			&a.AttachmentID, &a.NodeID, &a.MediaType, &a.OriginalName, &a.OriginalPath,
			&a.State.Kind, &a.State.ContentHash, &a.State.ByteSize, &a.State.Reason,
		); err != nil {
			return nil, err
		}
		attachments = append(attachments, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return attachments, nil
}

func loadSessionBookmarks(ctx context.Context, tx *sql.Tx, sessionID domain.SessionID) ([]domain.NodeBookmark, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT node_id, label, created_at
		FROM bookmarks
		WHERE session_id = ?
		ORDER BY seq ASC`, string(sessionID),
	)
	if err != nil {
		return nil, fmt.Errorf("load bookmarks for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var bookmarks []domain.NodeBookmark
	for rows.Next() {
		var (
			bm           domain.NodeBookmark
			createdAtRaw string
		)
		if err := rows.Scan(&bm.NodeID, &bm.Label, &createdAtRaw); err != nil {
			return nil, err
		}
		var err error
		if bm.CreatedAt, err = parseTime(createdAtRaw); err != nil {
			return nil, fmt.Errorf("parse bookmark created_at: %w", err)
		}
		bookmarks = append(bookmarks, bm)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return bookmarks, nil
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func projectDirMatches(sessionDir, cleanFilterDir string) bool {
	trimmed := strings.TrimSpace(sessionDir)
	if trimmed == "" {
		return false
	}
	cand := filepath.Clean(trimmed)
	if cand == cleanFilterDir {
		return true
	}
	rel, err := filepath.Rel(cleanFilterDir, cand)
	if err != nil {
		return false
	}
	sep := string(filepath.Separator)
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+sep))
}
