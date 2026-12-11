package zcode

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/bamecho/engram/internal/domain"
)

type parsedMessage struct {
	row                  messageRow
	primaryNode          domain.Node
	toolResultNodes      []domain.Node
	attachments          []domain.RawAttachmentRef
	isCompactBoundary    bool
	preservedHeadMsgID   string
	effectiveCompletedMs int64
}

func (pm *parsedMessage) allNodes() []domain.Node {
	nodes := make([]domain.Node, 0, 1+len(pm.toolResultNodes))
	nodes = append(nodes, pm.primaryNode)
	nodes = append(nodes, pm.toolResultNodes...)
	return nodes
}

func (pm *parsedMessage) tailNodeID() domain.NodeID {
	if len(pm.toolResultNodes) > 0 {
		return pm.toolResultNodes[len(pm.toolResultNodes)-1].ID
	}
	return pm.primaryNode.ID
}

func buildSessionDraft(
	locator domain.SourceLocator,
	sess sessionRow,
	messages []messageRow,
	parts []partRow,
	contentHash domain.ContentHash,
	cursor domain.OpaqueCursor,
) (domain.ExtractedSessionDraft, bool) {
	partsByMsg := make(map[string][]partRow, len(messages))
	for _, p := range parts {
		partsByMsg[p.MessageID] = append(partsByMsg[p.MessageID], p)
	}

	parsed := make([]*parsedMessage, 0, len(messages))
	for _, m := range messages {
		pm := mapMessage(m, partsByMsg[m.ID])
		if pm != nil {
			parsed = append(parsed, pm)
		}
	}

	revert := parseRevert(sess.Revert)
	rootID, activeHeadID, nodes, rawAttachments, activeMsgIDs := assembleTree(sess.ID, parsed, revert)

	if len(nodes) == 0 || !domain.HasSubstantiveNodes(nodes) {
		return domain.ExtractedSessionDraft{}, false
	}

	startedAt := sessionStartedAt(sess, parsed)
	endedAt := sessionEndedAt(sess, parsed, activeMsgIDs)
	terminalStatus := deriveTerminalStatus(nodes, rootID, activeHeadID)
	identity, origin, mode := classifySessionRelation(locator.ScopeKey, sess)

	return domain.ExtractedSessionDraft{
		Locator:        locator,
		RawSessionID:   domain.RawSessionID(sess.ID),
		Title:          sess.Title.String,
		ProjectDir:     sess.Directory.String,
		StartedAt:      startedAt,
		EndedAt:        endedAt,
		TerminalStatus: terminalStatus,
		Identity:       identity,
		Origin:         origin,
		Mode:           mode,
		RootNodeID:     rootID,
		ActiveHeadID:   activeHeadID,
		Nodes:          nodes,
		RawAttachments: rawAttachments,
		Fingerprint:    contentHash,
		Fidelity:       domain.SourceFidelityFull,
		Cursor:         cursor,
	}, true
}

func classifySessionRelation(scopeKey domain.ScopeKey, sess sessionRow) (domain.SessionIdentity, domain.SessionOrigin, domain.SessionMode) {
	identity := domain.PrimaryIdentity()
	origin := domain.DirectOrigin()
	mode := domain.SessionModeStandard

	parentRaw := strings.TrimSpace(sess.ParentID.String)
	if !sess.ParentID.Valid || parentRaw == sess.ID {
		parentRaw = ""
	}

	switch strings.TrimSpace(sess.TaskType.String) {
	case "subagent_child":
		if parentRaw != "" {
			parentSessionID := domain.DeriveSessionID(domain.SourceKindZCode, scopeKey, domain.RawSessionID(parentRaw))
			identity = domain.SubagentIdentity(parentSessionID, domain.RawSessionID(parentRaw), "")
		}
	case "fork":
		if parentRaw != "" {
			sourceSessionID := domain.DeriveSessionID(domain.SourceKindZCode, scopeKey, domain.RawSessionID(parentRaw))
			origin = domain.ForkedFromOrigin(sourceSessionID, "")
		}
	case "selection_side_chat":
		mode = domain.SessionModeSideChat
	}
	return identity, origin, mode
}

