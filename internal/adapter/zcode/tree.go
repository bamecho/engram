package zcode

import (
	"database/sql"
	"strings"

	"github.com/bamecho/engram/internal/domain"
)

type revertInfo struct {
	TargetMessageID         string
	KeptMessageIDs          []string
	HasKeptMessageIDs       bool
	BranchCutAfterMessageID string
	CreatedMessageID        string
}

func parseRevert(raw sql.NullString) *revertInfo {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	m := parseJSONMap(raw.String)
	if m == nil {
		return nil
	}
	info := &revertInfo{
		TargetMessageID:         strField(m, "targetMessageID"),
		BranchCutAfterMessageID: strField(m, "branchCutAfterMessageID"),
		CreatedMessageID:        strField(m, "createdMessageID"),
	}
	if rawKept, ok := m["keptMessageIDs"]; ok {
		if arr, ok := rawKept.([]any); ok {
			info.HasKeptMessageIDs = true
			info.KeptMessageIDs = make([]string, 0, len(arr))
			for _, item := range arr {
				if s, ok := item.(string); ok && s != "" {
					info.KeptMessageIDs = append(info.KeptMessageIDs, s)
				}
			}
		}
	}
	return info
}

func assembleTree(
	rawSessionID string,
	parsed []*parsedMessage,
	revert *revertInfo,
) (rootID domain.NodeID, activeHeadID domain.NodeID, nodes []domain.Node, rawAttachments []domain.RawAttachmentRef, activeMsgIDs map[string]bool) {
	if len(parsed) == 0 {
		return "", "", nil, nil, nil
	}

	prefix, oldBranch, newBranch, branched := partitionBranches(parsed, revert)

	var appendChain func(parentID domain.NodeID, firstOrdinal int, chain []*parsedMessage) domain.NodeID
	appendChain = func(parentID domain.NodeID, firstOrdinal int, chain []*parsedMessage) domain.NodeID {
		curParent := parentID
		for idx, pm := range chain {
			ord := 0
			if idx == 0 {
				ord = firstOrdinal
			}
			pm.primaryNode.ParentID = curParent
			pm.primaryNode.Ordinal = ord
			nodes = append(nodes, pm.primaryNode)
			curParent = pm.primaryNode.ID

			for i := range pm.toolResultNodes {
				pm.toolResultNodes[i].ParentID = curParent
				pm.toolResultNodes[i].Ordinal = 0
				nodes = append(nodes, pm.toolResultNodes[i])
				curParent = pm.toolResultNodes[i].ID
			}
			rawAttachments = append(rawAttachments, pm.attachments...)
		}
		return curParent
	}

	activeMsgIDs = make(map[string]bool, len(parsed))

	if !branched {
		lastID := appendChain("", 0, parsed)
		rootID = parsed[0].primaryNode.ID
		activeHeadID = lastID
		for _, pm := range parsed {
			activeMsgIDs[pm.row.ID] = true
		}
	} else {
		var forkTail domain.NodeID
		if len(prefix) > 0 {
			forkTail = appendChain("", 0, prefix)
			rootID = prefix[0].primaryNode.ID
			for _, pm := range prefix {
				activeMsgIDs[pm.row.ID] = true
			}
		} else if len(newBranch) > 0 {
			// Both branches start before the first message; anchor under one synthetic root so the tree stays single-rooted.
			anchor := domain.Node{
				ID:             domain.NodeID(rawSessionID + ":root"),
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventOther,
					Content: "session_root",
				},
			}
			nodes = append(nodes, anchor)
			rootID = anchor.ID
			forkTail = anchor.ID
		} else {
			lastID := appendChain("", 0, oldBranch)
			rootID = oldBranch[0].primaryNode.ID
			activeHeadID = lastID
			for _, pm := range oldBranch {
				activeMsgIDs[pm.row.ID] = true
			}
			resolveCompactFirstKept(nodes, parsed)
			return rootID, activeHeadID, nodes, rawAttachments, activeMsgIDs
		}

		appendChain(forkTail, 0, oldBranch)
		if len(newBranch) > 0 {
			activeHeadID = appendChain(forkTail, 1, newBranch)
			for _, pm := range newBranch {
				activeMsgIDs[pm.row.ID] = true
			}
		} else {
			activeHeadID = forkTail
		}
	}

	resolveCompactFirstKept(nodes, parsed)
	return rootID, activeHeadID, nodes, rawAttachments, activeMsgIDs
}

