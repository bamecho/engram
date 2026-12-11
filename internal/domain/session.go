package domain

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

type SessionIdentityKind string

const (
	SessionIdentityPrimary  SessionIdentityKind = "primary"
	SessionIdentitySubagent SessionIdentityKind = "subagent"
)

type SessionIdentity struct {
	Kind             SessionIdentityKind `json:"kind"`
	ParentSessionID  SessionID           `json:"parent_session_id,omitempty"`
	ParentRawID      RawSessionID        `json:"parent_raw_id,omitempty"`
	ParentToolCallID ToolCallID          `json:"parent_tool_call_id,omitempty"`
}

func PrimaryIdentity() SessionIdentity {
	return SessionIdentity{Kind: SessionIdentityPrimary}
}

func SubagentIdentity(parentSessionID SessionID, parentRawID RawSessionID, parentToolCallID ToolCallID) SessionIdentity {
	return SessionIdentity{
		Kind:             SessionIdentitySubagent,
		ParentSessionID:  parentSessionID,
		ParentRawID:      parentRawID,
		ParentToolCallID: parentToolCallID,
	}
}

func (i SessionIdentity) IsSubagent() bool {
	return i.Kind == SessionIdentitySubagent
}

func (i SessionIdentity) Validate() error {
	switch i.Kind {
	case SessionIdentityPrimary:
		if i.ParentSessionID != "" || i.ParentRawID != "" || i.ParentToolCallID != "" {
			return fmt.Errorf("primary identity must not specify parent fields")
		}
		return nil
	case SessionIdentitySubagent:
		if i.ParentSessionID == "" {
			return fmt.Errorf("subagent identity requires parent_session_id")
		}
		if i.ParentRawID == "" {
			return fmt.Errorf("subagent identity requires parent_raw_id")
		}
		return nil
	default:
		return fmt.Errorf("invalid session identity kind %q", i.Kind)
	}
}

type SessionOriginKind string

const (
	SessionOriginDirect        SessionOriginKind = "direct"
	SessionOriginForkedFrom    SessionOriginKind = "forked_from"
	SessionOriginHandedOffFrom SessionOriginKind = "handed_off_from"
)

type SessionOrigin struct {
	Kind            SessionOriginKind `json:"kind"`
	SourceSessionID SessionID         `json:"source_session_id,omitempty"`
	SourceNodeID    NodeID            `json:"source_node_id,omitempty"`
}

func DirectOrigin() SessionOrigin {
	return SessionOrigin{Kind: SessionOriginDirect}
}

func ForkedFromOrigin(sourceSessionID SessionID, sourceNodeID NodeID) SessionOrigin {
	return SessionOrigin{
		Kind:            SessionOriginForkedFrom,
		SourceSessionID: sourceSessionID,
		SourceNodeID:    sourceNodeID,
	}
}

func HandedOffFromOrigin(sourceSessionID SessionID) SessionOrigin {
	return SessionOrigin{
		Kind:            SessionOriginHandedOffFrom,
		SourceSessionID: sourceSessionID,
	}
}

func (o SessionOrigin) Validate() error {
	switch o.Kind {
	case SessionOriginDirect:
		if o.SourceSessionID != "" || o.SourceNodeID != "" {
			return fmt.Errorf("direct origin must not specify source fields")
		}
		return nil
	case SessionOriginForkedFrom:
		if o.SourceSessionID == "" {
			return fmt.Errorf("forked_from origin requires source_session_id")
		}
		return nil
	case SessionOriginHandedOffFrom:
		if o.SourceSessionID == "" {
			return fmt.Errorf("handed_off_from origin requires source_session_id")
		}
		if o.SourceNodeID != "" {
			return fmt.Errorf("handed_off_from origin must not specify source_node_id")
		}
		return nil
	default:
		return fmt.Errorf("invalid session origin kind %q", o.Kind)
	}
}

type SyncState struct {
	Fingerprint  ContentHash    `json:"fingerprint"`
	Fidelity     SourceFidelity `json:"fidelity"`
	Cursor       OpaqueCursor   `json:"cursor,omitempty"`
	LastSyncedAt time.Time      `json:"last_synced_at"`
}

type UserInputKind string

const (
	UserInputPrompt        UserInputKind = "prompt"
	UserInputDirectCommand UserInputKind = "direct_command"
)

