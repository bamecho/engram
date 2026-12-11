package domain

import (
	"context"
	"strings"
	"time"
)

type SourceLocator struct {
	SourceKind SourceKind `json:"source_kind"`
	ScopeKey   ScopeKey   `json:"scope_key"`
	SourcePath string     `json:"source_path"`
}

type DiscoveredCandidate struct {
	Locator          SourceLocator  `json:"locator"`
	RawSessionID     RawSessionID   `json:"raw_session_id"`
	QuickFingerprint ContentHash    `json:"quick_fingerprint"`
	Fidelity         SourceFidelity `json:"fidelity"`
}

type InventoryStatusKind string

const (
	InventoryComplete   InventoryStatusKind = "complete"
	InventoryIncomplete InventoryStatusKind = "incomplete"
)

type InventoryStatus struct {
	Kind   InventoryStatusKind `json:"kind"`
	Reason string              `json:"reason,omitempty"`
}

func CompleteInventory() InventoryStatus {
	return InventoryStatus{Kind: InventoryComplete}
}

func IncompleteInventory(reason string) InventoryStatus {
	return InventoryStatus{Kind: InventoryIncomplete, Reason: reason}
}

func (s InventoryStatus) Valid() bool {
	switch s.Kind {
	case InventoryComplete:
		return s.Reason == ""
	case InventoryIncomplete:
		return strings.TrimSpace(s.Reason) != ""
	default:
		return false
	}
}

type ScopeDiscovery struct {
	SourceKind  SourceKind            `json:"source_kind"`
	ScopeKey    ScopeKey              `json:"scope_key"`
	Status      InventoryStatus       `json:"status"`
	Candidates  []DiscoveredCandidate `json:"candidates,omitempty"`
	FailedItems []FailedItem          `json:"failed_items,omitempty"`
}

type ExtractedSessionDraft struct {
	Locator           SourceLocator      `json:"locator"`
	RawSessionID      RawSessionID       `json:"raw_session_id"`
	Title             string             `json:"title,omitempty"`
	ProjectDir        string             `json:"project_dir,omitempty"`
	StartedAt         time.Time          `json:"started_at"`
	EndedAt           *time.Time         `json:"ended_at,omitempty"`
	TerminalStatus    TerminalStatus     `json:"terminal_status"`
	Identity          SessionIdentity    `json:"identity"`
	Origin            SessionOrigin      `json:"origin"`
	Mode              SessionMode        `json:"mode"`
	RootNodeID        NodeID             `json:"root_node_id"`
	ActiveHeadID      NodeID             `json:"active_head_id"`
	Nodes             []Node             `json:"nodes"`
	RawAttachments    []RawAttachmentRef `json:"raw_attachments,omitempty"`
	Bookmarks         []NodeBookmark     `json:"bookmarks,omitempty"`
	Fingerprint       ContentHash        `json:"fingerprint"`
	Fidelity          SourceFidelity     `json:"fidelity"`
	Cursor            OpaqueCursor       `json:"cursor,omitempty"`
	HadIncompleteTail bool               `json:"had_incomplete_tail"`
}

type SessionDraft struct {
	Draft       ExtractedSessionDraft `json:"draft"`
	Attachments []SessionAttachment   `json:"attachments,omitempty"`
}

type SourceConfig struct {
	CustomRoots      map[SourceKind][]string `json:"custom_roots,omitempty"`
	ExcludedProjects []string                `json:"excluded_projects,omitempty"`
}

type ExtractScopeKind string

const (
	ExtractScopeAllConfigured ExtractScopeKind = "all_configured"
	ExtractScopeBySource      ExtractScopeKind = "by_source"
	ExtractScopeTargetedPath  ExtractScopeKind = "targeted_path"
)

type ExtractScope struct {
	Kind       ExtractScopeKind `json:"kind"`
	SourceKind SourceKind       `json:"source_kind,omitempty"`
	Path       string           `json:"path,omitempty"`
}

func AllConfiguredScope() ExtractScope {
	return ExtractScope{Kind: ExtractScopeAllConfigured}
}

func BySourceScope(kind SourceKind) ExtractScope {
	return ExtractScope{Kind: ExtractScopeBySource, SourceKind: kind}
}

func TargetedPathScope(kind SourceKind, path string) ExtractScope {
	return ExtractScope{Kind: ExtractScopeTargetedPath, SourceKind: kind, Path: path}
}

type UpsertSessionCommand struct {
	SessionDraft SessionDraft
	Force        bool
}

type ExtractCommand struct {
	Scope  ExtractScope
	Config SourceConfig
	Force  bool
}

type ForceReextractCommand struct {
	SessionID SessionID
	Config    SourceConfig
}

type FailedItem struct {
	SourcePath   string       `json:"source_path"`
	RawSessionID RawSessionID `json:"raw_session_id,omitempty"`
	Reason       string       `json:"reason"`
}

type MissingAttachmentWarning struct {
	SessionID    SessionID `json:"session_id"`
	NodeID       NodeID    `json:"node_id"`
	OriginalPath string    `json:"original_path,omitempty"`
	Reason       string    `json:"reason"`
}