func partitionBranches(parsed []*parsedMessage, revert *revertInfo) (prefix, oldBranch, newBranch []*parsedMessage, branched bool) {
	if revert == nil || revert.TargetMessageID == "" {
		return nil, nil, nil, false
	}

	// Legacy rewind (no branchCutAfterMessageID): compact before rewind;
	// if all kept messages precede the last real compact boundary, do not resurrect compacted history (R7).
	if revert.BranchCutAfterMessageID == "" {
		lastCompactIdx := lastCompactIndex(parsed)
		if lastCompactIdx >= 0 {
			postCompact := make(map[string]bool, len(parsed)-lastCompactIdx)
			for i := lastCompactIdx; i < len(parsed); i++ {
				postCompact[parsed[i].row.ID] = true
			}
			if !hasKeptAtOrAfterCompact(parsed, revert, postCompact, lastCompactIdx) {
				return nil, nil, nil, false
			}
		}
	}

	newStartIdx := len(parsed)
	if revert.BranchCutAfterMessageID != "" {
		if cutIdx := indexByMessageID(parsed, revert.BranchCutAfterMessageID); cutIdx >= 0 {
			newStartIdx = cutIdx + 1
		}
	} else if revert.CreatedMessageID != "" {
		if createdIdx := indexByMessageID(parsed, revert.CreatedMessageID); createdIdx >= 0 {
			newStartIdx = createdIdx
		}
	}

	if revert.HasKeptMessageIDs {
		keptSet := make(map[string]bool, len(revert.KeptMessageIDs))
		for _, id := range revert.KeptMessageIDs {
			keptSet[id] = true
		}
		for i := 0; i < newStartIdx; i++ {
			if keptSet[parsed[i].row.ID] {
				prefix = append(prefix, parsed[i])
			} else {
				oldBranch = append(oldBranch, parsed[i])
			}
		}
		if newStartIdx < len(parsed) {
			newBranch = append(newBranch, parsed[newStartIdx:]...)
		}
	} else {
		targetIdx := indexByMessageID(parsed[:newStartIdx], revert.TargetMessageID)
		if targetIdx < 0 {
			return nil, nil, nil, false
		}
		prefix = append(prefix, parsed[:targetIdx]...)
		oldBranch = append(oldBranch, parsed[targetIdx:newStartIdx]...)
		if newStartIdx < len(parsed) {
			newBranch = append(newBranch, parsed[newStartIdx:]...)
		}
	}

	if len(oldBranch) == 0 {
		return nil, nil, nil, false
	}
	return prefix, oldBranch, newBranch, true
}

func hasKeptAtOrAfterCompact(parsed []*parsedMessage, revert *revertInfo, postCompact map[string]bool, lastCompactIdx int) bool {
	if revert.HasKeptMessageIDs {
		for _, id := range revert.KeptMessageIDs {
			if postCompact[id] {
				return true
			}
		}
		return false
	}
	targetIdx := indexByMessageID(parsed, revert.TargetMessageID)
	return targetIdx > lastCompactIdx
}

func lastCompactIndex(parsed []*parsedMessage) int {
	for i := len(parsed) - 1; i >= 0; i-- {
		if parsed[i].isCompactBoundary {
			return i
		}
	}
	return -1
}

func indexByMessageID(parsed []*parsedMessage, msgID string) int {
	for i, pm := range parsed {
		if pm.row.ID == msgID {
			return i
		}
	}
	return -1
}

// resolveCompactFirstKept validates preservedSegment.headMessageId against each
// Compact node's ancestor-or-self path, falling back to self-reference (R7).
func resolveCompactFirstKept(nodes []domain.Node, parsed []*parsedMessage) {
	preservedByNode := make(map[domain.NodeID]string)
	for _, pm := range parsed {
		if pm.isCompactBoundary && pm.preservedHeadMsgID != "" {
			preservedByNode[pm.primaryNode.ID] = pm.preservedHeadMsgID
		}
	}
	if len(preservedByNode) == 0 {
		return
	}

	parentByID := make(map[domain.NodeID]domain.NodeID, len(nodes))
	for i := range nodes {
		parentByID[nodes[i].ID] = nodes[i].ParentID
	}

	for i := range nodes {
		cp, ok := nodes[i].Payload.(*domain.CompactPayload)
		if !ok {
			continue
		}
		headMsgID := preservedByNode[nodes[i].ID]
		if headMsgID == "" {
			cp.FirstKeptNodeID = nodes[i].ID
			continue
		}
		target := domain.NodeID(headMsgID)
		if isAncestorOrSelf(nodes[i].ID, target, parentByID) {
			cp.FirstKeptNodeID = target
		} else {
			cp.FirstKeptNodeID = nodes[i].ID
		}
	}
}

func isAncestorOrSelf(nodeID, candidate domain.NodeID, parentByID map[domain.NodeID]domain.NodeID) bool {
	seen := make(map[domain.NodeID]bool)
	cur := nodeID
	for cur != "" && !seen[cur] {
		if cur == candidate {
			return true
		}
		seen[cur] = true
		cur = parentByID[cur]
	}
	return false
}