type UserInput struct {
	Kind     UserInputKind `json:"kind"`
	Text     string        `json:"text,omitempty"`
	Command  string        `json:"command,omitempty"`
	Output   string        `json:"output,omitempty"`
	ExitCode *int          `json:"exit_code,omitempty"`
}

func PromptInput(text string) UserInput {
	return UserInput{Kind: UserInputPrompt, Text: text}
}

func DirectCommandInput(command, output string, exitCode *int) UserInput {
	return UserInput{
		Kind:     UserInputDirectCommand,
		Command:  command,
		Output:   output,
		ExitCode: exitCode,
	}
}

func (u UserInput) Validate() error {
	switch u.Kind {
	case UserInputPrompt:
		if u.Command != "" || u.Output != "" || u.ExitCode != nil {
			return fmt.Errorf("prompt user input must not specify direct_command fields")
		}
		return nil
	case UserInputDirectCommand:
		if u.Command == "" {
			return fmt.Errorf("direct_command user input requires command")
		}
		if u.Text != "" {
			return fmt.Errorf("direct_command user input must not specify prompt text")
		}
		return nil
	default:
		return fmt.Errorf("invalid user input kind %q", u.Kind)
	}
}

type AssistantBlockKind string

const (
	AssistantBlockThinking AssistantBlockKind = "thinking"
	AssistantBlockText     AssistantBlockKind = "text"
	AssistantBlockToolCall AssistantBlockKind = "tool_call"
)

type AssistantBlock struct {
	Kind         AssistantBlockKind `json:"kind"`
	Text         string             `json:"text,omitempty"`
	CallID       ToolCallID         `json:"call_id,omitempty"`
	ToolName     string             `json:"tool_name,omitempty"`
	ArgumentsRaw string             `json:"arguments_raw,omitempty"`
}

func ThinkingBlock(text string) AssistantBlock {
	return AssistantBlock{Kind: AssistantBlockThinking, Text: text}
}

func TextBlock(text string) AssistantBlock {
	return AssistantBlock{Kind: AssistantBlockText, Text: text}
}

func ToolCallBlock(callID ToolCallID, toolName, argumentsRaw string) AssistantBlock {
	return AssistantBlock{
		Kind:         AssistantBlockToolCall,
		CallID:       callID,
		ToolName:     toolName,
		ArgumentsRaw: argumentsRaw,
	}
}

func (b AssistantBlock) Validate() error {
	switch b.Kind {
	case AssistantBlockThinking, AssistantBlockText:
		if b.CallID != "" || b.ToolName != "" || b.ArgumentsRaw != "" {
			return fmt.Errorf("%s assistant block must not specify tool_call fields", b.Kind)
		}
		return nil
	case AssistantBlockToolCall:
		if b.CallID == "" {
			return fmt.Errorf("tool_call assistant block requires call_id")
		}
		if b.ToolName == "" {
			return fmt.Errorf("tool_call assistant block requires tool_name")
		}
		if b.Text != "" {
			return fmt.Errorf("tool_call assistant block must not specify text")
		}
		return nil
	default:
		return fmt.Errorf("invalid assistant block kind %q", b.Kind)
	}
}

type ToolOutcomeKind string

const (
	ToolOutcomeSucceeded ToolOutcomeKind = "succeeded"
	ToolOutcomeFailed    ToolOutcomeKind = "failed"
)

type ToolOutcome struct {
	Kind         ToolOutcomeKind `json:"kind"`
	ErrorSummary string          `json:"error_summary,omitempty"`
}

func ToolSucceeded() ToolOutcome {
	return ToolOutcome{Kind: ToolOutcomeSucceeded}
}

func ToolFailed(errorSummary string) ToolOutcome {
	return ToolOutcome{Kind: ToolOutcomeFailed, ErrorSummary: errorSummary}
}

func (o ToolOutcome) Validate() error {
	switch o.Kind {
	case ToolOutcomeSucceeded:
		if o.ErrorSummary != "" {
			return fmt.Errorf("succeeded tool outcome must not specify error_summary")
		}
		return nil
	case ToolOutcomeFailed:
		return nil
	default:
		return fmt.Errorf("invalid tool outcome kind %q", o.Kind)
	}
}

type EditOperationKind string

const (
	EditOperationOmit    EditOperationKind = "omit"
	EditOperationReplace EditOperationKind = "replace"
)

type EditOperation struct {
	Kind    EditOperationKind `json:"kind"`
	Content string            `json:"content,omitempty"`
}