func mapMessage(m messageRow, msgParts []partRow) *parsedMessage {
	if strings.TrimSpace(m.ID) == "" {
		return nil
	}
	data := parseJSONMap(m.Data.String)
	if data == nil {
		return nil
	}

	parsedParts := make([]partJSON, 0, len(msgParts))
	for _, p := range msgParts {
		if pd := parseJSONMap(p.Data.String); pd != nil {
			parsedParts = append(parsedParts, partJSON{row: p, data: pd})
		}
	}

	createdMs := extractCreatedMs(data, m.TimeCreated)
	completedMs := extractCompletedMs(data)
	effectiveMs := completedMs
	if effectiveMs == 0 {
		effectiveMs = createdMs
	}
	var createdAt *time.Time
	if createdMs > 0 {
		t := time.UnixMilli(createdMs).UTC()
		createdAt = &t
	}

	nodeID := domain.NodeID(m.ID)
	contextCues := extractContextCues(data)

	sem, hasSem := mapField(data, "semantics")
	kind := strField(sem, "kind")
	uiVis := strField(sem, "uiVisibility")
	provVis := strField(sem, "providerVisibility")
	transVis := strField(sem, "transcriptVisibility")
	role := strField(data, "role")

	boundaryPart := findRealCompactionPart(parsedParts)
	isCompact := kind == "compact_summary" || boundaryPart != nil
	if isCompact {
		summary := extractCompactSummary(data, parsedParts)
		usage := parseTokenUsage(data["tokens"])
		return &parsedMessage{
			row: m,
			primaryNode: domain.Node{
				ID:             nodeID,
				CreatedAt:      createdAt,
				ContextCues:    contextCues,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         summary,
					FirstKeptNodeID: nodeID, // resolved against finalized tree in assembleTree
					Usage:           usage,
				},
			},
			isCompactBoundary:    true,
			preservedHeadMsgID:   extractPreservedHeadMessageID(boundaryPart),
			effectiveCompletedMs: effectiveMs,
		}
	}

	if kind == "timeline_event" {
		vis := domain.VisibilityHidden
		if uiVis == "visible" {
			vis = domain.VisibilityVisible
		}
		inCtx := provVis == "visible"
		content := extractTimelineContent(parsedParts)
		return &parsedMessage{
			row: m,
			primaryNode: domain.Node{
				ID:             nodeID,
				CreatedAt:      createdAt,
				ContextCues:    contextCues,
				Visibility:     vis,
				InModelContext: inCtx,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventConfigOrModelChange,
					Content: content,
				},
			},
			effectiveCompletedMs: effectiveMs,
		}
	}

	if kind == "system_reminder" {
		inCtx := provVis != "hidden"
		return &parsedMessage{
			row: m,
			primaryNode: domain.Node{
				ID:             nodeID,
				CreatedAt:      createdAt,
				ContextCues:    contextCues,
				Visibility:     domain.VisibilityHidden,
				InModelContext: inCtx,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventSystemReminder,
					Content: joinTextParts(parsedParts),
				},
			},
			effectiveCompletedMs: effectiveMs,
		}
	}

	isLegacyNormal := (!hasSem || (kind == "" && uiVis == "" && provVis == "" && transVis == "")) &&
		(role == "user" || role == "assistant")
	isPromptOrResp := kind == "user_prompt" || kind == "assistant_response"

	if isLegacyNormal || isPromptOrResp {
		vis := domain.VisibilityVisible
		inCtx := true
		if isPromptOrResp {
			if uiVis == "visible" && provVis == "visible" && transVis == "visible" {
				vis = domain.VisibilityVisible
				inCtx = true
			} else {
				vis = domain.VisibilityHidden
				inCtx = provVis == "visible"
			}
		}

		if role == "user" || (role == "" && kind == "user_prompt") {
			text, refFiles, attIDs, rawAtts := extractUserParts(nodeID, parsedParts)
			return &parsedMessage{
				row: m,
				primaryNode: domain.Node{
					ID:             nodeID,
					CreatedAt:      createdAt,
					ContextCues:    contextCues,
					Visibility:     vis,
					InModelContext: inCtx,
					Payload: &domain.UserPayload{
						Input:           domain.PromptInput(text),
						AttachmentIDs:   attIDs,
						ReferencedFiles: refFiles,
					},
				},
				attachments:          rawAtts,
				effectiveCompletedMs: effectiveMs,
			}
		}

		return buildAssistantMessage(m, nodeID, data, parsedParts, createdAt, createdMs, completedMs, effectiveMs, contextCues, vis, inCtx)
	}

	// Unrecognized or control-plane kinds (e.g. fork_notice) fail closed (R6).
	return &parsedMessage{
		row: m,
		primaryNode: domain.Node{
			ID:             nodeID,
			CreatedAt:      createdAt,
			ContextCues:    contextCues,
			Visibility:     domain.VisibilityHidden,
			InModelContext: false,
			Payload: &domain.SystemPayload{
				Kind:    domain.SystemEventOther,
				Content: joinTextParts(parsedParts),
			},
		},
		effectiveCompletedMs: effectiveMs,
	}
}

