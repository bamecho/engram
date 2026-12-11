package antigravity

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bamecho/engram/internal/domain"
)

var (
	reUserRequest     = regexp.MustCompile(`(?s)<USER_REQUEST>\n?(.*?)\n?</USER_REQUEST>`)
	reAdditionalMeta  = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
	reUserSettingsChg = regexp.MustCompile(`(?s)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`)
)

type parsedStep struct {
	lineIndex    int
	rawFrame     []byte
	typ          string
	source       string
	stepIndex    int
	hasStepIndex bool
	createdAt    *time.Time
	content      string
	thinking     string
	errText      string
	status       string
	toolCalls    []parsedToolCall
	usage        *domain.TokenUsage
	media        []any
}

type parsedToolCall struct {
	name          string
	argumentsRaw  string
	affectedPaths []string
}

type pairedCallMeta struct {
	toolName      string
	affectedPaths []string
}

type transcriptScanResult struct {
	steps             []parsedStep
	hadIncompleteTail bool
}

func stripNul(s string) string {
	if !strings.ContainsRune(s, '\x00') {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func sanitizeValue(v any) any {
	switch x := v.(type) {
	case string:
		return stripNul(x)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = sanitizeValue(x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[stripNul(k)] = sanitizeValue(val)
		}
		return out
	default:
		return v
	}
}

func scanTranscript(data []byte, path string) (transcriptScanResult, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return transcriptScanResult{}, nil
	}

	lastNL := bytes.LastIndexByte(data, '\n')
	var completeChunk, trailing []byte
	if lastNL >= 0 {
		completeChunk = data[:lastNL]
		trailing = data[lastNL+1:]
	} else {
		trailing = data
	}

	var res transcriptScanResult
	lineIdx := 0
	if lastNL >= 0 {
		rawLines := bytes.Split(completeChunk, []byte{'\n'})
		for _, rawLine := range rawLines {
			trimmed := bytes.TrimSpace(rawLine)
			if len(trimmed) > 0 {
				step, err := parseStepLine(lineIdx, trimmed)
				if err != nil {
					return transcriptScanResult{}, &domain.SourceCorruptedError{
						Path:   path,
						Reason: fmt.Sprintf("line %d: %s", lineIdx+1, err.Error()),
						Err:    err,
					}
				}
				res.steps = append(res.steps, step)
			}
			lineIdx++
		}
	}

	trimmedTail := bytes.TrimSpace(trailing)
	if len(trimmedTail) > 0 {
		step, err := parseStepLine(lineIdx, trimmedTail)
		if err != nil {
			res.hadIncompleteTail = true
		} else {
			res.steps = append(res.steps, step)
		}
	}

	return res, nil
}

func parseStepLine(lineIndex int, rawLine []byte) (parsedStep, error) {
	cleaned := rawLine
	if bytes.IndexByte(rawLine, 0) >= 0 {
		cleaned = bytes.ReplaceAll(rawLine, []byte{0}, nil)
	}

	dec := json.NewDecoder(bytes.NewReader(cleaned))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return parsedStep{}, fmt.Errorf("invalid JSON step: %w", err)
	}
	if obj == nil {
		return parsedStep{}, fmt.Errorf("non-object JSON step")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return parsedStep{}, fmt.Errorf("trailing tokens after JSON step")
	}

	typVal, ok := obj["type"].(string)
	if !ok || strings.TrimSpace(typVal) == "" {
		return parsedStep{}, fmt.Errorf("step missing string type")
	}

	step := parsedStep{
		lineIndex: lineIndex,
		rawFrame:  cleaned,
		typ:       stripNul(typVal),
		source:    stringField(obj, "source"),
		createdAt: parseTimestamp(obj["created_at"]),
		content:   stringField(obj, "content"),
		thinking:  stringField(obj, "thinking"),
		errText:   stringField(obj, "error"),
		status:    stringField(obj, "status"),
		usage:     extractUsage(obj),
	}

	if idx, ok := intField(obj, "step_index"); ok {
		step.stepIndex = idx
		step.hasStepIndex = true
	}

	if rawCalls, ok := obj["tool_calls"].([]any); ok && len(rawCalls) > 0 {
		step.toolCalls = make([]parsedToolCall, 0, len(rawCalls))
		for _, item := range rawCalls {
			callObj, _ := item.(map[string]any)
			name := stringField(callObj, "name")
			if strings.TrimSpace(name) == "" {
				name = "tool"
			}
			decodedArgs := decodeArgs(callObj["args"])
			argsRaw := marshalCompactJSON(decodedArgs)
			paths := extractAffectedPaths(decodedArgs)
			step.toolCalls = append(step.toolCalls, parsedToolCall{
				name:          name,
				argumentsRaw:  argsRaw,
				affectedPaths: paths,
			})
		}
	}

	if rawMedia, ok := obj["media"].([]any); ok && len(rawMedia) > 0 {
		step.media = rawMedia
	}

	return step, nil
}