func OmitEdit() EditOperation {
	return EditOperation{Kind: EditOperationOmit}
}

func ReplaceEdit(content string) EditOperation {
	return EditOperation{Kind: EditOperationReplace, Content: content}
}

func (o EditOperation) Validate() error {
	switch o.Kind {
	case EditOperationOmit:
		if o.Content != "" {
			return fmt.Errorf("omit edit operation must not specify content")
		}
		return nil
	case EditOperationReplace:
		if o.Content == "" {
			return fmt.Errorf("replace edit operation requires non-empty content (use omit instead)")
		}
		return nil
	default:
		return fmt.Errorf("invalid edit operation kind %q", o.Kind)
	}
}

type NodePayloadKind string

const (
	NodePayloadUser          NodePayloadKind = "user"
	NodePayloadAssistant     NodePayloadKind = "assistant"
	NodePayloadToolResult    NodePayloadKind = "tool_result"
	NodePayloadCompact       NodePayloadKind = "compact"
	NodePayloadBranchSummary NodePayloadKind = "branch_summary"
	NodePayloadContextEdit   NodePayloadKind = "context_edit"
	NodePayloadSystem        NodePayloadKind = "system"
)

// NodePayload is a sealed interface implemented only by the 7 canonical payload
// pointer types (*UserPayload, *AssistantPayload, *ToolResultPayload,
// *CompactPayload, *BranchSummaryPayload, *ContextEditPayload, *SystemPayload).
type NodePayload interface {
	nodePayload()
	PayloadKind() NodePayloadKind
	Validate() error
}

type FileReference struct {
	Path      string    `json:"path,omitempty"`
	Filename  string    `json:"filename,omitempty"`
	MediaType MediaType `json:"media_type,omitempty"`
}

func (r FileReference) Validate() error {
	if strings.TrimSpace(r.Path) == "" && strings.TrimSpace(r.Filename) == "" {
		return fmt.Errorf("file reference requires path or filename")
	}
	return nil
}

type UserPayload struct {
	Input           UserInput       `json:"input"`
	AttachmentIDs   []AttachmentID  `json:"attachment_ids,omitempty"`
	ReferencedFiles []FileReference `json:"referenced_files,omitempty"`
}

func (*UserPayload) nodePayload()                 {}
func (*UserPayload) PayloadKind() NodePayloadKind { return NodePayloadUser }

func (p *UserPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("user payload is nil")
	}
	if err := p.Input.Validate(); err != nil {
		return err
	}
	for i := range p.ReferencedFiles {
		if err := p.ReferencedFiles[i].Validate(); err != nil {
			return fmt.Errorf("referenced_files[%d]: %w", i, err)
		}
	}
	return nil
}

type AssistantPayload struct {
	Blocks     []AssistantBlock `json:"blocks,omitempty"`
	Model      *ModelIdentity   `json:"model,omitempty"`
	StopReason *StopReason      `json:"stop_reason,omitempty"`
	DurationMs *int64           `json:"duration_ms,omitempty"`
	Usage      *TokenUsage      `json:"usage,omitempty"`
}

func (*AssistantPayload) nodePayload()                 {}
func (*AssistantPayload) PayloadKind() NodePayloadKind { return NodePayloadAssistant }

func (p *AssistantPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("assistant payload is nil")
	}
	for i, b := range p.Blocks {
		if err := b.Validate(); err != nil {
			return fmt.Errorf("assistant block[%d]: %w", i, err)
		}
	}
	if p.Model != nil && p.Model.ModelID == "" {
		return fmt.Errorf("assistant model requires model_id")
	}
	if p.StopReason != nil && !p.StopReason.Valid() {
		return fmt.Errorf("invalid assistant stop_reason %q", p.StopReason.Kind)
	}
	if p.DurationMs != nil && *p.DurationMs < 0 {
		return fmt.Errorf("assistant duration_ms must be non-negative")
	}
	if p.Usage != nil && !p.Usage.Valid() {
		return fmt.Errorf("assistant usage contains negative token count")
	}
	return nil
}

type ToolResultPayload struct {
	ToolCallID    ToolCallID     `json:"tool_call_id"`
	ToolName      string         `json:"tool_name,omitempty"`
	OutputText    string         `json:"output_text"`
	AttachmentIDs []AttachmentID `json:"attachment_ids,omitempty"`
	AffectedPaths []string       `json:"affected_paths,omitempty"`
	Outcome       ToolOutcome    `json:"outcome"`
	NestedUsage   *TokenUsage    `json:"nested_usage,omitempty"`
}