type partJSON struct {
	row  partRow
	data map[string]any
}

func buildAssistantMessage(
	m messageRow,
	nodeID domain.NodeID,
	data map[string]any,
	parts []partJSON,
	createdAt *time.Time,
	createdMs, completedMs, effectiveMs int64,
	contextCues *domain.NodeContextCues,
	vis domain.Visibility,
	inCtx bool,
) *parsedMessage {
	var blocks []domain.AssistantBlock
	var toolResultNodes []domain.Node
	var attachments []domain.RawAttachmentRef
	seenToolResultIDs := make(map[domain.NodeID]int)

	for i, p := range parts {
		switch strField(p.data, "type") {
		case "text":
			text, ok := p.data["text"].(string)
			if !ok || text == "" {
				continue
			}
			if len(blocks) > 0 && blocks[len(blocks)-1].Kind == domain.AssistantBlockText {
				blocks[len(blocks)-1].Text += "\n" + text
			} else {
				blocks = append(blocks, domain.TextBlock(text))
			}

		case "reasoning":
			text, ok := p.data["text"].(string)
			if !ok || text == "" {
				continue
			}
			blocks = append(blocks, domain.ThinkingBlock(text))

		case "tool":
			callID := strField(p.data, "callID")
			toolName := strField(p.data, "tool")
			if callID == "" || toolName == "" {
				continue
			}
			state, _ := mapField(p.data, "state")
			inputRaw := marshalInputJSON(state["input"])
			blocks = append(blocks, domain.ToolCallBlock(domain.ToolCallID(callID), toolName, inputRaw))

			status := strField(state, "status")
			if status == "completed" || status == "error" {
				outputText, outcome := extractToolResult(state, status)
				trID := uniqueToolResultNodeID(nodeID, callID, seenToolResultIDs)
				var affected []string
				if fp := toolAffectedPath(toolName, state["input"]); fp != "" {
					affected = []string{fp}
				}
				trNode := domain.Node{
					ID:             trID,
					CreatedAt:      createdAt,
					Visibility:     vis,
					InModelContext: inCtx,
					Payload: &domain.ToolResultPayload{
						ToolCallID:    domain.ToolCallID(callID),
						ToolName:      toolName,
						OutputText:    outputText,
						AffectedPaths: affected,
						Outcome:       outcome,
					},
				}
				toolResultNodes = append(toolResultNodes, trNode)
			}

		case "file":
			if len(toolResultNodes) > 0 {
				trNode := &toolResultNodes[len(toolResultNodes)-1]
				if trPayload, ok := trNode.Payload.(*domain.ToolResultPayload); ok {
					if attRef := buildAttachmentFromFilePart(trNode.ID, p, i); attRef != nil {
						trPayload.AttachmentIDs = append(trPayload.AttachmentIDs, attRef.AttachmentID)
						attachments = append(attachments, *attRef)
					}
				}
			}
		}
	}

	model := extractMessageModel(data)
	stopReason := parseStopReason(data)
	usage := parseTokenUsage(data["tokens"])

	var durationMs *int64
	if createdMs > 0 && completedMs >= createdMs {
		d := completedMs - createdMs
		durationMs = &d
	}

	return &parsedMessage{
		row: m,
		primaryNode: domain.Node{
			ID:             nodeID,
			CreatedAt:      createdAt,
			ContextCues:    contextCues,
			Visibility:     vis,
			InModelContext: inCtx,
			Payload: &domain.AssistantPayload{
				Blocks:     blocks,
				Model:      model,
				StopReason: stopReason,
				DurationMs: durationMs,
				Usage:      usage,
			},
		},
		toolResultNodes:      toolResultNodes,
		attachments:          attachments,
		effectiveCompletedMs: effectiveMs,
	}
}