func stringField(obj map[string]any, key string) string {
	if obj == nil {
		return ""
	}
	s, ok := obj[key].(string)
	if !ok {
		return ""
	}
	return stripNul(s)
}

func intField(obj map[string]any, key string) (int, bool) {
	n, ok := int64Field(obj, key)
	if !ok {
		return 0, false
	}
	return int(n), true
}

func int64Field(obj map[string]any, key string) (int64, bool) {
	if obj == nil {
		return 0, false
	}
	raw, exists := obj[key]
	if !exists || raw == nil {
		return 0, false
	}
	switch x := raw.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f), true
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return int64(x), true
		}
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

// Antigravity reports input_tokens and cache_read_tokens separately; copy them
// as-is without adding cache reads into inputTokens (R9).
func extractUsage(obj map[string]any) *domain.TokenUsage {
	inTok, hasIn := int64Field(obj, "input_tokens")
	outTok, hasOut := int64Field(obj, "output_tokens")
	cacheRead, hasCacheRead := int64Field(obj, "cache_read_tokens")
	if !hasIn && !hasOut && !hasCacheRead {
		return nil
	}
	return &domain.TokenUsage{
		InputTokens:     clampNonNeg(inTok),
		OutputTokens:    clampNonNeg(outTok),
		CacheReadTokens: clampNonNeg(cacheRead),
	}
}

func clampNonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func parseTimestamp(raw any) *time.Time {
	switch x := raw.(type) {
	case string:
		s := strings.TrimSpace(stripNul(x))
		if s == "" {
			return nil
		}
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05",
		}
		for _, layout := range layouts {
			if t, err := time.Parse(layout, s); err == nil {
				u := t.UTC()
				return &u
			}
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return epochToTime(n)
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return epochToTime(int64(f))
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return epochToTime(int64(x))
		}
	}
	return nil
}

func epochToTime(v int64) *time.Time {
	if v <= 0 {
		return nil
	}
	if v >= 1_000_000_000_000 {
		t := time.UnixMilli(v).UTC()
		return &t
	}
	t := time.Unix(v, 0).UTC()
	return &t
}

func decodeArgs(raw any) any {
	if raw == nil {
		return map[string]any{}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return sanitizeValue(raw)
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		cleanKey := stripNul(k)
		if s, isStr := v.(string); isStr {
			cleanStr := stripNul(s)
			var parsed any
			dec := json.NewDecoder(strings.NewReader(cleanStr))
			dec.UseNumber()
			if err := dec.Decode(&parsed); err == nil {
				var extra any
				if err2 := dec.Decode(&extra); errors.Is(err2, io.EOF) {
					out[cleanKey] = sanitizeValue(parsed)
					continue
				}
			}
			out[cleanKey] = cleanStr
			continue
		}
		out[cleanKey] = sanitizeValue(v)
	}
	return out
}

func marshalCompactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "{}"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func extractAffectedPaths(decodedArgs any) []string {
	obj, ok := decodedArgs.(map[string]any)
	if !ok {
		return nil
	}
	var paths []string
	seen := make(map[string]struct{}, 2)
	for _, key := range []string{"Path", "AbsolutePath"} {
		s, ok := obj[key].(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(stripNul(s))
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		paths = append(paths, s)
	}
	return paths
}

func cleanUserRequestText(content string) string {
	if content == "" {
		return ""
	}
	matches := reUserRequest.FindAllStringSubmatch(content, -1)
	if len(matches) > 0 {
		parts := make([]string, 0, len(matches))
		for _, m := range matches {
			parts = append(parts, m[1])
		}
		joined := strings.Join(parts, "\n\n")
		if strings.TrimSpace(joined) == "" {
			return ""
		}
		return joined
	}
	cleaned := reAdditionalMeta.ReplaceAllString(content, "")
	cleaned = reUserSettingsChg.ReplaceAllString(cleaned, "")
	return strings.TrimSpace(cleaned)
}

func isToolOutputStep(step parsedStep) bool {
	if step.typ == "GENERIC" {
		return true
	}
	if step.source != "MODEL" {
		return false
	}
	switch step.typ {
	case "PLANNER_RESPONSE", "USER_INPUT", "SYSTEM_MESSAGE", "ERROR_MESSAGE", "CHECKPOINT":
		return false
	default:
		return true
	}
}

func baseNodeID(rawID domain.RawSessionID, lineIndex int) domain.NodeID {
	return domain.NodeID(fmt.Sprintf("ag:%s:L%06d", rawID, lineIndex+1))
}

func toolCallIDFor(respNodeID domain.NodeID, callIndex int) domain.ToolCallID {
	return domain.ToolCallID(fmt.Sprintf("%s:c%03d", respNodeID, callIndex+1))
}

// pairToolOutputs pairs tool output steps to PLANNER_RESPONSE tool calls across
// the entire file so outputs logged ahead of their response still match accurately.
func pairToolOutputs(steps []parsedStep, rawID domain.RawSessionID) (map[int]domain.ToolCallID, map[domain.ToolCallID]pairedCallMeta) {
	type respEntry struct {
		lineIndex int
		calls     []domain.ToolCallID
	}

	responsesByStep := make(map[int][]respEntry)
	callMeta := make(map[domain.ToolCallID]pairedCallMeta)
	widest := 0

	for _, step := range steps {
		if step.typ != "PLANNER_RESPONSE" || len(step.toolCalls) == 0 {
			continue
		}
		respID := baseNodeID(rawID, step.lineIndex)
		calls := make([]domain.ToolCallID, len(step.toolCalls))
		for i, tc := range step.toolCalls {
			cid := toolCallIDFor(respID, i)
			calls[i] = cid
			callMeta[cid] = pairedCallMeta{
				toolName:      tc.name,
				affectedPaths: tc.affectedPaths,
			}
		}
		if step.hasStepIndex {
			responsesByStep[step.stepIndex] = append(responsesByStep[step.stepIndex], respEntry{
				lineIndex: step.lineIndex,
				calls:     calls,
			})
			if len(calls) > widest {
				widest = len(calls)
			}
		}
	}

	answered := make(map[domain.ToolCallID]bool)
	paired := make(map[int]domain.ToolCallID)
	var pending []domain.ToolCallID

	for _, step := range steps {
		if step.typ == "USER_INPUT" {
			pending = nil
		}
		if step.typ == "PLANNER_RESPONSE" {
			if len(step.toolCalls) > 0 {
				respID := baseNodeID(rawID, step.lineIndex)
				pending = make([]domain.ToolCallID, len(step.toolCalls))
				for i := range step.toolCalls {
					pending[i] = toolCallIDFor(respID, i)
				}
			} else {
				pending = nil
			}
		}
		if !isToolOutputStep(step) {
			continue
		}

		var matched domain.ToolCallID
		if step.hasStepIndex && widest > 0 {
			bestDist := math.MaxInt
			for offset := 1; offset <= widest; offset++ {
				for _, resp := range responsesByStep[step.stepIndex-offset] {
					if offset-1 >= len(resp.calls) {
						continue
					}
					cand := resp.calls[offset-1]
					if answered[cand] {
						continue
					}
					dist := resp.lineIndex - step.lineIndex
					if dist < 0 {
						dist = -dist
					}
					if dist < bestDist {
						matched = cand
						bestDist = dist
					}
				}
			}
		}

		if matched == "" {
			for _, cand := range pending {
				if !answered[cand] {
					matched = cand
					break
				}
			}
		}
		if matched == "" {
			continue
		}
		answered[matched] = true
		paired[step.lineIndex] = matched
	}

	return paired, callMeta
}

func extractMediaAttachments(nodeID domain.NodeID, media []any) ([]domain.AttachmentID, []domain.RawAttachmentRef) {
	if len(media) == 0 {
		return nil, nil
	}
	ids := make([]domain.AttachmentID, 0, len(media))
	refs := make([]domain.RawAttachmentRef, 0, len(media))

	for i, item := range media {
		attID := domain.AttachmentID(fmt.Sprintf("%s:m%03d", nodeID, i+1))
		ref := buildRawAttachmentRef(attID, nodeID, item)
		ids = append(ids, attID)
		refs = append(refs, ref)
	}
	return ids, refs
}

func buildRawAttachmentRef(attID domain.AttachmentID, nodeID domain.NodeID, item any) domain.RawAttachmentRef {
	obj, _ := item.(map[string]any)
	mimeType := firstNonEmptyString(obj, "mime_type", "media_type", "mimeType", "mediaType", "content_type")
	origName := firstNonEmptyString(obj, "name", "filename", "original_name", "file_name")

	localPath := firstNonEmptyString(obj, "path", "file_path", "filePath")
	if localPath == "" {
		if uri := firstNonEmptyString(obj, "uri"); uri != "" {
			localPath = fileURIToLocalPath(uri)
		}
	}
	if localPath != "" {
		if mimeType == "" {
			mimeType = mime.TypeByExtension(filepath.Ext(localPath))
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
		}
		if origName == "" {
			origName = filepath.Base(localPath)
		}
		return domain.RawAttachmentRef{
			AttachmentID: attID,
			NodeID:       nodeID,
			OriginalPath: localPath,
			Source:       domain.LocalFileAttachmentSource(localPath, domain.MediaType(mimeType), origName),
		}
	}

	if rawData := firstNonEmptyString(obj, "data", "base64", "inline_data", "bytes"); rawData != "" {
		dataPayload := rawData
		if strings.HasPrefix(rawData, "data:") {
			if header, payload, ok := strings.Cut(rawData, ","); ok {
				dataPayload = payload
				if mimeType == "" {
					metaPart := strings.TrimPrefix(header, "data:")
					if mt, _, _ := strings.Cut(metaPart, ";"); strings.TrimSpace(mt) != "" {
						mimeType = strings.TrimSpace(mt)
					}
				}
			}
		}
		if mimeType != "" {
			if decoded, ok := decodeBase64Flexible(dataPayload); ok {
				return domain.RawAttachmentRef{
					AttachmentID: attID,
					NodeID:       nodeID,
					Source:       domain.InlineAttachmentSource(decoded, domain.MediaType(mimeType), origName),
				}
			}
		}
	}

	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return domain.RawAttachmentRef{
		AttachmentID: attID,
		NodeID:       nodeID,
		Source: domain.UnresolvedAttachmentSource(
			"antigravity media payload format unresolved",
			domain.MediaType(mimeType),
			origName,
		),
	}
}

func firstNonEmptyString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strings.TrimSpace(stringField(obj, k)); s != "" {
			return s
		}
	}
	return ""
}

