package domain

import (
	"fmt"
	"strings"
	"time"
)

func BuildSessionFromDraft(sd SessionDraft, sourceStatus SourceStatus, syncedAt time.Time) Session {
	d := sd.Draft
	mode := d.Mode
	if mode == "" {
		mode = SessionModeStandard
	}
	return Session{
		ID:             DeriveSessionID(d.Locator.SourceKind, d.Locator.ScopeKey, d.RawSessionID),
		SourceKind:     d.Locator.SourceKind,
		ScopeKey:       d.Locator.ScopeKey,
		RawSessionID:   d.RawSessionID,
		Title:          d.Title,
		ProjectDir:     d.ProjectDir,
		StartedAt:      d.StartedAt,
		EndedAt:        d.EndedAt,
		TerminalStatus: d.TerminalStatus,
		SourceStatus:   sourceStatus,
		Identity:       d.Identity,
		Origin:         d.Origin,
		Mode:           mode,
		RootNodeID:     d.RootNodeID,
		ActiveHeadID:   d.ActiveHeadID,
		Nodes:          d.Nodes,
		Attachments:    sd.Attachments,
		Bookmarks:      d.Bookmarks,
		SyncState: SyncState{
			Fingerprint:  d.Fingerprint,
			Fidelity:     d.Fidelity,
			Cursor:       d.Cursor,
			LastSyncedAt: syncedAt,
		},
	}
}