func uniqueToolResultNodeID(msgNodeID domain.NodeID, callID string, seen map[domain.NodeID]int) domain.NodeID {
	base := domain.NodeID(string(msgNodeID) + ":tool:" + callID)
	count := seen[base]
	seen[base] = count + 1
	if count == 0 {
		return base
	}
	return domain.NodeID(fmt.Sprintf("%s:%d", base, count))
}

func extractUserParts(nodeID domain.NodeID, parts []partJSON) (string, []domain.FileReference, []domain.AttachmentID, []domain.RawAttachmentRef) {
	var textParts []string
	var refFiles []domain.FileReference
	var attIDs []domain.AttachmentID
	var rawAtts []domain.RawAttachmentRef

	for i, p := range parts {
		switch strField(p.data, "type") {
		case "text":
			if text, ok := p.data["text"].(string); ok {
				textParts = append(textParts, text)
			}
		case "file":
			mime := normalizeMime(strField(p.data, "mime"))
			if isTextFileReferenceMime(mime) {
				if ref, ok := buildFileReference(p.data, mime); ok {
					refFiles = append(refFiles, ref)
				}
			} else if attRef := buildAttachmentFromFilePart(nodeID, p, i); attRef != nil {
				attIDs = append(attIDs, attRef.AttachmentID)
				rawAtts = append(rawAtts, *attRef)
			}
		}
	}

	return strings.Join(textParts, "\n"), refFiles, attIDs, rawAtts
}

