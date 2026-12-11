package ingestion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

type Engine struct {
	archive  domain.SessionArchive
	vault    domain.AttachmentVault
	adapters map[domain.SourceKind]domain.SourceAdapter
	order    []domain.SourceKind
}

var _ domain.IngestionEngine = (*Engine)(nil)

func New(archive domain.SessionArchive, vault domain.AttachmentVault, adapters ...domain.SourceAdapter) *Engine {
	byKind := make(map[domain.SourceKind]domain.SourceAdapter, len(adapters))
	for _, adapter := range adapters {
		if adapter == nil || !adapter.Kind().Valid() {
			continue
		}
		byKind[adapter.Kind()] = adapter
	}

	order := make([]domain.SourceKind, 0, len(byKind))
	for _, kind := range domain.AllSourceKinds() {
		if _, ok := byKind[kind]; ok {
			order = append(order, kind)
		}
	}

	return &Engine{
		archive:  archive,
		vault:    vault,
		adapters: byKind,
		order:    order,
	}
}

func (e *Engine) Extract(ctx context.Context, cmd domain.ExtractCommand) (domain.ExtractReport, error) {
	var report domain.ExtractReport
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if e.archive == nil || e.vault == nil {
		return report, fmt.Errorf("ingestion engine requires archive and vault")
	}

	selected, err := e.selectAdapters(cmd.Scope)
	if err != nil {
		return report, err
	}

	currentlyMissing, err := e.loadMissingIDs(ctx)
	if err != nil {
		return report, err
	}

	reconcileAllowed := cmd.Scope.Kind == domain.ExtractScopeAllConfigured ||
		cmd.Scope.Kind == domain.ExtractScopeBySource

	for _, adapter := range selected {
		if err := ctx.Err(); err != nil {
			return report, err
		}

		scopes, err := adapter.Discover(ctx, cmd.Scope, cmd.Config)
		if err != nil {
			if isContextErr(err) {
				return report, err
			}
			report.Failed = append(report.Failed, domain.FailedItem{
				SourcePath: discoverFailurePath(cmd.Scope, adapter.Kind()),
				Reason:     err.Error(),
			})
			continue
		}

		for _, sd := range scopes {
			if err := ctx.Err(); err != nil {
				return report, err
			}

			if len(sd.FailedItems) > 0 {
				report.Failed = append(report.Failed, sd.FailedItems...)
			}

			onlineIDs := make(map[domain.SessionID]struct{}, len(sd.Candidates))
			for _, cand := range sd.Candidates {
				if err := ctx.Err(); err != nil {
					return report, err
				}

				sessionID := domain.DeriveSessionID(cand.Locator.SourceKind, cand.Locator.ScopeKey, cand.RawSessionID)
				// Mark online before parsing so a single-item parse failure does not falsely trigger Missing.
				onlineIDs[sessionID] = struct{}{}

				prevSync, err := e.archive.GetSyncState(ctx, sessionID)
				if err != nil && !errors.Is(err, domain.ErrSessionNotFound) {
					if isContextErr(err) {
						return report, err
					}
					report.Failed = append(report.Failed, domain.FailedItem{
						SourcePath:   cand.Locator.SourcePath,
						RawSessionID: cand.RawSessionID,
						Reason:       err.Error(),
					})
					continue
				}

				var parsePrev *domain.SyncState
				if prevSync != nil {
					cp := *prevSync
					// Clear Fingerprint while keeping Cursor and Fidelity so forced or restored-Missing sessions re-parse without losing cached metadata.
					if cmd.Force {
						cp.Fingerprint = ""
					} else if _, wasMissing := currentlyMissing[sessionID]; wasMissing {
						cp.Fingerprint = ""
					}
					parsePrev = &cp
				}

				outcome, err := adapter.Parse(ctx, cand, parsePrev)
				if err != nil {
					if isContextErr(err) {
						return report, err
					}
					report.Failed = append(report.Failed, domain.FailedItem{
						SourcePath:   cand.Locator.SourcePath,
						RawSessionID: cand.RawSessionID,
						Reason:       err.Error(),
					})
					continue
				}

				switch outcome.Kind {
				case domain.SourceParseOutcomeEmptyShell:
					report.Ignored++
					continue

				case domain.SourceParseOutcomeUnchanged:
					report.Skipped++
					continue

				case domain.SourceParseOutcomeDraft:
					if outcome.Draft == nil {
						report.Failed = append(report.Failed, domain.FailedItem{
							SourcePath:   cand.Locator.SourcePath,
							RawSessionID: cand.RawSessionID,
							Reason:       "adapter returned draft outcome with nil draft",
						})
						continue
					}
					if config.IsProjectExcluded(cmd.Config, outcome.Draft.ProjectDir) {
						delete(onlineIDs, sessionID)
						continue
					}

					attachments, warnings, err := e.archiveAttachments(ctx, sessionID, outcome.Draft.RawAttachments)
					if err != nil {
						if isContextErr(err) {
							return report, err
						}
						report.Failed = append(report.Failed, domain.FailedItem{
							SourcePath:   cand.Locator.SourcePath,
							RawSessionID: cand.RawSessionID,
							Reason:       err.Error(),
						})
						continue
					}

					upsertOutcome, err := e.archive.Upsert(ctx, domain.UpsertSessionCommand{
						SessionDraft: domain.SessionDraft{
							Draft:       *outcome.Draft,
							Attachments: attachments,
						},
						Force: cmd.Force,
					})
					if err != nil {
						if errors.Is(err, domain.ErrArchiveWriteLockBusy) || isContextErr(err) {
							return report, err
						}
						report.Failed = append(report.Failed, domain.FailedItem{
							SourcePath:   cand.Locator.SourcePath,
							RawSessionID: cand.RawSessionID,
							Reason:       err.Error(),
						})
						continue
					}

					if len(warnings) > 0 {
						report.Warnings = append(report.Warnings, warnings...)
					}
					delete(currentlyMissing, sessionID)

					switch upsertOutcome.Kind {
					case domain.UpsertOutcomeAdded:
						report.Added++
					case domain.UpsertOutcomeUpdated, domain.UpsertOutcomeRebuilt:
						report.Updated++
					case domain.UpsertOutcomeSkipped:
						report.Skipped++
					}

				default:
					report.Failed = append(report.Failed, domain.FailedItem{
						SourcePath:   cand.Locator.SourcePath,
						RawSessionID: cand.RawSessionID,
						Reason:       fmt.Sprintf("unexpected parse outcome kind %q", outcome.Kind),
					})
				}
			}

			// Fail-closed reconciliation (R5, 02-R2): only mark missing on complete full/source scans.
			if reconcileAllowed && sd.Status.Kind == domain.InventoryComplete {
				sourceKind := sd.SourceKind
				if sourceKind == "" {
					sourceKind = adapter.Kind()
				}
				marked, err := e.archive.MarkMissingOutside(ctx, sourceKind, sd.ScopeKey, onlineIDs)
				if err != nil {
					if errors.Is(err, domain.ErrArchiveWriteLockBusy) || isContextErr(err) {
						return report, err
					}
					report.Failed = append(report.Failed, domain.FailedItem{
						SourcePath: string(sd.ScopeKey),
						Reason:     err.Error(),
					})
					continue
				}
				report.MarkedMissing += marked
			}
		}
	}

	return report, nil
}

