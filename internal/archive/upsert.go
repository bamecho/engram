package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bamecho/engram/internal/domain"
)

const (
	nodeInsertBatchSize = 50
	nodeInsertColumns   = 11
	nodeInsertPrefix    = `INSERT INTO nodes (
		session_id, node_id, seq, parent_id, ordinal,
		created_at, context_cues_json, visibility, in_model_context,
		payload_kind, payload_json
	) VALUES `
	nodeInsertTuple = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
)

var nodeInsertFullBatchSQL = buildMultiRowInsertSQL(nodeInsertPrefix, nodeInsertTuple, nodeInsertBatchSize)

func buildMultiRowInsertSQL(prefix, tuple string, rows int) string {
	var b strings.Builder
	b.Grow(len(prefix) + rows*(len(tuple)+2))
	b.WriteString(prefix)
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(tuple)
	}
	return b.String()
}

func (s *Store) Upsert(ctx context.Context, cmd domain.UpsertSessionCommand) (domain.UpsertOutcome, error) {
	unlock, err := s.lock.acquire(ctx)
	if err != nil {
		return domain.UpsertOutcome{}, err
	}
	defer unlock()

	session := domain.BuildSessionFromDraft(cmd.SessionDraft, domain.SourceStatusOnline, s.now())
	if err := domain.ValidateSessionTree(&session); err != nil {
		return domain.UpsertOutcome{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.UpsertOutcome{}, fmt.Errorf("begin upsert tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var (
		existingFingerprint  domain.ContentHash
		existingFidelity     domain.SourceFidelity
		existingSourceStatus domain.SourceStatus
	)
	rowErr := tx.QueryRowContext(
		ctx,
		`SELECT sync_fingerprint, sync_fidelity, source_status FROM sessions WHERE id = ?`,
		string(session.ID),
	).Scan(&existingFingerprint, &existingFidelity, &existingSourceStatus)

	sourcePath := cmd.SessionDraft.Draft.Locator.SourcePath

	if errors.Is(rowErr, sql.ErrNoRows) {
		if err := insertSessionRow(ctx, tx, &session, sourcePath); err != nil {
			return domain.UpsertOutcome{}, err
		}
		if err := insertSessionChildren(ctx, tx, &session); err != nil {
			return domain.UpsertOutcome{}, err
		}
		if err := tx.Commit(); err != nil {
			return domain.UpsertOutcome{}, fmt.Errorf("commit added session %s: %w", session.ID, err)
		}
		return domain.UpsertOutcome{
			Kind:      domain.UpsertOutcomeAdded,
			SessionID: session.ID,
		}, nil
	}
	if rowErr != nil {
		return domain.UpsertOutcome{}, fmt.Errorf("lookup existing session %s: %w", session.ID, rowErr)
	}

	// R4 anti-downgrade guard applies unconditionally, including on Force rebuilds.
	if !session.SyncState.Fidelity.CanOverwrite(existingFidelity) {
		return domain.UpsertOutcome{}, domain.ErrFidelityDowngradeBlocked
	}

	if !cmd.Force &&
		existingFingerprint == session.SyncState.Fingerprint &&
		existingSourceStatus == domain.SourceStatusOnline {
		return domain.UpsertOutcome{
			Kind:      domain.UpsertOutcomeSkipped,
			SessionID: session.ID,
		}, nil
	}

	appendedNodes, err := countAppendedNodes(ctx, tx, session.ID, session.Nodes)
	if err != nil {
		return domain.UpsertOutcome{}, err
	}

	if err := updateSessionRow(ctx, tx, &session, sourcePath); err != nil {
		return domain.UpsertOutcome{}, err
	}
	if err := clearSessionChildren(ctx, tx, session.ID); err != nil {
		return domain.UpsertOutcome{}, err
	}
	if err := insertSessionChildren(ctx, tx, &session); err != nil {
		return domain.UpsertOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.UpsertOutcome{}, fmt.Errorf("commit updated session %s: %w", session.ID, err)
	}

	if cmd.Force {
		return domain.UpsertOutcome{
			Kind:      domain.UpsertOutcomeRebuilt,
			SessionID: session.ID,
		}, nil
	}
	return domain.UpsertOutcome{
		Kind:          domain.UpsertOutcomeUpdated,
		SessionID:     session.ID,
		AppendedNodes: appendedNodes,
	}, nil
}

func (s *Store) MarkMissingOutside(
	ctx context.Context,
	sourceKind domain.SourceKind,
	scopeKey domain.ScopeKey,
	onlineIDs map[domain.SessionID]struct{},
) (int, error) {
	unlock, err := s.lock.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin mark missing tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id FROM sessions WHERE source_kind = ? AND scope_key = ? AND source_status = ?`,
		string(sourceKind), string(scopeKey), string(domain.SourceStatusOnline),
	)
	if err != nil {
		return 0, fmt.Errorf("query online sessions for (%s, %s): %w", sourceKind, scopeKey, err)
	}

	var toMark []domain.SessionID
	for rows.Next() {
		var id domain.SessionID
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if _, online := onlineIDs[id]; !online {
			toMark = append(toMark, id)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if len(toMark) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	}

	stmt, err := tx.PrepareContext(ctx, `UPDATE sessions SET source_status = ? WHERE id = ?`)
	if err != nil {
		return 0, fmt.Errorf("prepare mark missing update: %w", err)
	}
	defer stmt.Close()

	updated := 0
	for _, id := range toMark {
		res, err := stmt.ExecContext(ctx, string(domain.SourceStatusMissing), string(id))
		if err != nil {
			return 0, fmt.Errorf("mark session %s missing: %w", id, err)
		}
		n, _ := res.RowsAffected()
		updated += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mark missing: %w", err)
	}
	return updated, nil
}

func insertSessionRow(ctx context.Context, tx *sql.Tx, s *domain.Session, sourcePath string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO sessions (
			id, source_kind, scope_key, raw_session_id, source_path,
			title, project_dir, started_at, ended_at,
			terminal_status, source_status, mode,
			identity_kind, parent_session_id, parent_raw_id, parent_tool_call_id,
			origin_kind, origin_source_session_id, origin_source_node_id,
			root_node_id, active_head_id,
			sync_fingerprint, sync_fidelity, sync_cursor, sync_last_synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		string(s.ID), string(s.SourceKind), string(s.ScopeKey), string(s.RawSessionID), sourcePath,
		s.Title, s.ProjectDir, formatTime(s.StartedAt), formatTimePtr(s.EndedAt),
		string(s.TerminalStatus), string(s.SourceStatus), string(s.Mode),
		string(s.Identity.Kind), string(s.Identity.ParentSessionID), string(s.Identity.ParentRawID), string(s.Identity.ParentToolCallID),
		string(s.Origin.Kind), string(s.Origin.SourceSessionID), string(s.Origin.SourceNodeID),
		string(s.RootNodeID), string(s.ActiveHeadID),
		string(s.SyncState.Fingerprint), string(s.SyncState.Fidelity), string(s.SyncState.Cursor), formatTime(s.SyncState.LastSyncedAt),
	)
	if err != nil {
		return fmt.Errorf("insert session %s: %w", s.ID, err)
	}
	return nil
}

func updateSessionRow(ctx context.Context, tx *sql.Tx, s *domain.Session, sourcePath string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE sessions SET
			source_path = ?,
			title = ?,
			project_dir = ?,
			started_at = ?,
			ended_at = ?,
			terminal_status = ?,
			source_status = ?,
			mode = ?,
			identity_kind = ?,
			parent_session_id = ?,
			parent_raw_id = ?,
			parent_tool_call_id = ?,
			origin_kind = ?,
			origin_source_session_id = ?,
			origin_source_node_id = ?,
			root_node_id = ?,
			active_head_id = ?,
			sync_fingerprint = ?,
			sync_fidelity = ?,
			sync_cursor = ?,
			sync_last_synced_at = ?
		WHERE id = ?`,
		sourcePath,
		s.Title,
		s.ProjectDir,
		formatTime(s.StartedAt),
		formatTimePtr(s.EndedAt),
		string(s.TerminalStatus),
		string(s.SourceStatus),
		string(s.Mode),
		string(s.Identity.Kind),
		string(s.Identity.ParentSessionID),
		string(s.Identity.ParentRawID),
		string(s.Identity.ParentToolCallID),
		string(s.Origin.Kind),
		string(s.Origin.SourceSessionID),
		string(s.Origin.SourceNodeID),
		string(s.RootNodeID),
		string(s.ActiveHeadID),
		string(s.SyncState.Fingerprint),
		string(s.SyncState.Fidelity),
		string(s.SyncState.Cursor),
		formatTime(s.SyncState.LastSyncedAt),
		string(s.ID),
	)
	if err != nil {
		return fmt.Errorf("update session %s: %w", s.ID, err)
	}
	return nil
}

func clearSessionChildren(ctx context.Context, tx *sql.Tx, id domain.SessionID) error {
	for _, q := range []string{
		`DELETE FROM nodes WHERE session_id = ?`,
		`DELETE FROM attachments WHERE session_id = ?`,
		`DELETE FROM bookmarks WHERE session_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, string(id)); err != nil {
			return fmt.Errorf("clear children for session %s: %w", id, err)
		}
	}
	return nil
}

func insertSessionChildren(ctx context.Context, tx *sql.Tx, s *domain.Session) error {
	if len(s.Nodes) > 0 {
		if err := insertSessionNodesBatched(ctx, tx, s.ID, s.Nodes); err != nil {
			return err
		}
	}

	if len(s.Attachments) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO attachments (
				session_id, attachment_id, seq, node_id, media_type,
				original_name, original_path, state_kind, content_hash, byte_size, missing_reason
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare attachment insert: %w", err)
		}
		defer stmt.Close()

		for seq := range s.Attachments {
			a := &s.Attachments[seq]
			if _, err := stmt.ExecContext(ctx,
				string(s.ID), string(a.AttachmentID), seq, string(a.NodeID), string(a.MediaType),
				a.OriginalName, a.OriginalPath, string(a.State.Kind),
				string(a.State.ContentHash), a.State.ByteSize, a.State.Reason,
			); err != nil {
				return fmt.Errorf("insert attachment %s: %w", a.AttachmentID, err)
			}
		}
	}

	if len(s.Bookmarks) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO bookmarks (session_id, seq, node_id, label, created_at)
			VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare bookmark insert: %w", err)
		}
		defer stmt.Close()

		for seq := range s.Bookmarks {
			b := &s.Bookmarks[seq]
			if _, err := stmt.ExecContext(ctx,
				string(s.ID), seq, string(b.NodeID), b.Label, formatTime(b.CreatedAt),
			); err != nil {
				return fmt.Errorf("insert bookmark[%d]: %w", seq, err)
			}
		}
	}

	return nil
}

func insertSessionNodesBatched(ctx context.Context, tx *sql.Tx, sessionID domain.SessionID, nodes []domain.Node) error {
	sid := string(sessionID)
	batchSize := nodeInsertBatchSize
	if len(nodes) < batchSize {
		batchSize = len(nodes)
	}
	args := make([]any, 0, batchSize*nodeInsertColumns)

	var fullStmt *sql.Stmt
	if len(nodes) >= nodeInsertBatchSize {
		var err error
		fullStmt, err = tx.PrepareContext(ctx, nodeInsertFullBatchSQL)
		if err != nil {
			return fmt.Errorf("prepare batched node insert: %w", err)
		}
		defer fullStmt.Close()
	}

	appendNodeArgs := func(seq int) error {
		n := &nodes[seq]
		payloadJSON, err := json.Marshal(n.Payload)
		if err != nil {
			return fmt.Errorf("marshal payload for node %s: %w", n.ID, err)
		}
		var cuesJSON sql.NullString
		if n.ContextCues != nil {
			raw, err := json.Marshal(n.ContextCues)
			if err != nil {
				return fmt.Errorf("marshal context_cues for node %s: %w", n.ID, err)
			}
			cuesJSON = sql.NullString{String: string(raw), Valid: true}
		}
		inCtx := 0
		if n.InModelContext {
			inCtx = 1
		}
		args = append(args,
			sid, string(n.ID), seq, string(n.ParentID), n.Ordinal,
			formatTimePtr(n.CreatedAt), cuesJSON, string(n.Visibility), inCtx,
			string(n.Payload.PayloadKind()), string(payloadJSON),
		)
		return nil
	}

	i := 0
	for ; i+nodeInsertBatchSize <= len(nodes); i += nodeInsertBatchSize {
		args = args[:0]
		for seq := i; seq < i+nodeInsertBatchSize; seq++ {
			if err := appendNodeArgs(seq); err != nil {
				return err
			}
		}
		if _, err := fullStmt.ExecContext(ctx, args...); err != nil {
			return fmt.Errorf("insert node batch starting at %d: %w", i, err)
		}
	}

	if rem := len(nodes) - i; rem > 0 {
		args = args[:0]
		for seq := i; seq < len(nodes); seq++ {
			if err := appendNodeArgs(seq); err != nil {
				return err
			}
		}
		tailSQL := buildMultiRowInsertSQL(nodeInsertPrefix, nodeInsertTuple, rem)
		if _, err := tx.ExecContext(ctx, tailSQL, args...); err != nil {
			return fmt.Errorf("insert node tail batch starting at %d: %w", i, err)
		}
	}
	return nil
}

func countAppendedNodes(ctx context.Context, tx *sql.Tx, sessionID domain.SessionID, incoming []domain.Node) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT node_id FROM nodes WHERE session_id = ?`, string(sessionID))
	if err != nil {
		return 0, fmt.Errorf("query existing node ids for %s: %w", sessionID, err)
	}
	existing := make(map[domain.NodeID]struct{}, len(incoming))
	for rows.Next() {
		var id domain.NodeID
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		existing[id] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	appended := 0
	for i := range incoming {
		if _, ok := existing[incoming[i].ID]; !ok {
			appended++
		}
	}
	return appended, nil
}