func normalizeMime(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexByte(s, ';'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func isTextFileReferenceMime(baseMime string) bool {
	if strings.HasPrefix(baseMime, "text/") {
		return true
	}
	switch baseMime {
	case "application/json",
		"application/xml",
		"application/javascript",
		"application/typescript",
		"application/yaml",
		"application/x-yaml",
		"application/toml",
		"application/x-sh":
		return true
	default:
		return false
	}
}

func buildFileReference(part map[string]any, baseMime string) (domain.FileReference, bool) {
	filePath := extractLocalPath(part)
	filename := strField(part, "filename")
	if filename == "" && filePath != "" {
		filename = filepath.Base(filePath)
	}
	ref := domain.FileReference{
		Path:      filePath,
		Filename:  filename,
		MediaType: domain.MediaType(baseMime),
	}
	if ref.Validate() != nil {
		return domain.FileReference{}, false
	}
	return ref, true
}

func buildAttachmentFromFilePart(nodeID domain.NodeID, p partJSON, idx int) *domain.RawAttachmentRef {
	attSuffix := p.row.ID
	if attSuffix == "" {
		attSuffix = fmt.Sprintf("%d", idx)
	}
	attID := domain.AttachmentID(fmt.Sprintf("%s:att:%s", nodeID, attSuffix))

	mime := normalizeMime(strField(p.data, "mime"))
	origName := strField(p.data, "filename")
	rawURL := strField(p.data, "url")
	sourceObj, _ := mapField(p.data, "source")
	sourcePath := strField(sourceObj, "path")

	if strings.HasPrefix(strings.ToLower(rawURL), "data:") {
		dataBytes, uriMime, err := decodeDataURI(rawURL)
		if mime == "" {
			mime = uriMime
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		if err != nil {
			return &domain.RawAttachmentRef{
				AttachmentID: attID,
				NodeID:       nodeID,
				OriginalPath: sourcePath,
				Source:       domain.UnresolvedAttachmentSource(fmt.Sprintf("decode data uri: %v", err), domain.MediaType(mime), origName),
			}
		}
		return &domain.RawAttachmentRef{
			AttachmentID: attID,
			NodeID:       nodeID,
			OriginalPath: sourcePath,
			Source:       domain.InlineAttachmentSource(dataBytes, domain.MediaType(mime), origName),
		}
	}

	if mime == "" {
		mime = "application/octet-stream"
	}
	localPath := extractLocalPath(p.data)
	if localPath != "" {
		if origName == "" {
			origName = filepath.Base(localPath)
		}
		return &domain.RawAttachmentRef{
			AttachmentID: attID,
			NodeID:       nodeID,
			OriginalPath: localPath,
			Source:       domain.LocalFileAttachmentSource(localPath, domain.MediaType(mime), origName),
		}
	}

	return &domain.RawAttachmentRef{
		AttachmentID: attID,
		NodeID:       nodeID,
		Source:       domain.UnresolvedAttachmentSource("file part has neither inline data URI nor local file path", domain.MediaType(mime), origName),
	}
}

func extractLocalPath(part map[string]any) string {
	if sourceObj, ok := mapField(part, "source"); ok {
		if p := strField(sourceObj, "path"); p != "" {
			return p
		}
	}
	rawURL := strField(part, "url")
	if rawURL == "" {
		return ""
	}
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return ""
	}
	if strings.HasPrefix(lower, "file://") {
		if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
			return u.Path
		}
		return strings.TrimPrefix(rawURL, "file://")
	}
	return rawURL
}

func decodeDataURI(raw string) ([]byte, string, error) {
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return nil, "", fmt.Errorf("missing comma separator")
	}
	meta := raw[len("data:"):comma]
	payload := raw[comma+1:]

	isBase64 := false
	uriMime := ""
	if meta != "" {
		segs := strings.Split(meta, ";")
		if len(segs) > 0 && strings.Contains(segs[0], "/") {
			uriMime = normalizeMime(segs[0])
		}
		for _, seg := range segs {
			if strings.EqualFold(strings.TrimSpace(seg), "base64") {
				isBase64 = true
			}
		}
	}

	if isBase64 {
		b, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(payload)
		}
		if err != nil {
			return nil, uriMime, err
		}
		return b, uriMime, nil
	}

	unescaped, err := url.PathUnescape(payload)
	if err != nil {
		return nil, uriMime, err
	}
	return []byte(unescaped), uriMime, nil
}

func extractMessageModel(data map[string]any) *domain.ModelIdentity {
	if strField(data, "role") == "user" {
		fresh, _ := mapField(data, "modelSelection")
		legacy, _ := mapField(data, "model")
		return readModelSelection(fresh, legacy)
	}
	return readModelSelection(data, data)
}