func (*ToolResultPayload) nodePayload()                 {}
func (*ToolResultPayload) PayloadKind() NodePayloadKind { return NodePayloadToolResult }

func (p *ToolResultPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("tool_result payload is nil")
	}
	if p.ToolCallID == "" {
		return fmt.Errorf("tool_result requires tool_call_id")
	}
	if err := p.Outcome.Validate(); err != nil {
		return err
	}
	if p.NestedUsage != nil && !p.NestedUsage.Valid() {
		return fmt.Errorf("tool_result nested_usage contains negative token count")
	}
	return nil
}

type CompactPayload struct {
	Summary         string      `json:"summary"`
	FirstKeptNodeID NodeID      `json:"first_kept_node_id"`
	Usage           *TokenUsage `json:"usage,omitempty"`
}

func (*CompactPayload) nodePayload()                 {}
func (*CompactPayload) PayloadKind() NodePayloadKind { return NodePayloadCompact }

func (p *CompactPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("compact payload is nil")
	}
	if p.FirstKeptNodeID == "" {
		return fmt.Errorf("compact payload requires first_kept_node_id")
	}
	if p.Usage != nil && !p.Usage.Valid() {
		return fmt.Errorf("compact usage contains negative token count")
	}
	return nil
}

type BranchSummaryPayload struct {
	Summary    string      `json:"summary"`
	FromNodeID NodeID      `json:"from_node_id"`
	Usage      *TokenUsage `json:"usage,omitempty"`
}

func (*BranchSummaryPayload) nodePayload()                 {}
func (*BranchSummaryPayload) PayloadKind() NodePayloadKind { return NodePayloadBranchSummary }

func (p *BranchSummaryPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("branch_summary payload is nil")
	}
	if p.FromNodeID == "" {
		return fmt.Errorf("branch_summary payload requires from_node_id")
	}
	if p.Usage != nil && !p.Usage.Valid() {
		return fmt.Errorf("branch_summary usage contains negative token count")
	}
	return nil
}

type ContextEditPayload struct {
	TargetNodeID NodeID        `json:"target_node_id"`
	Operation    EditOperation `json:"operation"`
}

func (*ContextEditPayload) nodePayload()                 {}
func (*ContextEditPayload) PayloadKind() NodePayloadKind { return NodePayloadContextEdit }

func (p *ContextEditPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("context_edit payload is nil")
	}
	if p.TargetNodeID == "" {
		return fmt.Errorf("context_edit payload requires target_node_id")
	}
	return p.Operation.Validate()
}

type SystemPayload struct {
	Kind    SystemEventKind `json:"kind"`
	Content string          `json:"content"`
	Usage   *TokenUsage     `json:"usage,omitempty"`
}

func (*SystemPayload) nodePayload()                 {}
func (*SystemPayload) PayloadKind() NodePayloadKind { return NodePayloadSystem }

func (p *SystemPayload) Validate() error {
	if p == nil {
		return fmt.Errorf("system payload is nil")
	}
	if !p.Kind.Valid() {
		return fmt.Errorf("invalid system event kind %q", p.Kind)
	}
	if p.Usage != nil && !p.Usage.Valid() {
		return fmt.Errorf("system usage contains negative token count")
	}
	return nil
}