// ValidateSessionTree enforces canonical identity, single-rooted acyclic tree
// topology, cross-node references, attachment integrity, and R9 identity/origin
// invariants (R2, R6, R7, R8, R9).
func ValidateSessionTree(session *Session) error {
	if session == nil {
		return &TreeInvariantViolationError{Reason: "session is nil"}
	}
	if !session.SourceKind.Valid() {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("invalid source_kind %q", session.SourceKind)}
	}
	if session.ScopeKey == "" {
		return &TreeInvariantViolationError{Reason: "scope_key is required"}
	}
	if session.RawSessionID == "" {
		return &TreeInvariantViolationError{Reason: "raw_session_id is required"}
	}
	expectedID := DeriveSessionID(session.SourceKind, session.ScopeKey, session.RawSessionID)
	if session.ID == "" {
		return &TreeInvariantViolationError{Reason: "session id is required"}
	}
	if session.ID != expectedID {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("session id %q does not match derived id %q", session.ID, expectedID)}
	}
	if !session.TerminalStatus.Valid() {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("invalid terminal_status %q", session.TerminalStatus)}
	}
	if !session.SourceStatus.Valid() {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("invalid source_status %q", session.SourceStatus)}
	}
	if err := session.Identity.Validate(); err != nil {
		return &TreeInvariantViolationError{Reason: err.Error()}
	}
	if session.Identity.Kind == SessionIdentitySubagent && session.Identity.ParentSessionID == session.ID {
		return &TreeInvariantViolationError{Reason: "subagent parent_session_id cannot reference itself"}
	}
	if err := session.Origin.Validate(); err != nil {
		return &TreeInvariantViolationError{Reason: err.Error()}
	}
	if session.Origin.SourceSessionID != "" && session.Origin.SourceSessionID == session.ID {
		return &TreeInvariantViolationError{Reason: "origin source_session_id cannot reference itself"}
	}
	if !session.Mode.Valid() {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("invalid mode %q", session.Mode)}
	}
	if !session.SyncState.Fidelity.Valid() {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("invalid sync_state fidelity %q", session.SyncState.Fidelity)}
	}

	n := len(session.Nodes)
	if n == 0 {
		return &TreeInvariantViolationError{Reason: "session must contain at least one node"}
	}

	nodeIndex := make(map[NodeID]int, n)
	rootIdx := -1
	rootCount := 0

	for i := range session.Nodes {
		node := &session.Nodes[i]
		if node.ID == "" {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node[%d] has empty id", i)}
		}
		if _, dup := nodeIndex[node.ID]; dup {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("duplicate node id %q", node.ID)}
		}
		if node.Ordinal < 0 {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q has negative ordinal %d", node.ID, node.Ordinal)}
		}
		if !node.Visibility.Valid() {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q has invalid visibility %q", node.ID, node.Visibility)}
		}
		if node.Payload == nil {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q has nil payload", node.ID)}
		}
		if err := node.Payload.Validate(); err != nil {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q invalid payload: %s", node.ID, err.Error())}
		}
		nodeIndex[node.ID] = i
		if node.ParentID == "" {
			rootIdx = i
			rootCount++
		}
	}

	if rootCount == 0 {
		return &TreeInvariantViolationError{Reason: "session has no root node (cycle or missing root)"}
	}
	if rootCount > 1 {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("session has %d root nodes; expected exactly 1", rootCount)}
	}
	if session.RootNodeID == "" || session.Nodes[rootIdx].ID != session.RootNodeID {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("root_node_id %q does not match sole root node %q", session.RootNodeID, session.Nodes[rootIdx].ID)}
	}
	if session.ActiveHeadID == "" {
		return &TreeInvariantViolationError{Reason: "active_head_id is required"}
	}
	if _, ok := nodeIndex[session.ActiveHeadID]; !ok {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("active_head_id %q not found in session nodes", session.ActiveHeadID)}
	}

	firstChild := make([]int, n)
	nextSibling := make([]int, n)
	for i := range firstChild {
		firstChild[i] = -1
		nextSibling[i] = -1
	}
	for i := range session.Nodes {
		node := &session.Nodes[i]
		if node.ParentID == "" {
			continue
		}
		if node.ParentID == node.ID {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q cannot be its own parent", node.ID)}
		}
		pIdx, ok := nodeIndex[node.ParentID]
		if !ok {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q references missing parent_id %q", node.ID, node.ParentID)}
		}
		nextSibling[i] = firstChild[pIdx]
		firstChild[pIdx] = i
	}

	// Iterative Euler tour DFS from root verifies acyclicity, full connectivity,
	// and yields O(1) ancestor-or-self intervals (tin/tout) for Compact checks.
	type dfsFrame struct {
		idx       int
		nextChild int
	}
	tin := make([]int, n)
	tout := make([]int, n)
	visited := make([]bool, n)
	stack := make([]dfsFrame, 0, 64)

	visited[rootIdx] = true
	visitedCount := 1
	timer := 1
	tin[rootIdx] = timer
	stack = append(stack, dfsFrame{idx: rootIdx, nextChild: firstChild[rootIdx]})

	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.nextChild != -1 {
			next := top.nextChild
			top.nextChild = nextSibling[next]
			if visited[next] {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("cycle detected involving node %q", session.Nodes[next].ID)}
			}
			visited[next] = true
			visitedCount++
			timer++
			tin[next] = timer
			stack = append(stack, dfsFrame{idx: next, nextChild: firstChild[next]})
		} else {
			tout[top.idx] = timer
			stack = stack[:len(stack)-1]
		}
	}

	if visitedCount != n {
		return &TreeInvariantViolationError{Reason: fmt.Sprintf("disconnected or cyclic nodes detected: %d of %d nodes reachable from root", visitedCount, n)}
	}

	attachmentsByID := make(map[AttachmentID]*SessionAttachment, len(session.Attachments))
	for i := range session.Attachments {
		att := &session.Attachments[i]
		if att.AttachmentID == "" {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("attachment[%d] has empty attachment_id", i)}
		}
		if _, dup := attachmentsByID[att.AttachmentID]; dup {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("duplicate attachment_id %q", att.AttachmentID)}
		}
		if _, ok := nodeIndex[att.NodeID]; !ok {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("attachment %q references missing node_id %q", att.AttachmentID, att.NodeID)}
		}
		if strings.TrimSpace(string(att.MediaType)) == "" {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("attachment %q has empty media_type", att.AttachmentID)}
		}
		if err := att.State.Validate(); err != nil {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("attachment %q invalid state: %s", att.AttachmentID, err.Error())}
		}
		attachmentsByID[att.AttachmentID] = att
	}

	checkAttachmentRefs := func(nodeID NodeID, ids []AttachmentID) error {
		for _, attID := range ids {
			att, ok := attachmentsByID[attID]
			if !ok {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q references missing attachment_id %q", nodeID, attID)}
			}
			if att.NodeID != nodeID {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("node %q references attachment %q bound to node %q", nodeID, attID, att.NodeID)}
			}
		}
		return nil
	}

	for i := range session.Nodes {
		node := &session.Nodes[i]
		switch p := node.Payload.(type) {
		case *UserPayload:
			if err := checkAttachmentRefs(node.ID, p.AttachmentIDs); err != nil {
				return err
			}
		case *ToolResultPayload:
			if err := checkAttachmentRefs(node.ID, p.AttachmentIDs); err != nil {
				return err
			}
		case *CompactPayload:
			keptIdx, ok := nodeIndex[p.FirstKeptNodeID]
			if !ok {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("compact node %q references missing first_kept_node_id %q", node.ID, p.FirstKeptNodeID)}
			}
			if !(tin[keptIdx] <= tin[i] && tout[i] <= tout[keptIdx]) {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("compact node %q first_kept_node_id %q is not on its ancestor-or-self path", node.ID, p.FirstKeptNodeID)}
			}
		case *BranchSummaryPayload:
			if _, ok := nodeIndex[p.FromNodeID]; !ok {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("branch_summary node %q references missing from_node_id %q", node.ID, p.FromNodeID)}
			}
		case *ContextEditPayload:
			if _, ok := nodeIndex[p.TargetNodeID]; !ok {
				return &TreeInvariantViolationError{Reason: fmt.Sprintf("context_edit node %q references missing target_node_id %q", node.ID, p.TargetNodeID)}
			}
		}
	}

	for i, bm := range session.Bookmarks {
		if _, ok := nodeIndex[bm.NodeID]; !ok {
			return &TreeInvariantViolationError{Reason: fmt.Sprintf("bookmark[%d] references missing node_id %q", i, bm.NodeID)}
		}
	}

	return nil
}