// readModelSelection enforces the shape-authority rule (R9): if any new-shape
// key is present on fresh, fresh owns the entire selection and legacy is ignored.
func readModelSelection(fresh, legacy map[string]any) *domain.ModelIdentity {
	if hasNewModelShape(fresh) {
		modelID := strField(fresh, "modelId")
		if modelID == "" {
			return nil
		}
		provider := strField(fresh, "providerId")
		variant := strField(fresh, "reasoningLevel")
		if variant == "" {
			if opts, ok := mapField(fresh, "options"); ok {
				variant = strField(opts, "reasoningLevel")
			}
		}
		return &domain.ModelIdentity{
			Provider: provider,
			ModelID:  modelID,
			Variant:  variant,
		}
	}

	if legacy != nil && hasLegacyModelShape(legacy) {
		modelID := strField(legacy, "modelID")
		if modelID == "" {
			return nil
		}
		return &domain.ModelIdentity{
			Provider: strField(legacy, "providerID"),
			ModelID:  modelID,
			Variant:  strField(legacy, "variant"),
		}
	}
	return nil
}

func hasNewModelShape(m map[string]any) bool {
	if m == nil {
		return false
	}
	for _, k := range []string{"providerId", "modelId", "options", "reasoningLevel"} {
		if _, exists := m[k]; exists {
			return true
		}
	}
	return false
}

func hasLegacyModelShape(m map[string]any) bool {
	if m == nil {
		return false
	}
	for _, k := range []string{"providerID", "modelID", "variant"} {
		if _, exists := m[k]; exists {
			return true
		}
	}
	return false
}

func parseTokenUsage(raw any) *domain.TokenUsage {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil
	}

	rawInput, hasInput := int64Field(m, "input")
	output, hasOutput := int64Field(m, "output")
	reasoning, hasReasoning := int64Field(m, "reasoning")

	var cacheRead, cacheWrite int64
	var hasCacheRead, hasCacheWrite bool
	if cache, ok := mapField(m, "cache"); ok {
		cacheRead, hasCacheRead = int64Field(cache, "read")
		cacheWrite, hasCacheWrite = int64Field(cache, "write")
	}

	if !hasInput && !hasOutput && !hasReasoning && !hasCacheRead && !hasCacheWrite {
		return nil
	}

	usage := domain.TokenUsage{
		InputTokens:      domain.NormalizeInputIncludingCache(nonNeg(rawInput), nonNeg(cacheRead)),
		OutputTokens:     nonNeg(output),
		CacheReadTokens:  nonNeg(cacheRead),
		CacheWriteTokens: nonNeg(cacheWrite),
		ReasoningTokens:  nonNeg(reasoning),
	}
	if usage.IsZero() {
		return nil
	}
	return &usage
}

func parseStopReason(data map[string]any) *domain.StopReason {
	if errObj, hasErr := mapField(data, "error"); hasErr {
		if errData, ok := mapField(errObj, "data"); ok {
			if strField(errData, "turnResult") == "cancelled" || strField(errData, "code") == "model_request_cancelled" {
				return &domain.StopReason{Kind: domain.StopReasonInterrupted}
			}
			if attr, ok := mapField(errData, "attribution"); ok && strField(attr, "reason") == "cancelled" {
				return &domain.StopReason{Kind: domain.StopReasonInterrupted}
			}
		}
		return &domain.StopReason{Kind: domain.StopReasonError}
	}

	finish := strings.TrimSpace(strField(data, "finish"))
	if finish == "" {
		return nil
	}
	switch strings.ToLower(finish) {
	case "stop", "end_turn", "end-turn":
		return &domain.StopReason{Kind: domain.StopReasonEndTurn}
	case "tool-calls", "tool_calls", "tool_use", "tool-use":
		return &domain.StopReason{Kind: domain.StopReasonToolUse}
	case "length", "max_tokens", "max-tokens":
		return &domain.StopReason{Kind: domain.StopReasonMaxTokens}
	case "cancelled", "interrupted":
		return &domain.StopReason{Kind: domain.StopReasonInterrupted}
	case "error":
		return &domain.StopReason{Kind: domain.StopReasonError}
	default:
		return &domain.StopReason{Kind: domain.StopReasonOther, Label: finish}
	}
}