func UnmarshalNodePayload(kind NodePayloadKind, raw []byte) (NodePayload, error) {
	var p NodePayload
	switch kind {
	case NodePayloadUser:
		p = new(UserPayload)
	case NodePayloadAssistant:
		p = new(AssistantPayload)
	case NodePayloadToolResult:
		p = new(ToolResultPayload)
	case NodePayloadCompact:
		p = new(CompactPayload)
	case NodePayloadBranchSummary:
		p = new(BranchSummaryPayload)
	case NodePayloadContextEdit:
		p = new(ContextEditPayload)
	case NodePayloadSystem:
		p = new(SystemPayload)
	default:
		return nil, fmt.Errorf("unknown node payload kind %q", kind)
	}
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

type Node struct {
	ID             NodeID           `json:"id"`
	ParentID       NodeID           `json:"parent_id,omitempty"`
	Ordinal        int              `json:"ordinal"`
	CreatedAt      *time.Time       `json:"created_at,omitempty"`
	ContextCues    *NodeContextCues `json:"context_cues,omitempty"`
	Visibility     Visibility       `json:"visibility"`
	InModelContext bool             `json:"in_model_context"`
	Payload        NodePayload      `json:"-"`
}

type nodeJSON struct {
	ID             NodeID           `json:"id"`
	ParentID       NodeID           `json:"parent_id,omitempty"`
	Ordinal        int              `json:"ordinal"`
	CreatedAt      *time.Time       `json:"created_at,omitempty"`
	ContextCues    *NodeContextCues `json:"context_cues,omitempty"`
	Visibility     Visibility       `json:"visibility"`
	InModelContext bool             `json:"in_model_context"`
	PayloadKind    NodePayloadKind  `json:"payload_kind"`
	Payload        json.RawMessage  `json:"payload"`
}

func (n Node) MarshalJSON() ([]byte, error) {
	if n.Payload == nil {
		return nil, fmt.Errorf("cannot marshal node %q with nil payload", n.ID)
	}
	raw, err := json.Marshal(n.Payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(nodeJSON{
		ID:             n.ID,
		ParentID:       n.ParentID,
		Ordinal:        n.Ordinal,
		CreatedAt:      n.CreatedAt,
		ContextCues:    n.ContextCues,
		Visibility:     n.Visibility,
		InModelContext: n.InModelContext,
		PayloadKind:    n.Payload.PayloadKind(),
		Payload:        raw,
	})
}

func (n *Node) UnmarshalJSON(data []byte) error {
	var wire nodeJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	payload, err := UnmarshalNodePayload(wire.PayloadKind, wire.Payload)
	if err != nil {
		return fmt.Errorf("node %q: %w", wire.ID, err)
	}
	n.ID = wire.ID
	n.ParentID = wire.ParentID
	n.Ordinal = wire.Ordinal
	n.CreatedAt = wire.CreatedAt
	n.ContextCues = wire.ContextCues
	n.Visibility = wire.Visibility
	n.InModelContext = wire.InModelContext
	n.Payload = payload
	return nil
}

type Session struct {
	ID             SessionID           `json:"id"`
	SourceKind     SourceKind          `json:"source_kind"`
	ScopeKey       ScopeKey            `json:"scope_key"`
	RawSessionID   RawSessionID        `json:"raw_session_id"`
	Title          string              `json:"title,omitempty"`
	ProjectDir     string              `json:"project_dir,omitempty"`
	StartedAt      time.Time           `json:"started_at"`
	EndedAt        *time.Time          `json:"ended_at,omitempty"`
	TerminalStatus TerminalStatus      `json:"terminal_status"`
	SourceStatus   SourceStatus        `json:"source_status"`
	Identity       SessionIdentity     `json:"identity"`
	Origin         SessionOrigin       `json:"origin"`
	Mode           SessionMode         `json:"mode"`
	RootNodeID     NodeID              `json:"root_node_id"`
	ActiveHeadID   NodeID              `json:"active_head_id"`
	Nodes          []Node              `json:"nodes"`
	Attachments    []SessionAttachment `json:"attachments,omitempty"`
	Bookmarks      []NodeBookmark      `json:"bookmarks,omitempty"`
	SyncState      SyncState           `json:"sync_state"`
}

func (s *Session) PathTo(headID NodeID) ([]Node, bool) {
	if s == nil || len(s.Nodes) == 0 || headID == "" {
		return nil, false
	}
	byID := make(map[NodeID]int, len(s.Nodes))
	for i := range s.Nodes {
		byID[s.Nodes[i].ID] = i
	}
	idx, ok := byID[headID]
	if !ok {
		return nil, false
	}
	seen := make(map[NodeID]struct{})
	var reversed []Node
	for {
		n := s.Nodes[idx]
		if _, dup := seen[n.ID]; dup {
			return nil, false
		}
		seen[n.ID] = struct{}{}
		reversed = append(reversed, n)
		if n.ParentID == "" {
			break
		}
		parentIdx, exists := byID[n.ParentID]
		if !exists {
			return nil, false
		}
		idx = parentIdx
	}
	for l, r := 0, len(reversed)-1; l < r; l, r = l+1, r-1 {
		reversed[l], reversed[r] = reversed[r], reversed[l]
	}
	return reversed, true
}

func (s *Session) ActivePath() []Node {
	if s == nil {
		return nil
	}
	path, ok := s.PathTo(s.ActiveHeadID)
	if !ok {
		return nil
	}
	return path
}

func (s *Session) orderedChildren() (rootIdx int, children [][]int, ok bool) {
	if s == nil || len(s.Nodes) == 0 {
		return -1, nil, false
	}
	n := len(s.Nodes)
	byID := make(map[NodeID]int, n)
	for i := range s.Nodes {
		byID[s.Nodes[i].ID] = i
	}
	rootIdx, ok = byID[s.RootNodeID]
	if !ok {
		return -1, nil, false
	}
	children = make([][]int, n)
	for i := range s.Nodes {
		pid := s.Nodes[i].ParentID
		if pid == "" {
			continue
		}
		pIdx, exists := byID[pid]
		if !exists {
			continue
		}
		children[pIdx] = append(children[pIdx], i)
	}
	for i := range children {
		if len(children[i]) > 1 {
			sort.Slice(children[i], func(a, b int) bool {
				na := s.Nodes[children[i][a]]
				nb := s.Nodes[children[i][b]]
				if na.Ordinal != nb.Ordinal {
					return na.Ordinal < nb.Ordinal
				}
				return na.ID < nb.ID
			})
		}
	}
	return rootIdx, children, true
}

func (s *Session) BranchLeaves() []NodeID {
	rootIdx, children, ok := s.orderedChildren()
	if !ok {
		return nil
	}
	visited := make([]bool, len(s.Nodes))
	var leaves []NodeID
	stack := []int{rootIdx}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		c := children[cur]
		if len(c) == 0 {
			leaves = append(leaves, s.Nodes[cur].ID)
			continue
		}
		for i := len(c) - 1; i >= 0; i-- {
			stack = append(stack, c[i])
		}
	}
	return leaves
}

func (s *Session) BranchPoints() []BranchPoint {
	rootIdx, children, ok := s.orderedChildren()
	if !ok {
		return nil
	}
	visited := make([]bool, len(s.Nodes))
	var points []BranchPoint
	stack := []int{rootIdx}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		c := children[cur]
		if len(c) > 1 {
			var heads []NodeID
			for _, childIdx := range c {
				heads = append(heads, collectSubtreeLeaves(s.Nodes, children, childIdx)...)
			}
			points = append(points, BranchPoint{
				ForkNodeID:    s.Nodes[cur].ID,
				BranchHeadIDs: heads,
			})
		}
		for i := len(c) - 1; i >= 0; i-- {
			stack = append(stack, c[i])
		}
	}
	return points
}