func decodeBase64Flexible(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	return nil, false
}

func buildCanonicalDraft(
	candidate domain.DiscoveredCandidate,
	scan transcriptScanResult,
	meta CachedSummaryMeta,
	fingerprint domain.ContentHash,
	fallbackStart time.Time,
) (domain.ExtractedSessionDraft, bool) {
	rawID := candidate.RawSessionID
	paired, callMeta := pairToolOutputs(scan.steps, rawID)

	outputByCall := make(map[domain.ToolCallID]parsedStep, len(paired))
	for _, step := range scan.steps {
		if cid, ok := paired[step.lineIndex]; ok {
			outputByCall[cid] = step
		}
	}

	var (
		nodes          []domain.Node
		rawAttachments []domain.RawAttachmentRef
		lastNodeID     domain.NodeID
		firstAt        *time.Time
		lastAt         *time.Time
		firstUserText  string
	)
	seenRequests := make(map[string]bool)

	var cues *domain.NodeContextCues
	if meta.ProjectDir != "" {
		cues = &domain.NodeContextCues{WorkingDir: meta.ProjectDir}
	}

	appendNode := func(id domain.NodeID, createdAt *time.Time, vis domain.Visibility, inCtx bool, payload domain.NodePayload) {
		var nodeCues *domain.NodeContextCues
		if cues != nil {
			cp := *cues
			nodeCues = &cp
		}
		nodes = append(nodes, domain.Node{
			ID:             id,
			ParentID:       lastNodeID,
			Ordinal:        0,
			CreatedAt:      createdAt,
			ContextCues:    nodeCues,
			Visibility:     vis,
			InModelContext: inCtx,
			Payload:        payload,
		})
		lastNodeID = id
	}

	for _, step := range scan.steps {
		if step.createdAt != nil {
			if firstAt == nil {
				firstAt = step.createdAt
			}
			lastAt = step.createdAt
		}
		base := baseNodeID(rawID, step.lineIndex)

		switch {
		case step.typ == "USER_INPUT":
			body := cleanUserRequestText(step.content)
			if body == "" && len(step.media) == 0 {
				continue
			}
			idxKey := "<nil>"
			if step.hasStepIndex {
				idxKey = strconv.Itoa(step.stepIndex)
			}
			dedupKey := idxKey + "\x00" + body
			if seenRequests[dedupKey] {
				continue
			}
			seenRequests[dedupKey] = true
			if firstUserText == "" && body != "" {
				firstUserText = body
			}
			attIDs, refs := extractMediaAttachments(base, step.media)
			rawAttachments = append(rawAttachments, refs...)
			appendNode(base, step.createdAt, domain.VisibilityVisible, true, &domain.UserPayload{
				Input:         domain.PromptInput(body),
				AttachmentIDs: attIDs,
			})

		case step.typ == "PLANNER_RESPONSE":
			var blocks []domain.AssistantBlock
			if step.thinking != "" {
				blocks = append(blocks, domain.ThinkingBlock(step.thinking))
			}
			if step.content != "" {
				blocks = append(blocks, domain.TextBlock(step.content))
			}
			callIDs := make([]domain.ToolCallID, len(step.toolCalls))
			for i, tc := range step.toolCalls {
				cid := toolCallIDFor(base, i)
				callIDs[i] = cid
				blocks = append(blocks, domain.ToolCallBlock(cid, tc.name, tc.argumentsRaw))
			}

			stopReason := &domain.StopReason{Kind: domain.StopReasonEndTurn}
			if len(step.toolCalls) > 0 {
				stopReason = &domain.StopReason{Kind: domain.StopReasonToolUse}
			} else if step.status == "ERROR" || step.errText != "" {
				stopReason = &domain.StopReason{Kind: domain.StopReasonError}
			}

			appendNode(base, step.createdAt, domain.VisibilityVisible, true, &domain.AssistantPayload{
				Blocks:     blocks,
				Model:      nil,
				StopReason: stopReason,
				Usage:      step.usage,
			})

			for _, cid := range callIDs {
				outStep, ok := outputByCall[cid]
				if !ok {
					continue
				}
				outNodeID := baseNodeID(rawID, outStep.lineIndex)
				outText := outStep.content
				if outText == "" {
					outText = outStep.errText
				}
				outcome := domain.ToolSucceeded()
				if outStep.errText != "" || outStep.status == "ERROR" || outStep.status == "INVALID" {
					outcome = domain.ToolFailed(outStep.errText)
				}
				cm := callMeta[cid]
				toolName := cm.toolName
				if toolName == "" {
					toolName = outStep.typ
				}
				attIDs, refs := extractMediaAttachments(outNodeID, outStep.media)
				rawAttachments = append(rawAttachments, refs...)
				appendNode(outNodeID, outStep.createdAt, domain.VisibilityVisible, true, &domain.ToolResultPayload{
					ToolCallID:    cid,
					ToolName:      toolName,
					OutputText:    outText,
					AttachmentIDs: attIDs,
					AffectedPaths: cm.affectedPaths,
					Outcome:       outcome,
				})
			}

		case isToolOutputStep(step):
			if _, ok := paired[step.lineIndex]; ok {
				continue
			}
			body := step.content
			if body == "" {
				body = step.errText
			}
			if body == "" && len(step.media) == 0 {
				continue
			}
			outNodeID := domain.NodeID(string(base) + ":output")
			vis := domain.VisibilityVisible
			if body == "" {
				vis = domain.VisibilityHidden
			}
			_, refs := extractMediaAttachments(outNodeID, step.media)
			rawAttachments = append(rawAttachments, refs...)
			appendNode(outNodeID, step.createdAt, vis, false, &domain.SystemPayload{
				Kind:    domain.SystemEventOther,
				Content: body,
			})

		case step.typ == "SYSTEM_MESSAGE":
			body := step.content
			if body == "" {
				body = step.errText
			}
			appendNode(domain.NodeID(string(base)+":system"), step.createdAt, domain.VisibilityHidden, true, &domain.SystemPayload{
				Kind:    domain.SystemEventSystemReminder,
				Content: body,
			})

		case step.typ == "ERROR_MESSAGE":
			body := step.content
			if body == "" {
				body = step.errText
			}
			appendNode(domain.NodeID(string(base)+":error"), step.createdAt, domain.VisibilityVisible, false, &domain.SystemPayload{
				Kind:    domain.SystemEventErrorOrInterrupt,
				Content: body,
			})

		case step.typ == "CHECKPOINT":
			body := step.content
			if body == "" {
				body = step.errText
			}
			compactID := domain.NodeID(string(base) + ":compact")
			appendNode(compactID, step.createdAt, domain.VisibilityVisible, true, &domain.CompactPayload{
				Summary:         body,
				FirstKeptNodeID: compactID,
				Usage:           step.usage,
			})

		default:
			body := step.content
			if body == "" {
				body = step.errText
			}
			appendNode(domain.NodeID(string(base)+":other"), step.createdAt, domain.VisibilityHidden, false, &domain.SystemPayload{
				Kind:    domain.SystemEventOther,
				Content: body,
			})
		}
	}

	if len(nodes) == 0 || !domain.HasSubstantiveNodes(nodes) {
		return domain.ExtractedSessionDraft{}, false
	}

	title := meta.Title
	if title == "" && firstUserText != "" {
		title = fallbackTitleFromText(firstUserText)
	}

	identity := domain.PrimaryIdentity()
	if meta.ParentRawID != "" && meta.ParentRawID != rawID {
		parentSessionID := domain.DeriveSessionID(candidate.Locator.SourceKind, candidate.Locator.ScopeKey, meta.ParentRawID)
		identity = domain.SubagentIdentity(parentSessionID, meta.ParentRawID, "")
	}

	startedAt := fallbackStart.UTC()
	if firstAt != nil {
		startedAt = *firstAt
	}

	draft := domain.ExtractedSessionDraft{
		Locator:           candidate.Locator,
		RawSessionID:      rawID,
		Title:             title,
		ProjectDir:        meta.ProjectDir,
		StartedAt:         startedAt,
		EndedAt:           lastAt,
		TerminalStatus:    deriveTerminalStatus(scan.steps, scan.hadIncompleteTail),
		Identity:          identity,
		Origin:            domain.DirectOrigin(),
		Mode:              domain.SessionModeStandard,
		RootNodeID:        nodes[0].ID,
		ActiveHeadID:      nodes[len(nodes)-1].ID,
		Nodes:             nodes,
		RawAttachments:    rawAttachments,
		Fingerprint:       fingerprint,
		Fidelity:          candidate.Fidelity,
		Cursor:            encodeCursor(candidate.Fidelity, meta),
		HadIncompleteTail: scan.hadIncompleteTail,
	}
	return draft, true
}

