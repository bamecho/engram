package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/bamecho/engram/internal/domain"
)

func (s *Store) Delete(ctx context.Context, cmd domain.DeleteSessionCommand) (domain.DeleteSessionOutcome, error) {
	unlock, err := s.lock.acquire(ctx)
	if err != nil {
		return domain.DeleteSessionOutcome{}, err
	}
	defer unlock()

	policy := cmd.SubagentPolicy
	if policy == "" {
		policy = domain.SubagentDeleteRequireDecision
	}
	if !policy.Valid() {
		return domain.DeleteSessionOutcome{}, fmt.Errorf("invalid subagent delete policy %q", policy)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.DeleteSessionOutcome{}, fmt.Errorf("begin delete tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, string(cmd.SessionID)).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.DeleteSessionOutcome{}, domain.ErrSessionNotFound
		}
		return domain.DeleteSessionOutcome{}, fmt.Errorf("check session %s: %w", cmd.SessionID, err)
	}

	directChildren, err := queryChildIDs(ctx, tx, cmd.SessionID)
	if err != nil {
		return domain.DeleteSessionOutcome{}, err
	}

	if len(directChildren) > 0 && policy == domain.SubagentDeleteRequireDecision {
		return domain.DeleteSessionOutcome{}, &domain.HasChildSubagentsError{
			SessionID: cmd.SessionID,
			ChildIDs:  directChildren,
		}
	}

	var (
		toDelete []domain.SessionID
		detached []domain.SessionID
	)
	switch policy {
	case domain.SubagentDeleteRequireDecision:
		toDelete = []domain.SessionID{cmd.SessionID}
	case domain.SubagentDeleteDetachChildren:
		toDelete = []domain.SessionID{cmd.SessionID}
		detached = directChildren
	case domain.SubagentDeleteCascadeChildren:
		toDelete, err = collectDescendantSessionIDs(ctx, tx, cmd.SessionID)
		if err != nil {
			return domain.DeleteSessionOutcome{}, err
		}
	}

	stmt, err := tx.PrepareContext(ctx, `DELETE FROM sessions WHERE id = ?`)
	if err != nil {
		return domain.DeleteSessionOutcome{}, fmt.Errorf("prepare session delete: %w", err)
	}
	defer stmt.Close()

	for _, id := range toDelete {
		if _, err := stmt.ExecContext(ctx, string(id)); err != nil {
			return domain.DeleteSessionOutcome{}, fmt.Errorf("delete session %s: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.DeleteSessionOutcome{}, fmt.Errorf("commit delete session %s: %w", cmd.SessionID, err)
	}

	outcome := domain.DeleteSessionOutcome{
		DeletedSessionIDs: toDelete,
		DetachedChildIDs:  detached,
	}

	if cmd.PruneOrphans && s.vault != nil {
		pruneRes, err := s.pruneOrphansLocked(ctx)
		if err != nil {
			return outcome, err
		}
		outcome.ReclaimedBlobCount = pruneRes.ReclaimedBlobCount
	}
	return outcome, nil
}

func (s *Store) PruneOrphans(ctx context.Context) (domain.PruneOutcome, error) {
	unlock, err := s.lock.acquire(ctx)
	if err != nil {
		return domain.PruneOutcome{}, err
	}
	defer unlock()

	if s.vault == nil {
		return domain.PruneOutcome{}, nil
	}
	return s.pruneOrphansLocked(ctx)
}

func (s *Store) pruneOrphansLocked(ctx context.Context) (domain.PruneOutcome, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT content_hash
		FROM attachments
		WHERE state_kind = ? AND content_hash != ''`,
		string(domain.AttachmentStateArchived),
	)
	if err != nil {
		return domain.PruneOutcome{}, fmt.Errorf("query active attachment hashes: %w", err)
	}
	active := make(map[domain.ContentHash]struct{})
	for rows.Next() {
		var h domain.ContentHash
		if err := rows.Scan(&h); err != nil {
			_ = rows.Close()
			return domain.PruneOutcome{}, err
		}
		active[h] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return domain.PruneOutcome{}, err
	}
	if err := rows.Err(); err != nil {
		return domain.PruneOutcome{}, err
	}
	return s.vault.PruneOrphans(ctx, active)
}

func queryChildIDs(ctx context.Context, tx *sql.Tx, parentID domain.SessionID) ([]domain.SessionID, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id
		FROM sessions
		WHERE identity_kind = ? AND parent_session_id = ?
		ORDER BY started_at ASC, id ASC`,
		string(domain.SessionIdentitySubagent), string(parentID),
	)
	if err != nil {
		return nil, fmt.Errorf("query child subagents of %s: %w", parentID, err)
	}
	defer rows.Close()

	var children []domain.SessionID
	for rows.Next() {
		var id domain.SessionID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		children = append(children, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return children, nil
}

func collectDescendantSessionIDs(ctx context.Context, tx *sql.Tx, rootID domain.SessionID) ([]domain.SessionID, error) {
	visited := map[domain.SessionID]struct{}{rootID: {}}
	ordered := []domain.SessionID{rootID}
	queue := []domain.SessionID{rootID}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := queryChildIDs(ctx, tx, cur)
		if err != nil {
			return nil, err
		}
		for _, childID := range children {
			if _, seen := visited[childID]; seen {
				continue
			}
			visited[childID] = struct{}{}
			ordered = append(ordered, childID)
			queue = append(queue, childID)
		}
	}
	return ordered, nil
}