func collectSubtreeLeaves(nodes []Node, children [][]int, start int) []NodeID {
	visited := make(map[int]struct{})
	var leaves []NodeID
	stack := []int{start}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := visited[cur]; seen {
			continue
		}
		visited[cur] = struct{}{}
		c := children[cur]
		if len(c) == 0 {
			leaves = append(leaves, nodes[cur].ID)
			continue
		}
		for i := len(c) - 1; i >= 0; i-- {
			stack = append(stack, c[i])
		}
	}
	return leaves
}

func (s *Session) HasSubstantiveContent() bool {
	if s == nil {
		return false
	}
	return HasSubstantiveNodes(s.Nodes)
}

func HasSubstantiveNodes(nodes []Node) bool {
	for i := range nodes {
		switch p := nodes[i].Payload.(type) {
		case *UserPayload:
			if p == nil {
				continue
			}
			if len(p.AttachmentIDs) > 0 || len(p.ReferencedFiles) > 0 {
				return true
			}
			if p.Input.Kind == UserInputPrompt && strings.TrimSpace(p.Input.Text) != "" {
				return true
			}
			if p.Input.Kind == UserInputDirectCommand && strings.TrimSpace(p.Input.Command) != "" {
				return true
			}
		case *AssistantPayload:
			if p == nil {
				continue
			}
			for _, b := range p.Blocks {
				switch b.Kind {
				case AssistantBlockText, AssistantBlockThinking:
					if strings.TrimSpace(b.Text) != "" {
						return true
					}
				case AssistantBlockToolCall:
					if b.CallID != "" {
						return true
					}
				}
			}
		case *ToolResultPayload:
			if p != nil && p.ToolCallID != "" {
				return true
			}
		case *CompactPayload:
			if p != nil && strings.TrimSpace(p.Summary) != "" {
				return true
			}
		case *BranchSummaryPayload:
			if p != nil && strings.TrimSpace(p.Summary) != "" {
				return true
			}
		}
	}
	return false
}
