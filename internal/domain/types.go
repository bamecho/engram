package domain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"
)

type (
	SessionID    string
	RawSessionID string
	ScopeKey     string
	NodeID       string
	ToolCallID   string
	AttachmentID string
	ContentHash  string
	MediaType    string
	OpaqueCursor string
)

type SourceKind string

const (
	SourceKindAntigravityDesktop SourceKind = "antigravity_desktop"
	SourceKindAntigravityCLI     SourceKind = "antigravity_cli"
	SourceKindZCode              SourceKind = "zcode"
)

func AllSourceKinds() []SourceKind {
	return []SourceKind{
		SourceKindAntigravityDesktop,
		SourceKindAntigravityCLI,
		SourceKindZCode,
	}
}

func (k SourceKind) Valid() bool {
	switch k {
	case SourceKindAntigravityDesktop, SourceKindAntigravityCLI, SourceKindZCode:
		return true
	default:
		return false
	}
}

// DeriveSessionID deterministically hashes (sourceKind, scopeKey, rawSessionID)
// using length-prefixed encoding so distinct tuples never collide (R2).
func DeriveSessionID(sourceKind SourceKind, scopeKey ScopeKey, rawSessionID RawSessionID) SessionID {
	const tag = "engram:session:v1"
	totalLen := 4*8 + len(tag) + len(sourceKind) + len(scopeKey) + len(rawSessionID)
	var stackBuf [256]byte
	var buf []byte
	if totalLen <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, totalLen)
	}
	appendField := func(s string) {
		buf = binary.BigEndian.AppendUint64(buf, uint64(len(s)))
		buf = append(buf, s...)
	}
	appendField(tag)
	appendField(string(sourceKind))
	appendField(string(scopeKey))
	appendField(string(rawSessionID))
	sum := sha256.Sum256(buf)
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum[:])
	return SessionID(hexBuf[:])
}

type SourceFidelity string

const (
	SourceFidelityFull          SourceFidelity = "full"
	SourceFidelityTruncatedOnly SourceFidelity = "truncated_only"
)

func (f SourceFidelity) Valid() bool {
	switch f {
	case SourceFidelityFull, SourceFidelityTruncatedOnly:
		return true
	default:
		return false
	}
}

func (f SourceFidelity) FidelityRank() int {
	switch f {
	case SourceFidelityFull:
		return 2
	case SourceFidelityTruncatedOnly:
		return 1
	default:
		return 0
	}
}

// CanOverwrite enforces the R4 anti-downgrade guard: TruncatedOnly must never
// overwrite an existing Full archive.
func (f SourceFidelity) CanOverwrite(existing SourceFidelity) bool {
	if !f.Valid() {
		return false
	}
	if existing == "" {
		return true
	}
	if !existing.Valid() {
		return false
	}
	return f.FidelityRank() >= existing.FidelityRank()
}

type SourceStatus string

const (
	SourceStatusOnline  SourceStatus = "online"
	SourceStatusMissing SourceStatus = "missing"
)

func (s SourceStatus) Valid() bool {
	switch s {
	case SourceStatusOnline, SourceStatusMissing:
		return true
	default:
		return false
	}
}

type SessionMode string

const (
	SessionModeStandard SessionMode = "standard"
	SessionModeSideChat SessionMode = "side_chat"
)

func (m SessionMode) Valid() bool {
	switch m {
	case SessionModeStandard, SessionModeSideChat:
		return true
	default:
		return false
	}
}

type TerminalStatus string

const (
	TerminalStatusCompleted           TerminalStatus = "completed"
	TerminalStatusInProgressOrUnknown TerminalStatus = "in_progress_or_unknown"
	TerminalStatusUserInterrupted     TerminalStatus = "user_interrupted"
	TerminalStatusErrorAborted        TerminalStatus = "error_aborted"
)

func (s TerminalStatus) Valid() bool {
	switch s {
	case TerminalStatusCompleted,
		TerminalStatusInProgressOrUnknown,
		TerminalStatusUserInterrupted,
		TerminalStatusErrorAborted:
		return true
	default:
		return false
	}
}

type Visibility string

const (
	VisibilityVisible Visibility = "visible"
	VisibilityHidden  Visibility = "hidden"
)