func extractTimelineContent(parts []partJSON) string {
	var lines []string
	for _, p := range parts {
		switch strField(p.data, "type") {
		case "timeline":
			fromFresh, _ := mapField(p.data, "fromModelSelection")
			fromLegacy, _ := mapField(p.data, "fromModel")
			toFresh, _ := mapField(p.data, "toModelSelection")
			toLegacy, _ := mapField(p.data, "toModel")
			from := readModelSelection(fromFresh, fromLegacy)
			to := readModelSelection(toFresh, toLegacy)
			if from != nil && to != nil {
				lines = append(lines, fmt.Sprintf("model %s -> %s", from.ModelID, to.ModelID))
			} else if to != nil {
				lines = append(lines, fmt.Sprintf("model -> %s", to.ModelID))
			} else if from != nil {
				lines = append(lines, fmt.Sprintf("model %s ->", from.ModelID))
			} else if tt := strField(p.data, "timelineType"); tt != "" {
				lines = append(lines, tt)
			}
		case "text":
			if text, ok := p.data["text"].(string); ok && text != "" {
				lines = append(lines, text)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func findRealCompactionPart(parts []partJSON) map[string]any {
	for _, p := range parts {
		if strField(p.data, "type") != "compaction" {
			continue
		}
		// Ignore UI separator compaction parts carrying timelineStatus without compactBoundary (R7).
		if _, hasBoundary := mapField(p.data, "compactBoundary"); hasBoundary {
			return p.data
		}
		if strField(p.data, "timelineStatus") == "" {
			return p.data
		}
	}
	return nil
}

func extractCompactSummary(data map[string]any, parts []partJSON) string {
	if summaryObj, ok := mapField(data, "summary"); ok {
		if body, ok := summaryObj["body"].(string); ok && body != "" {
			return body
		}
	}
	return joinTextParts(parts)
}

func extractPreservedHeadMessageID(boundaryPart map[string]any) string {
	if boundaryPart == nil {
		return ""
	}
	cb, ok := mapField(boundaryPart, "compactBoundary")
	if !ok {
		return ""
	}
	seg, ok := mapField(cb, "preservedSegment")
	if !ok {
		return ""
	}
	return strField(seg, "headMessageId")
}

func extractToolResult(state map[string]any, status string) (string, domain.ToolOutcome) {
	if status == "error" {
		errText := stringifyValue(state["error"])
		if errText == "" {
			errText = stringifyValue(state["output"])
		}
		return errText, domain.ToolFailed(errText)
	}
	return stringifyValue(state["output"]), domain.ToolSucceeded()
}

func toolAffectedPath(toolName string, input any) string {
	switch toolName {
	case "Read", "Edit", "Write":
	default:
		return ""
	}
	m, ok := input.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	return strField(m, "file_path")
}

func extractContextCues(data map[string]any) *domain.NodeContextCues {
	var workingDir, gitBranch string
	if cs, ok := mapField(data, "contextSnapshot"); ok {
		if env, ok := mapField(cs, "envInfo"); ok {
			workingDir = strField(env, "cwd")
			gitBranch = strField(env, "gitBranch")
		}
	}
	if workingDir == "" {
		if pathObj, ok := mapField(data, "path"); ok {
			workingDir = strField(pathObj, "cwd")
		}
	}
	if workingDir == "" && gitBranch == "" {
		return nil
	}
	return &domain.NodeContextCues{
		WorkingDir: workingDir,
		GitBranch:  gitBranch,
	}
}

func extractCreatedMs(data map[string]any, fallback sql.NullInt64) int64 {
	if t, ok := mapField(data, "time"); ok {
		if ms, ok := int64Field(t, "created"); ok && ms > 0 {
			return ms
		}
	}
	if fallback.Valid && fallback.Int64 > 0 {
		return fallback.Int64
	}
	return 0
}

func extractCompletedMs(data map[string]any) int64 {
	if t, ok := mapField(data, "time"); ok {
		if ms, ok := int64Field(t, "completed"); ok && ms > 0 {
			return ms
		}
	}
	return 0
}

func sessionStartedAt(sess sessionRow, parsed []*parsedMessage) time.Time {
	if sess.TimeCreated.Valid && sess.TimeCreated.Int64 > 0 {
		return time.UnixMilli(sess.TimeCreated.Int64).UTC()
	}
	for _, pm := range parsed {
		if pm.primaryNode.CreatedAt != nil {
			return *pm.primaryNode.CreatedAt
		}
	}
	return time.Time{}
}

func sessionEndedAt(sess sessionRow, parsed []*parsedMessage, activeMsgIDs map[string]bool) *time.Time {
	var maxMs int64
	for _, pm := range parsed {
		if len(activeMsgIDs) > 0 && !activeMsgIDs[pm.row.ID] {
			continue
		}
		if pm.effectiveCompletedMs > maxMs {
			maxMs = pm.effectiveCompletedMs
		}
	}
	if maxMs == 0 && sess.TimeUpdated.Valid && sess.TimeUpdated.Int64 > 0 {
		maxMs = sess.TimeUpdated.Int64
	}
	if maxMs == 0 {
		return nil
	}
	t := time.UnixMilli(maxMs).UTC()
	return &t
}

func deriveTerminalStatus(nodes []domain.Node, rootID, activeHeadID domain.NodeID) domain.TerminalStatus {
	byID := make(map[domain.NodeID]*domain.Node, len(nodes))
	for i := range nodes {
		byID[nodes[i].ID] = &nodes[i]
	}

	var activePath []*domain.Node
	seen := make(map[domain.NodeID]bool)
	cur := activeHeadID
	for cur != "" && !seen[cur] {
		n, ok := byID[cur]
		if !ok {
			break
		}
		seen[cur] = true
		activePath = append(activePath, n)
		if cur == rootID {
			break
		}
		cur = n.ParentID
	}

	for _, n := range activePath {
		switch p := n.Payload.(type) {
		case *domain.AssistantPayload:
			if p.StopReason != nil {
				switch p.StopReason.Kind {
				case domain.StopReasonInterrupted:
					return domain.TerminalStatusUserInterrupted
				case domain.StopReasonError:
					return domain.TerminalStatusErrorAborted
				case domain.StopReasonEndTurn, domain.StopReasonMaxTokens:
					return domain.TerminalStatusCompleted
				case domain.StopReasonToolUse:
					return domain.TerminalStatusInProgressOrUnknown
				}
			}
			for _, b := range p.Blocks {
				if b.Kind == domain.AssistantBlockText && strings.TrimSpace(b.Text) != "" {
					return domain.TerminalStatusCompleted
				}
			}
			return domain.TerminalStatusInProgressOrUnknown
		case *domain.UserPayload:
			return domain.TerminalStatusInProgressOrUnknown
		case *domain.ToolResultPayload:
			return domain.TerminalStatusInProgressOrUnknown
		}
	}
	return domain.TerminalStatusInProgressOrUnknown
}

func joinTextParts(parts []partJSON) string {
	var out []string
	for _, p := range parts {
		if strField(p.data, "type") == "text" {
			if text, ok := p.data["text"].(string); ok {
				out = append(out, text)
			}
		}
	}
	return strings.Join(out, "\n")
}

func marshalInputJSON(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

func stringifyValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseJSONMap(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	return m
}

func mapField(m map[string]any, key string) (map[string]any, bool) {
	if m == nil {
		return nil, false
	}
	sub, ok := m[key].(map[string]any)
	return sub, ok && sub != nil
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, ok := m[key].(string)
	if !ok {
		return ""
	}
	return s
}

func int64Field(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	v, exists := m[key]
	if !exists || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		parsed, err := n.Int64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