type ExtractReport struct {
	Added         int                        `json:"added"`
	Updated       int                        `json:"updated"`
	Skipped       int                        `json:"skipped"`
	Ignored       int                        `json:"ignored"`
	MarkedMissing int                        `json:"marked_missing"`
	Failed        []FailedItem               `json:"failed,omitempty"`
	Warnings      []MissingAttachmentWarning `json:"warnings,omitempty"`
}

type UpsertOutcomeKind string

const (
	UpsertOutcomeAdded   UpsertOutcomeKind = "added"
	UpsertOutcomeUpdated UpsertOutcomeKind = "updated"
	UpsertOutcomeRebuilt UpsertOutcomeKind = "rebuilt"
	UpsertOutcomeSkipped UpsertOutcomeKind = "skipped"
)

type UpsertOutcome struct {
	Kind          UpsertOutcomeKind `json:"kind"`
	SessionID     SessionID         `json:"session_id,omitempty"`
	AppendedNodes int               `json:"appended_nodes,omitempty"`
}

type SourceParseOutcomeKind string

const (
	SourceParseOutcomeDraft      SourceParseOutcomeKind = "draft"
	SourceParseOutcomeEmptyShell SourceParseOutcomeKind = "empty_shell"
	SourceParseOutcomeUnchanged  SourceParseOutcomeKind = "unchanged"
)

type SourceParseOutcome struct {
	Kind  SourceParseOutcomeKind `json:"kind"`
	Draft *ExtractedSessionDraft `json:"draft,omitempty"`
}

type DeleteSessionCommand struct {
	SessionID      SessionID
	SubagentPolicy SubagentDeletePolicy
	PruneOrphans   bool
}

type DeleteSessionOutcome struct {
	DeletedSessionIDs  []SessionID `json:"deleted_session_ids,omitempty"`
	DetachedChildIDs   []SessionID `json:"detached_child_ids,omitempty"`
	ReclaimedBlobCount int         `json:"reclaimed_blob_count"`
}

type PruneOutcome struct {
	ReclaimedBlobCount int   `json:"reclaimed_blob_count"`
	ReclaimedBytes     int64 `json:"reclaimed_bytes"`
}

type SessionFilter struct {
	SourceKind            *SourceKind  `json:"source_kind,omitempty"`
	Mode                  *SessionMode `json:"mode,omitempty"`
	ProjectDir            string       `json:"project_dir,omitempty"`
	From                  *time.Time   `json:"from,omitempty"`
	To                    *time.Time   `json:"to,omitempty"`
	TitleQuery            string       `json:"title_query,omitempty"`
	HasSubagents          *bool        `json:"has_subagents,omitempty"`
	HasCompactions        *bool        `json:"has_compactions,omitempty"`
	HasMissingAttachments *bool        `json:"has_missing_attachments,omitempty"`
	SourceMissing         *bool        `json:"source_missing,omitempty"`
}

type SessionSummary struct {
	ID                     SessionID      `json:"id"`
	SourceKind             SourceKind     `json:"source_kind"`
	Title                  string         `json:"title,omitempty"`
	ProjectDir             string         `json:"project_dir,omitempty"`
	StartedAt              time.Time      `json:"started_at"`
	EndedAt                *time.Time     `json:"ended_at,omitempty"`
	TerminalStatus         TerminalStatus `json:"terminal_status"`
	SourceStatus           SourceStatus   `json:"source_status"`
	Mode                   SessionMode    `json:"mode"`
	IsSubagent             bool           `json:"is_subagent"`
	ChildSubagentCount     int            `json:"child_subagent_count"`
	CompactionCount        int            `json:"compaction_count"`
	MissingAttachmentCount int            `json:"missing_attachment_count"`
}

type ViewModeKind string

const (
	ViewModeFullTimeline ViewModeKind = "full_timeline"
	ViewModeModelContext ViewModeKind = "model_context"
)

type ViewMode struct {
	Kind          ViewModeKind `json:"kind"`
	IncludeHidden bool         `json:"include_hidden,omitempty"`
	TargetHeadID  NodeID       `json:"target_head_id,omitempty"`
}

func FullTimelineView(includeHidden bool, targetHeadID NodeID) ViewMode {
	return ViewMode{
		Kind:          ViewModeFullTimeline,
		IncludeHidden: includeHidden,
		TargetHeadID:  targetHeadID,
	}
}

func ModelContextView(targetHeadID NodeID) ViewMode {
	return ViewMode{
		Kind:         ViewModeModelContext,
		TargetHeadID: targetHeadID,
	}
}

type InspectQuery struct {
	SessionID SessionID `json:"session_id"`
	Mode      ViewMode  `json:"mode"`
}

type ParentLinkStatusKind string

const (
	ParentLinkNotSubagent ParentLinkStatusKind = "not_subagent"
	ParentLinkLinked      ParentLinkStatusKind = "linked"
	ParentLinkMissing     ParentLinkStatusKind = "parent_missing"
)