func (e *Engine) ForceReextract(ctx context.Context, cmd domain.ForceReextractCommand) (domain.UpsertOutcome, error) {
	if err := ctx.Err(); err != nil {
		return domain.UpsertOutcome{}, err
	}
	if e.archive == nil || e.vault == nil {
		return domain.UpsertOutcome{}, fmt.Errorf("ingestion engine requires archive and vault")
	}

	existing, err := e.archive.Get(ctx, cmd.SessionID)
	if err != nil {
		return domain.UpsertOutcome{}, err
	}

	adapter, ok := e.adapters[existing.SourceKind]
	if !ok {
		return domain.UpsertOutcome{}, domain.ErrSourceMissing
	}

	cand, found, err := e.findOnlineCandidate(ctx, adapter, existing, cmd.Config)
	if err != nil {
		return domain.UpsertOutcome{}, err
	}
	if !found {
		return domain.UpsertOutcome{}, domain.ErrSourceMissing
	}

	prevCopy := existing.SyncState
	prevCopy.Fingerprint = ""

	outcome, err := adapter.Parse(ctx, cand, &prevCopy)
	if err != nil {
		if isContextErr(err) {
			return domain.UpsertOutcome{}, err
		}
		if errors.Is(err, domain.ErrSourceMissing) ||
			errors.Is(err, domain.ErrSourceUnreadable) ||
			errors.Is(err, os.ErrNotExist) {
			return domain.UpsertOutcome{}, domain.ErrSourceMissing
		}
		return domain.UpsertOutcome{}, err
	}
	if outcome.Kind != domain.SourceParseOutcomeDraft || outcome.Draft == nil {
		return domain.UpsertOutcome{}, &domain.SourceCorruptedError{
			Path:   cand.Locator.SourcePath,
			Reason: fmt.Sprintf("force reextract expected draft outcome, got %q", outcome.Kind),
		}
	}

	attachments, _, err := e.archiveAttachments(ctx, existing.ID, outcome.Draft.RawAttachments)
	if err != nil {
		return domain.UpsertOutcome{}, err
	}

	return e.archive.Upsert(ctx, domain.UpsertSessionCommand{
		SessionDraft: domain.SessionDraft{
			Draft:       *outcome.Draft,
			Attachments: attachments,
		},
		Force: true,
	})
}

