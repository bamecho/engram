package projector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bamecho/engram/internal/domain"
)

type Projector struct {
	archive domain.SessionArchive
}

var _ domain.SessionProjector = (*Projector)(nil)

func New(archive domain.SessionArchive) *Projector {
	return &Projector{archive: archive}
}

func (p *Projector) List(ctx context.Context, filter domain.SessionFilter) ([]domain.SessionSummary, error) {
	if p == nil || p.archive == nil {
		return nil, fmt.Errorf("session archive is nil")
	}
	return p.archive.List(ctx, filter)
}

func (p *Projector) Inspect(ctx context.Context, query domain.InspectQuery) (*domain.InspectView, error) {
	if p == nil || p.archive == nil {
		return nil, fmt.Errorf("session archive is nil")
	}

	modeKind := query.Mode.Kind
	if modeKind == "" {
		modeKind = domain.ViewModeFullTimeline
	}
	if modeKind != domain.ViewModeFullTimeline && modeKind != domain.ViewModeModelContext {
		return nil, fmt.Errorf("unsupported view mode %q", modeKind)
	}

	session, err := p.archive.Get(ctx, query.SessionID)
	if err != nil {
		return nil, err
	}

	headID := query.Mode.TargetHeadID
	if headID == "" {
		headID = session.ActiveHeadID
	}
	path, ok := session.PathTo(headID)
	if !ok {
		return nil, domain.ErrTargetHeadNotFound
	}

	var items []domain.ProjectedItem
	switch modeKind {
	case domain.ViewModeFullTimeline:
		items = projectFullTimeline(path, query.Mode.IncludeHidden)
	case domain.ViewModeModelContext:
		items = projectModelContext(path)
	}

	parentStatus, err := p.resolveParentStatus(ctx, session)
	if err != nil {
		return nil, err
	}

	childSubagents, err := p.archive.FindChildren(ctx, session.ID)
	if err != nil {
		return nil, err
	}

	// Usage.ActiveBranch always measures root -> session.ActiveHeadID even when
	// inspecting a side branch via TargetHeadID.
	activePath := path
	if headID != session.ActiveHeadID {
		activePath = session.ActivePath()
	}

	fullTreeUsage, compactionCount := sumTreeUsageAndCompactions(session.Nodes)
	subagentsRollup, missingSubagentCount, err := p.rollupSubagentUsage(ctx, session.ID, childSubagents)
	if err != nil {
		return nil, err
	}

	var attachments []domain.SessionAttachment
	if len(session.Attachments) > 0 {
		attachments = make([]domain.SessionAttachment, len(session.Attachments))
		copy(attachments, session.Attachments)
	}

	return &domain.InspectView{
		Session:        buildSessionSummary(session, len(childSubagents), compactionCount),
		ParentStatus:   parentStatus,
		ChildSubagents: childSubagents,
		Items:          items,
		BranchPoints:   session.BranchPoints(),
		Attachments:    attachments,
		Usage: domain.SessionUsageSummary{
			ActiveBranch:         sumNodesUsage(activePath),
			FullTree:             fullTreeUsage,
			SubagentsRollup:      subagentsRollup,
			MissingSubagentCount: missingSubagentCount,
		},
	}, nil
}

func projectFullTimeline(path []domain.Node, includeHidden bool) []domain.ProjectedItem {
	items := make([]domain.ProjectedItem, 0, len(path))
	for i := range path {
		node := path[i]
		if !includeHidden && node.Visibility == domain.VisibilityHidden {
			continue
		}
		items = append(items, domain.OriginalNodeItem(node))
	}
	return items
}

func projectModelContext(path []domain.Node) []domain.ProjectedItem {
	lastCompactIdx := -1
	for i := len(path) - 1; i >= 0; i-- {
		if _, ok := path[i].Payload.(*domain.CompactPayload); ok {
			lastCompactIdx = i
			break
		}
	}

	items := make([]domain.ProjectedItem, 0, len(path))
	var posByNodeID map[domain.NodeID]int
	hasOmitted := false

	emit := func(item domain.ProjectedItem) {
		if posByNodeID != nil {
			posByNodeID[item.NodeID] = len(items)
		}
		items = append(items, item)
	}

	applyEdit := func(edit *domain.ContextEditPayload) {
		if posByNodeID == nil {
			posByNodeID = make(map[domain.NodeID]int, len(items))
			for idx := range items {
				if items[idx].Kind != "" {
					posByNodeID[items[idx].NodeID] = idx
				}
			}
		}
		idx, ok := posByNodeID[edit.TargetNodeID]
		if !ok {
			return
		}
		switch edit.Operation.Kind {
		case domain.EditOperationOmit:
			items[idx] = domain.ProjectedItem{}
			delete(posByNodeID, edit.TargetNodeID)
			hasOmitted = true
		case domain.EditOperationReplace:
			items[idx] = domain.EditedNodeItem(edit.TargetNodeID, edit.Operation.Content)
		}
	}

	processRange := func(nodes []domain.Node) {
		for i := range nodes {
			node := nodes[i]
			if edit, ok := node.Payload.(*domain.ContextEditPayload); ok {
				applyEdit(edit)
				continue
			}
			if !node.InModelContext {
				continue
			}
			if cp, ok := node.Payload.(*domain.CompactPayload); ok {
				emit(domain.CompactionSummaryItem(node.ID, cp.Summary, cp.FirstKeptNodeID))
				continue
			}
			emit(domain.OriginalNodeItem(node))
		}
	}

	if lastCompactIdx >= 0 {
		compactNode := path[lastCompactIdx]
		cp := compactNode.Payload.(*domain.CompactPayload)
		emit(domain.CompactionSummaryItem(compactNode.ID, cp.Summary, cp.FirstKeptNodeID))

		if cp.FirstKeptNodeID != compactNode.ID {
			keptIdx := -1
			for i := 0; i <= lastCompactIdx; i++ {
				if path[i].ID == cp.FirstKeptNodeID {
					keptIdx = i
					break
				}
			}
			if keptIdx >= 0 && keptIdx < lastCompactIdx {
				processRange(path[keptIdx:lastCompactIdx])
			}
		}
		processRange(path[lastCompactIdx+1:])
	} else {
		processRange(path)
	}

	if hasOmitted {
		compacted := items[:0]
		for i := range items {
			if items[i].Kind != "" {
				compacted = append(compacted, items[i])
			}
		}
		clear(items[len(compacted):])
		items = compacted
	}

	return items
}