func (v Visibility) Valid() bool {
	switch v {
	case VisibilityVisible, VisibilityHidden:
		return true
	default:
		return false
	}
}

type StopReasonKind string

const (
	StopReasonEndTurn     StopReasonKind = "end_turn"
	StopReasonToolUse     StopReasonKind = "tool_use"
	StopReasonMaxTokens   StopReasonKind = "max_tokens"
	StopReasonInterrupted StopReasonKind = "interrupted"
	StopReasonError       StopReasonKind = "error"
	StopReasonOther       StopReasonKind = "other"
)

type StopReason struct {
	Kind  StopReasonKind `json:"kind"`
	Label string         `json:"label,omitempty"`
}

func (r StopReason) Valid() bool {
	switch r.Kind {
	case StopReasonEndTurn,
		StopReasonToolUse,
		StopReasonMaxTokens,
		StopReasonInterrupted,
		StopReasonError:
		return r.Label == ""
	case StopReasonOther:
		return strings.TrimSpace(r.Label) != ""
	default:
		return false
	}
}

type SystemEventKind string

const (
	SystemEventSystemPrompt        SystemEventKind = "system_prompt"
	SystemEventSystemReminder      SystemEventKind = "system_reminder"
	SystemEventSkillInjection      SystemEventKind = "skill_injection"
	SystemEventErrorOrInterrupt    SystemEventKind = "error_or_interrupt"
	SystemEventConfigOrModelChange SystemEventKind = "config_or_model_change"
	SystemEventStandaloneBilling   SystemEventKind = "standalone_billing"
	SystemEventOther               SystemEventKind = "other"
)

func (k SystemEventKind) Valid() bool {
	switch k {
	case SystemEventSystemPrompt,
		SystemEventSystemReminder,
		SystemEventSkillInjection,
		SystemEventErrorOrInterrupt,
		SystemEventConfigOrModelChange,
		SystemEventStandaloneBilling,
		SystemEventOther:
		return true
	default:
		return false
	}
}

type SubagentDeletePolicy string

const (
	SubagentDeleteRequireDecision SubagentDeletePolicy = "require_decision"
	SubagentDeleteDetachChildren  SubagentDeletePolicy = "detach_children"
	SubagentDeleteCascadeChildren SubagentDeletePolicy = "cascade_children"
)

func (p SubagentDeletePolicy) Valid() bool {
	switch p {
	case SubagentDeleteRequireDecision,
		SubagentDeleteDetachChildren,
		SubagentDeleteCascadeChildren:
		return true
	default:
		return false
	}
}

type TokenUsage struct {
	// InputTokens is normalized to exclude CacheReadTokens (R7).
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
}

func (u TokenUsage) Add(other TokenUsage) TokenUsage {
	return TokenUsage{
		InputTokens:      u.InputTokens + other.InputTokens,
		OutputTokens:     u.OutputTokens + other.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + other.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + other.CacheWriteTokens,
		ReasoningTokens:  u.ReasoningTokens + other.ReasoningTokens,
	}
}

func (u TokenUsage) IsZero() bool {
	return u.InputTokens == 0 &&
		u.OutputTokens == 0 &&
		u.CacheReadTokens == 0 &&
		u.CacheWriteTokens == 0 &&
		u.ReasoningTokens == 0
}

func (u TokenUsage) Valid() bool {
	return u.InputTokens >= 0 &&
		u.OutputTokens >= 0 &&
		u.CacheReadTokens >= 0 &&
		u.CacheWriteTokens >= 0 &&
		u.ReasoningTokens >= 0
}

// NormalizeInputIncludingCache converts a raw input count that already includes
// cache reads into canonical InputTokens, floored at 0 (R7).
func NormalizeInputIncludingCache(rawInput, cacheRead int64) int64 {
	if cacheRead < 0 {
		cacheRead = 0
	}
	normalized := rawInput - cacheRead
	if normalized < 0 {
		return 0
	}
	return normalized
}

type ModelIdentity struct {
	Provider string `json:"provider,omitempty"`
	ModelID  string `json:"model_id"`
	Variant  string `json:"variant,omitempty"`
}

type NodeContextCues struct {
	WorkingDir string `json:"working_dir,omitempty"`
	GitBranch  string `json:"git_branch,omitempty"`
}

type NodeBookmark struct {
	NodeID    NodeID    `json:"node_id"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}