func (e *Engine) selectAdapters(scope domain.ExtractScope) ([]domain.SourceAdapter, error) {
	switch scope.Kind {
	case domain.ExtractScopeAllConfigured:
		selected := make([]domain.SourceAdapter, 0, len(e.order))
		for _, kind := range e.order {
			selected = append(selected, e.adapters[kind])
		}
		return selected, nil

	case domain.ExtractScopeBySource:
		if !scope.SourceKind.Valid() {
			return nil, fmt.Errorf("invalid source kind %q", scope.SourceKind)
		}
		adapter, ok := e.adapters[scope.SourceKind]
		if !ok {
			return nil, fmt.Errorf("source adapter %q is not registered", scope.SourceKind)
		}
		return []domain.SourceAdapter{adapter}, nil

	case domain.ExtractScopeTargetedPath:
		if strings.TrimSpace(scope.Path) == "" {
			return nil, fmt.Errorf("targeted_path scope requires non-empty path")
		}
		if scope.SourceKind != "" {
			if !scope.SourceKind.Valid() {
				return nil, fmt.Errorf("invalid source kind %q", scope.SourceKind)
			}
			adapter, ok := e.adapters[scope.SourceKind]
			if !ok {
				return nil, fmt.Errorf("source adapter %q is not registered", scope.SourceKind)
			}
			return []domain.SourceAdapter{adapter}, nil
		}
		selected := make([]domain.SourceAdapter, 0, len(e.order))
		for _, kind := range e.order {
			selected = append(selected, e.adapters[kind])
		}
		return selected, nil

	default:
		return nil, fmt.Errorf("invalid extract scope kind %q", scope.Kind)
	}
}

func (e *Engine) loadMissingIDs(ctx context.Context) (map[domain.SessionID]struct{}, error) {
	missingOnly := true
	summaries, err := e.archive.List(ctx, domain.SessionFilter{SourceMissing: &missingOnly})
	if err != nil {
		return nil, err
	}
	if len(summaries) == 0 {
		return nil, nil
	}
	missing := make(map[domain.SessionID]struct{}, len(summaries))
	for i := range summaries {
		missing[summaries[i].ID] = struct{}{}
	}
	return missing, nil
}

func (e *Engine) archiveAttachments(
	ctx context.Context,
	sessionID domain.SessionID,
	refs []domain.RawAttachmentRef,
) ([]domain.SessionAttachment, []domain.MissingAttachmentWarning, error) {
	if len(refs) == 0 {
		return nil, nil, nil
	}
	attachments := make([]domain.SessionAttachment, 0, len(refs))
	var warnings []domain.MissingAttachmentWarning
	for _, ref := range refs {
		att, err := e.vault.Archive(ctx, ref)
		if err != nil {
			return nil, nil, err
		}
		attachments = append(attachments, att)
		if att.State.Kind == domain.AttachmentStateMissingOnSource {
			origPath := att.OriginalPath
			if origPath == "" && ref.Source.Kind == domain.AttachmentSourceLocalFile {
				origPath = ref.Source.Path
			}
			warnings = append(warnings, domain.MissingAttachmentWarning{
				SessionID:    sessionID,
				NodeID:       att.NodeID,
				OriginalPath: origPath,
				Reason:       att.State.Reason,
			})
		}
	}
	return attachments, warnings, nil
}

func (e *Engine) findOnlineCandidate(
	ctx context.Context,
	adapter domain.SourceAdapter,
	existing *domain.Session,
	cfg domain.SourceConfig,
) (domain.DiscoveredCandidate, bool, error) {
	probes := []domain.ExtractScope{
		domain.TargetedPathScope(existing.SourceKind, string(existing.ScopeKey)),
		domain.BySourceScope(existing.SourceKind),
	}
	for _, scope := range probes {
		scopes, err := adapter.Discover(ctx, scope, cfg)
		if err != nil {
			if isContextErr(err) {
				return domain.DiscoveredCandidate{}, false, err
			}
			continue
		}
		if cand, ok := matchCandidate(scopes, existing); ok {
			return cand, true, nil
		}
	}
	return domain.DiscoveredCandidate{}, false, nil
}

func matchCandidate(scopes []domain.ScopeDiscovery, existing *domain.Session) (domain.DiscoveredCandidate, bool) {
	for _, sd := range scopes {
		for _, cand := range sd.Candidates {
			if cand.Locator.SourceKind == existing.SourceKind &&
				cand.Locator.ScopeKey == existing.ScopeKey &&
				cand.RawSessionID == existing.RawSessionID {
				return cand, true
			}
		}
	}
	return domain.DiscoveredCandidate{}, false
}

func discoverFailurePath(scope domain.ExtractScope, kind domain.SourceKind) string {
	if scope.Path != "" {
		return scope.Path
	}
	return string(kind)
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