func (p *Projector) resolveParentStatus(ctx context.Context, session *domain.Session) (domain.ParentLinkStatus, error) {
	if !session.Identity.IsSubagent() {
		return domain.NotSubagentParentStatus(), nil
	}
	parentID := session.Identity.ParentSessionID
	_, err := p.archive.GetSyncState(ctx, parentID)
	if err == nil {
		return domain.LinkedParentStatus(parentID), nil
	}
	if errors.Is(err, domain.ErrSessionNotFound) {
		return domain.MissingParentStatus(parentID), nil
	}
	return domain.ParentLinkStatus{}, err
}

func (p *Projector) rollupSubagentUsage(
	ctx context.Context,
	rootSessionID domain.SessionID,
	directChildren []domain.SessionSummary,
) (domain.TokenUsage, int, error) {
	if len(directChildren) == 0 {
		return domain.TokenUsage{}, 0, nil
	}

	visited := make(map[domain.SessionID]struct{}, len(directChildren)+1)
	visited[rootSessionID] = struct{}{}

	queue := make([]domain.SessionID, 0, len(directChildren))
	for i := range directChildren {
		id := directChildren[i].ID
		if _, seen := visited[id]; seen {
			continue
		}
		visited[id] = struct{}{}
		queue = append(queue, id)
	}

	var (
		rollup       domain.TokenUsage
		missingCount int
	)

	for len(queue) > 0 {
		childID := queue[0]
		queue = queue[1:]

		childSession, err := p.archive.Get(ctx, childID)
		if errors.Is(err, domain.ErrSessionNotFound) {
			missingCount++
			continue
		}
		if err != nil {
			return domain.TokenUsage{}, 0, err
		}

		rollup = rollup.Add(sumNodesUsage(childSession.Nodes))

		grandChildren, err := p.archive.FindChildren(ctx, childID)
		if err != nil {
			return domain.TokenUsage{}, 0, err
		}
		for i := range grandChildren {
			gcID := grandChildren[i].ID
			if _, seen := visited[gcID]; seen {
				continue
			}
			visited[gcID] = struct{}{}
			queue = append(queue, gcID)
		}
	}

	return rollup, missingCount, nil
}

func buildSessionSummary(session *domain.Session, childSubagentCount, compactionCount int) domain.SessionSummary {
	var endedAt *time.Time
	if session.EndedAt != nil {
		t := *session.EndedAt
		endedAt = &t
	}
	missingAttachments := 0
	for i := range session.Attachments {
		if session.Attachments[i].State.Kind == domain.AttachmentStateMissingOnSource {
			missingAttachments++
		}
	}
	return domain.SessionSummary{
		ID:                     session.ID,
		SourceKind:             session.SourceKind,
		Title:                  session.Title,
		ProjectDir:             session.ProjectDir,
		StartedAt:              session.StartedAt,
		EndedAt:                endedAt,
		TerminalStatus:         session.TerminalStatus,
		SourceStatus:           session.SourceStatus,
		Mode:                   session.Mode,
		IsSubagent:             session.Identity.IsSubagent(),
		ChildSubagentCount:     childSubagentCount,
		CompactionCount:        compactionCount,
		MissingAttachmentCount: missingAttachments,
	}
}

func sumTreeUsageAndCompactions(nodes []domain.Node) (domain.TokenUsage, int) {
	var (
		total           domain.TokenUsage
		compactionCount int
	)
	for i := range nodes {
		if _, ok := nodes[i].Payload.(*domain.CompactPayload); ok {
			compactionCount++
		}
		if u := nodeTokenUsage(nodes[i].Payload); u != nil {
			total = total.Add(*u)
		}
	}
	return total, compactionCount
}

func sumNodesUsage(nodes []domain.Node) domain.TokenUsage {
	var total domain.TokenUsage
	for i := range nodes {
		if u := nodeTokenUsage(nodes[i].Payload); u != nil {
			total = total.Add(*u)
		}
	}
	return total
}

func nodeTokenUsage(payload domain.NodePayload) *domain.TokenUsage {
	switch p := payload.(type) {
	case *domain.AssistantPayload:
		return p.Usage
	case *domain.ToolResultPayload:
		return p.NestedUsage
	case *domain.CompactPayload:
		return p.Usage
	case *domain.BranchSummaryPayload:
		return p.Usage
	case *domain.SystemPayload:
		return p.Usage
	default:
		return nil
	}
}