func deriveTerminalStatus(steps []parsedStep, hadIncompleteTail bool) domain.TerminalStatus {
	if hadIncompleteTail || len(steps) == 0 {
		return domain.TerminalStatusInProgressOrUnknown
	}
	last := steps[len(steps)-1]
	if last.typ == "ERROR_MESSAGE" || last.status == "ERROR" {
		return domain.TerminalStatusErrorAborted
	}
	if last.typ == "PLANNER_RESPONSE" && last.status == "DONE" {
		return domain.TerminalStatusCompleted
	}
	return domain.TerminalStatusInProgressOrUnknown
}

func fallbackTitleFromText(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	return truncateRunes(collapsed, 80)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func computeContentFingerprint(steps []parsedStep, meta CachedSummaryMeta, fidelity domain.SourceFidelity) domain.ContentHash {
	h := sha256.New()
	writeLenPrefixed := func(b []byte) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(b)
	}
	writeStr := func(s string) {
		writeLenPrefixed([]byte(s))
	}

	writeStr("engram:antigravity:fp:v1")
	writeStr(string(fidelity))
	writeStr(meta.Title)
	writeStr(meta.ProjectDir)
	writeStr(string(meta.ParentRawID))
	if meta.IsSubagent {
		writeStr("1")
	} else {
		writeStr("0")
	}
	for _, s := range steps {
		writeLenPrefixed(s.rawFrame)
	}
	return domain.ContentHash(hex.EncodeToString(h.Sum(nil)))
}