type ParentLinkStatus struct {
	Kind             ParentLinkStatusKind `json:"kind"`
	ParentID         SessionID            `json:"parent_id,omitempty"`
	ExpectedParentID SessionID            `json:"expected_parent_id,omitempty"`
}

func NotSubagentParentStatus() ParentLinkStatus {
	return ParentLinkStatus{Kind: ParentLinkNotSubagent}
}

func LinkedParentStatus(parentID SessionID) ParentLinkStatus {
	return ParentLinkStatus{Kind: ParentLinkLinked, ParentID: parentID}
}

func MissingParentStatus(expectedParentID SessionID) ParentLinkStatus {
	return ParentLinkStatus{Kind: ParentLinkMissing, ExpectedParentID: expectedParentID}
}

type ProjectedItemKind string

const (
	ProjectedItemOriginalNode      ProjectedItemKind = "original_node"
	ProjectedItemEditedNode        ProjectedItemKind = "edited_node"
	ProjectedItemCompactionSummary ProjectedItemKind = "compaction_summary"
)

type ProjectedItem struct {
	Kind            ProjectedItemKind `json:"kind"`
	Node            *Node             `json:"node,omitempty"`
	NodeID          NodeID            `json:"node_id,omitempty"`
	Content         string            `json:"content,omitempty"`
	Summary         string            `json:"summary,omitempty"`
	FirstKeptNodeID NodeID            `json:"first_kept_node_id,omitempty"`
}

func OriginalNodeItem(node Node) ProjectedItem {
	return ProjectedItem{Kind: ProjectedItemOriginalNode, Node: &node, NodeID: node.ID}
}

func EditedNodeItem(nodeID NodeID, content string) ProjectedItem {
	return ProjectedItem{Kind: ProjectedItemEditedNode, NodeID: nodeID, Content: content}
}

func CompactionSummaryItem(nodeID NodeID, summary string, firstKeptNodeID NodeID) ProjectedItem {
	return ProjectedItem{
		Kind:            ProjectedItemCompactionSummary,
		NodeID:          nodeID,
		Summary:         summary,
		FirstKeptNodeID: firstKeptNodeID,
	}
}

type BranchPoint struct {
	ForkNodeID    NodeID   `json:"fork_node_id"`
	BranchHeadIDs []NodeID `json:"branch_head_ids"`
}

type SessionUsageSummary struct {
	ActiveBranch         TokenUsage `json:"active_branch"`
	FullTree             TokenUsage `json:"full_tree"`
	SubagentsRollup      TokenUsage `json:"subagents_rollup"`
	MissingSubagentCount int        `json:"missing_subagent_count"`
}

type InspectView struct {
	Session        SessionSummary      `json:"session"`
	ParentStatus   ParentLinkStatus    `json:"parent_status"`
	ChildSubagents []SessionSummary    `json:"child_subagents,omitempty"`
	Items          []ProjectedItem     `json:"items,omitempty"`
	BranchPoints   []BranchPoint       `json:"branch_points,omitempty"`
	Attachments    []SessionAttachment `json:"attachments,omitempty"`
	Usage          SessionUsageSummary `json:"usage"`
}

type SourceAdapter interface {
	Kind() SourceKind
	Discover(ctx context.Context, scope ExtractScope, cfg SourceConfig) ([]ScopeDiscovery, error)
	Parse(ctx context.Context, candidate DiscoveredCandidate, prev *SyncState) (SourceParseOutcome, error)
}

type AttachmentVault interface {
	Archive(ctx context.Context, ref RawAttachmentRef) (SessionAttachment, error)
	Read(ctx context.Context, hash ContentHash) ([]byte, error)
	PruneOrphans(ctx context.Context, activeHashes map[ContentHash]struct{}) (PruneOutcome, error)
}

type SessionArchive interface {
	Upsert(ctx context.Context, cmd UpsertSessionCommand) (UpsertOutcome, error)
	Get(ctx context.Context, id SessionID) (*Session, error)
	List(ctx context.Context, filter SessionFilter) ([]SessionSummary, error)
	FindChildren(ctx context.Context, parentID SessionID) ([]SessionSummary, error)
	MarkMissingOutside(ctx context.Context, sourceKind SourceKind, scopeKey ScopeKey, onlineIDs map[SessionID]struct{}) (int, error)
	Delete(ctx context.Context, cmd DeleteSessionCommand) (DeleteSessionOutcome, error)
	PruneOrphans(ctx context.Context) (PruneOutcome, error)
	GetSyncState(ctx context.Context, id SessionID) (*SyncState, error)
}

type IngestionEngine interface {
	Extract(ctx context.Context, cmd ExtractCommand) (ExtractReport, error)
	ForceReextract(ctx context.Context, cmd ForceReextractCommand) (UpsertOutcome, error)
}

type SessionProjector interface {
	List(ctx context.Context, filter SessionFilter) ([]SessionSummary, error)
	Inspect(ctx context.Context, query InspectQuery) (*InspectView, error)
}
