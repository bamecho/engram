package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func makeValidSession() *Session {
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	kind := SourceKindZCode
	scope := ScopeKey("/home/dev/.zcode/cli/db/db.sqlite")
	rawID := RawSessionID("sess-001")
	dur := int64(420)
	exitZero := 0

	return &Session{
		ID:             DeriveSessionID(kind, scope, rawID),
		SourceKind:     kind,
		ScopeKey:       scope,
		RawSessionID:   rawID,
		Title:          "Fix auth flow",
		ProjectDir:     "/work/engram",
		StartedAt:      now,
		EndedAt:        &now,
		TerminalStatus: TerminalStatusCompleted,
		SourceStatus:   SourceStatusOnline,
		Identity:       PrimaryIdentity(),
		Origin:         DirectOrigin(),
		Mode:           SessionModeStandard,
		RootNodeID:     "n1",
		ActiveHeadID:   "n6",
		Nodes: []Node{
			{
				ID:             "n1",
				Ordinal:        0,
				CreatedAt:      &now,
				Visibility:     VisibilityHidden,
				InModelContext: true,
				Payload: &SystemPayload{
					Kind:    SystemEventSystemPrompt,
					Content: "system prompt",
				},
			},
			{
				ID:             "n2",
				ParentID:       "n1",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &UserPayload{
					Input:         PromptInput("Check screenshot"),
					AttachmentIDs: []AttachmentID{"att-1"},
				},
			},
			{
				ID:             "n3",
				ParentID:       "n2",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &AssistantPayload{
					Blocks: []AssistantBlock{
						ThinkingBlock("Inspecting image"),
						TextBlock("Running command"),
						ToolCallBlock("tc-1", "bash", `{"cmd":"ls"}`),
					},
					Model:      &ModelIdentity{Provider: "anthropic", ModelID: "claude-sonnet-4"},
					StopReason: &StopReason{Kind: StopReasonToolUse},
					DurationMs: &dur,
					Usage: &TokenUsage{
						InputTokens:      120,
						OutputTokens:     45,
						CacheReadTokens:  800,
						CacheWriteTokens: 50,
						ReasoningTokens:  10,
					},
				},
			},
			{
				ID:             "n4",
				ParentID:       "n3",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &ToolResultPayload{
					ToolCallID:    "tc-1",
					ToolName:      "bash",
					OutputText:    "ok",
					AttachmentIDs: []AttachmentID{"att-2"},
					AffectedPaths: []string{"/work/engram/main.go"},
					Outcome:       ToolSucceeded(),
					NestedUsage:   &TokenUsage{InputTokens: 10, OutputTokens: 5},
				},
			},
			{
				ID:             "n5",
				ParentID:       "n4",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: false,
				Payload: &SystemPayload{
					Kind:    SystemEventConfigOrModelChange,
					Content: "switched model",
				},
			},
			{
				ID:             "n6",
				ParentID:       "n5",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &CompactPayload{
					Summary:         "Compacted earlier turns",
					FirstKeptNodeID: "n4",
					Usage:           &TokenUsage{InputTokens: 30, OutputTokens: 20},
				},
			},
			{
				ID:             "n3-alt",
				ParentID:       "n2",
				Ordinal:        1,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &UserPayload{
					Input: DirectCommandInput("git status", "clean", &exitZero),
				},
			},
			{
				ID:             "n4-alt",
				ParentID:       "n3-alt",
				Ordinal:        0,
				Visibility:     VisibilityVisible,
				InModelContext: true,
				Payload: &BranchSummaryPayload{
					Summary:    "Summary of main branch",
					FromNodeID: "n4",
				},
			},
			{
				ID:             "n5-alt",
				ParentID:       "n4-alt",
				Ordinal:        0,
				Visibility:     VisibilityHidden,
				InModelContext: false,
				Payload: &ContextEditPayload{
					TargetNodeID: "n3-alt",
					Operation:    ReplaceEdit("redacted output"),
				},
			},
		},
		Attachments: []SessionAttachment{
			{
				AttachmentID: "att-1",
				NodeID:       "n2",
				MediaType:    "image/png",
				OriginalName: "screen.png",
				OriginalPath: "/tmp/screen.png",
				State:        ArchivedAttachmentState("abcdef0123456789", 1024),
			},
			{
				AttachmentID: "att-2",
				NodeID:       "n4",
				MediaType:    "image/jpeg",
				OriginalPath: "/tmp/missing.jpg",
				State:        MissingAttachmentState("file not found on source"),
			},
		},
		Bookmarks: []NodeBookmark{
			{NodeID: "n4", Label: "key tool result", CreatedAt: now},
		},
		SyncState: SyncState{
			Fingerprint:  "deadbeef",
			Fidelity:     SourceFidelityFull,
			LastSyncedAt: now,
		},
	}
}

func TestDeriveSessionID_R2(t *testing.T) {
	id1 := DeriveSessionID(SourceKindAntigravityDesktop, "/home/u/.gemini/antigravity", "conv-1")
	id2 := DeriveSessionID(SourceKindAntigravityDesktop, "/home/u/.gemini/antigravity", "conv-1")
	if id1 != id2 {
		t.Fatalf("DeriveSessionID not deterministic: %q != %q", id1, id2)
	}
	if len(id1) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got len %d (%q)", len(id1), id1)
	}

	diffSource := DeriveSessionID(SourceKindAntigravityCLI, "/home/u/.gemini/antigravity", "conv-1")
	if id1 == diffSource {
		t.Fatalf("different sourceKind must not collide")
	}

	diffScope := DeriveSessionID(SourceKindAntigravityDesktop, "/other/.gemini/antigravity", "conv-1")
	if id1 == diffScope {
		t.Fatalf("different scopeKey must not collide")
	}

	diffRaw := DeriveSessionID(SourceKindAntigravityDesktop, "/home/u/.gemini/antigravity", "conv-2")
	if id1 == diffRaw {
		t.Fatalf("different rawSessionID must not collide")
	}

	// Length-prefixed encoding must prevent boundary shifting collisions.
	splitA := DeriveSessionID(SourceKindZCode, "a:b", "c")
	splitB := DeriveSessionID(SourceKindZCode, "a", "b:c")
	if splitA == splitB {
		t.Fatalf("boundary shift collision between (%q,%q) and (%q,%q)", "a:b", "c", "a", "b:c")
	}

	nulA := DeriveSessionID(SourceKindZCode, "a\x00b", "c")
	nulB := DeriveSessionID(SourceKindZCode, "a", "b\x00c")
	if nulA == nulB {
		t.Fatalf("NUL delimiter collision detected")
	}
}

func TestSourceFidelity_R4(t *testing.T) {
	if SourceFidelityFull.FidelityRank() <= SourceFidelityTruncatedOnly.FidelityRank() {
		t.Fatalf("Full must rank higher than TruncatedOnly")
	}

	cases := []struct {
		name     string
		incoming SourceFidelity
		existing SourceFidelity
		want     bool
	}{
		{"full over empty", SourceFidelityFull, "", true},
		{"full over full", SourceFidelityFull, SourceFidelityFull, true},
		{"truncated blocked by full", SourceFidelityTruncatedOnly, SourceFidelityFull, false},
		{"invalid incoming", SourceFidelity("bogus"), SourceFidelityFull, false},
		{"invalid existing", SourceFidelityFull, SourceFidelity("bogus"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.incoming.CanOverwrite(tc.existing); got != tc.want {
				t.Fatalf("(%q).CanOverwrite(%q) = %v, want %v", tc.incoming, tc.existing, got, tc.want)
			}
		})
	}
}

func TestTokenUsage_R7(t *testing.T) {
	normCases := []struct {
		rawInput  int64
		cacheRead int64
		want      int64
	}{
		{1000, 400, 600},
		{400, 400, 0},
		{300, 400, 0},
		{0, 0, 0},
		{-10, 5, 0},
		{100, -25, 100},
	}
	for _, tc := range normCases {
		if got := NormalizeInputIncludingCache(tc.rawInput, tc.cacheRead); got != tc.want {
			t.Fatalf("NormalizeInputIncludingCache(%d, %d) = %d, want %d", tc.rawInput, tc.cacheRead, got, tc.want)
		}
	}

	a := TokenUsage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 30, CacheWriteTokens: 40, ReasoningTokens: 50}
	b := TokenUsage{InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4, ReasoningTokens: 5}
	got := a.Add(b)
	want := TokenUsage{InputTokens: 11, OutputTokens: 22, CacheReadTokens: 33, CacheWriteTokens: 44, ReasoningTokens: 55}
	if got != want {
		t.Fatalf("Add = %+v, want %+v", got, want)
	}
	if !a.Valid() || (TokenUsage{InputTokens: -1}).Valid() || (TokenUsage{ReasoningTokens: -1}).Valid() {
		t.Fatalf("TokenUsage.Valid check failed")
	}
	if !(TokenUsage{}).IsZero() || a.IsZero() {
		t.Fatalf("TokenUsage.IsZero check failed")
	}
}

func TestValidateSessionTree_ValidAndFullCompactAndOrthogonalStates(t *testing.T) {
	s := makeValidSession()
	if err := ValidateSessionTree(s); err != nil {
		t.Fatalf("valid session rejected: %v", err)
	}

	// Self-referencing full compaction (Compact.FirstKeptNodeID == Compact node ID) is valid per R6/PRD 3.1.
	s.Nodes[5].Payload = &CompactPayload{
		Summary:         "Full compaction",
		FirstKeptNodeID: "n6",
	}
	if err := ValidateSessionTree(s); err != nil {
		t.Fatalf("full compaction pointing to self must be valid: %v", err)
	}

	// Verify all 4 orthogonal combinations of Visibility x InModelContext round-trip via JSON.
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal session: %v", err)
	}
	var decoded Session
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal session: %v", err)
	}
	if err := ValidateSessionTree(&decoded); err != nil {
		t.Fatalf("decoded session failed validation: %v", err)
	}
	// n1: Hidden + InModelContext=true, n5: Visible + InModelContext=false, n5-alt: Hidden + InModelContext=false, n2: Visible + InModelContext=true.
	checkDim := func(idx int, vis Visibility, inCtx bool) {
		n := decoded.Nodes[idx]
		if n.Visibility != vis || n.InModelContext != inCtx {
			t.Fatalf("node %s dimensions changed after JSON round-trip: got (%s, %v), want (%s, %v)",
				n.ID, n.Visibility, n.InModelContext, vis, inCtx)
		}
	}
	checkDim(0, VisibilityHidden, true)
	checkDim(1, VisibilityVisible, true)
	checkDim(4, VisibilityVisible, false)
	checkDim(8, VisibilityHidden, false)
}

func TestValidateSessionTree_InvalidShapes_R6_R8_R9(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *Session)
	}{
		{
			name:   "mismatched session id",
			mutate: func(s *Session) { s.ID = "not-derived" },
		},
		{
			name: "negative ordinal",
			mutate: func(s *Session) {
				s.Nodes[1].Ordinal = -1
			},
		},
		{
			name: "invalid visibility",
			mutate: func(s *Session) {
				s.Nodes[1].Visibility = "ghost"
			},
		},
		{
			name: "negative usage tokens",
			mutate: func(s *Session) {
				s.Nodes[2].Payload.(*AssistantPayload).Usage.OutputTokens = -5
			},
		},
		{
			name: "invalid replace edit with empty content",
			mutate: func(s *Session) {
				s.Nodes[8].Payload = &ContextEditPayload{
					TargetNodeID: "n3-alt",
					Operation:    EditOperation{Kind: EditOperationReplace, Content: ""},
				}
			},
		},
		{
			name: "root_node_id mismatch",
			mutate: func(s *Session) {
				s.RootNodeID = "n2"
			},
		},
		{
			name: "dangling parent_id",
			mutate: func(s *Session) {
				s.Nodes[1].ParentID = "does-not-exist"
			},
		},
		{
			name: "disconnected cycle component",
			mutate: func(s *Session) {
				s.Nodes = append(s.Nodes,
					Node{ID: "cx1", ParentID: "cx2", Visibility: VisibilityVisible, Payload: &UserPayload{Input: PromptInput("a")}},
					Node{ID: "cx2", ParentID: "cx1", Visibility: VisibilityVisible, Payload: &UserPayload{Input: PromptInput("b")}},
				)
			},
		},
		{
			name: "invalid active_head_id",
			mutate: func(s *Session) {
				s.ActiveHeadID = "missing-head"
			},
		},
		{
			name: "compact first_kept_node_id missing",
			mutate: func(s *Session) {
				s.Nodes[5].Payload = &CompactPayload{Summary: "s", FirstKeptNodeID: "nope"}
			},
		},
		{
			name: "compact first_kept_node_id on sibling branch (off-path)",
			mutate: func(s *Session) {
				s.Nodes[5].Payload = &CompactPayload{Summary: "s", FirstKeptNodeID: "n3-alt"}
			},
		},
		{
			name: "compact first_kept_node_id is descendant (not ancestor-or-self)",
			mutate: func(s *Session) {
				s.Nodes = append(s.Nodes, Node{
					ID:         "n7",
					ParentID:   "n6",
					Visibility: VisibilityVisible,
					Payload:    &UserPayload{Input: PromptInput("after compact")},
				})
				s.Nodes[5].Payload = &CompactPayload{Summary: "s", FirstKeptNodeID: "n7"}
			},
		},
		{
			name: "branch_summary from_node_id missing",
			mutate: func(s *Session) {
				s.Nodes[7].Payload = &BranchSummaryPayload{Summary: "s", FromNodeID: "missing"}
			},
		},
		{
			name: "context_edit target_node_id missing",
			mutate: func(s *Session) {
				s.Nodes[8].Payload = &ContextEditPayload{TargetNodeID: "missing", Operation: OmitEdit()}
			},
		},
		{
			name: "tool_result payload missing attachment ref",
			mutate: func(s *Session) {
				s.Nodes[3].Payload.(*ToolResultPayload).AttachmentIDs = []AttachmentID{"missing-att"}
			},
		},
		{
			name: "attachment bound to wrong node",
			mutate: func(s *Session) {
				s.Attachments[0].NodeID = "n3"
			},
		},
		{
			name: "archived attachment empty content hash",
			mutate: func(s *Session) {
				s.Attachments[0].State = ArchivedAttachmentState("", 10)
			},
		},
		{
			name: "archived attachment negative byte size",
			mutate: func(s *Session) {
				s.Attachments[0].State = ArchivedAttachmentState("abc", -1)
			},
		},
		{
			name: "missing_on_source attachment empty reason",
			mutate: func(s *Session) {
				s.Attachments[1].State = MissingAttachmentState("   ")
			},
		},
		{
			name: "bookmark references missing node",
			mutate: func(s *Session) {
				s.Bookmarks = []NodeBookmark{{NodeID: "no-such-node", Label: "x"}}
			},
		},
		{
			name: "subagent missing parent_session_id",
			mutate: func(s *Session) {
				s.Identity = SessionIdentity{Kind: SessionIdentitySubagent, ParentRawID: "p-raw"}
			},
		},
		{
			name: "subagent missing parent_raw_id",
			mutate: func(s *Session) {
				s.Identity = SessionIdentity{Kind: SessionIdentitySubagent, ParentSessionID: "parent-id"}
			},
		},
		{
			name: "subagent self parent",
			mutate: func(s *Session) {
				s.Identity = SubagentIdentity(s.ID, "p-raw", "")
			},
		},
		{
			name: "forked_from missing source_session_id",
			mutate: func(s *Session) {
				s.Origin = SessionOrigin{Kind: SessionOriginForkedFrom}
			},
		},
		{
			name: "handed_off_from missing source_session_id",
			mutate: func(s *Session) {
				s.Origin = SessionOrigin{Kind: SessionOriginHandedOffFrom}
			},
		},
		{
			name: "handed_off_from with source_node_id rejected",
			mutate: func(s *Session) {
				s.Origin = SessionOrigin{Kind: SessionOriginHandedOffFrom, SourceSessionID: "other", SourceNodeID: "n1"}
			},
		},
		{
			name: "empty session mode rejected",
			mutate: func(s *Session) {
				s.Mode = ""
			},
		},
		{
			name: "invalid session mode rejected",
			mutate: func(s *Session) {
				s.Mode = SessionMode("unknown_mode")
			},
		},
		{
			name: "user payload with invalid file reference rejected",
			mutate: func(s *Session) {
				s.Nodes[1].Payload.(*UserPayload).ReferencedFiles = []FileReference{
					{Path: "   ", Filename: "\t", MediaType: "text/plain"},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s *Session
			if tc.mutate != nil {
				s = makeValidSession()
				tc.mutate(s)
			}
			err := ValidateSessionTree(s)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrTreeInvariantViolation) {
				t.Fatalf("expected ErrTreeInvariantViolation, got %v", err)
			}
			var vErr *TreeInvariantViolationError
			if !errors.As(err, &vErr) || vErr.Reason == "" {
				t.Fatalf("expected *TreeInvariantViolationError with reason, got %T (%v)", err, err)
			}
		})
	}
}

func TestValidateSessionTree_ValidR9IdentityAndOrigin(t *testing.T) {
	parentID := DeriveSessionID(SourceKindZCode, "/db", "parent-raw")

	sub := makeValidSession()
	sub.Identity = SubagentIdentity(parentID, "parent-raw", "tc-99")
	if err := ValidateSessionTree(sub); err != nil {
		t.Fatalf("valid subagent rejected: %v", err)
	}

	fork := makeValidSession()
	fork.Origin = ForkedFromOrigin(parentID, "n12")
	if err := ValidateSessionTree(fork); err != nil {
		t.Fatalf("valid forked session rejected: %v", err)
	}

	handoff := makeValidSession()
	handoff.Origin = HandedOffFromOrigin(parentID)
	if err := ValidateSessionTree(handoff); err != nil {
		t.Fatalf("valid handoff session rejected: %v", err)
	}
}

func TestSessionHelpers_TreeNavigationAndEmptyShell(t *testing.T) {
	s := makeValidSession()

	active := s.ActivePath()
	wantActive := []NodeID{"n1", "n2", "n3", "n4", "n5", "n6"}
	if len(active) != len(wantActive) {
		t.Fatalf("ActivePath len = %d, want %d", len(active), len(wantActive))
	}
	for i, id := range wantActive {
		if active[i].ID != id {
			t.Fatalf("ActivePath[%d] = %q, want %q", i, active[i].ID, id)
		}
	}

	altPath, ok := s.PathTo("n5-alt")
	if !ok || len(altPath) != 5 || altPath[0].ID != "n1" || altPath[4].ID != "n5-alt" {
		t.Fatalf("PathTo(n5-alt) unexpected: ok=%v len=%d", ok, len(altPath))
	}

	leaves := s.BranchLeaves()
	if len(leaves) != 2 || leaves[0] != "n6" || leaves[1] != "n5-alt" {
		t.Fatalf("BranchLeaves = %v, want [n6 n5-alt]", leaves)
	}

	points := s.BranchPoints()
	if len(points) != 1 || points[0].ForkNodeID != "n2" {
		t.Fatalf("BranchPoints = %+v, want fork at n2", points)
	}
	if len(points[0].BranchHeadIDs) != 2 || points[0].BranchHeadIDs[0] != "n6" || points[0].BranchHeadIDs[1] != "n5-alt" {
		t.Fatalf("BranchHeadIDs = %v, want [n6 n5-alt]", points[0].BranchHeadIDs)
	}

	if !s.HasSubstantiveContent() {
		t.Fatalf("expected substantive session")
	}

	emptyShell := &Session{
		Nodes: []Node{
			{ID: "s1", Visibility: VisibilityHidden, Payload: &SystemPayload{Kind: SystemEventOther, Content: "heartbeat"}},
			{ID: "s2", ParentID: "s1", Visibility: VisibilityVisible, Payload: &UserPayload{Input: PromptInput("   ")}},
		},
	}
	if emptyShell.HasSubstantiveContent() {
		t.Fatalf("expected heartbeat + whitespace prompt to be empty shell")
	}

	refOnly := []Node{
		{
			ID:         "r1",
			Visibility: VisibilityVisible,
			Payload: &UserPayload{
				Input: PromptInput("   "),
				ReferencedFiles: []FileReference{
					{Path: "/work/engram/README.md", Filename: "README.md", MediaType: "text/markdown"},
				},
			},
		},
	}
	if !HasSubstantiveNodes(refOnly) {
		t.Fatalf("expected user node with referenced_files to be substantive")
	}
}

func TestSessionModeAndBuildSessionFromDraft(t *testing.T) {
	if !SessionModeStandard.Valid() || !SessionModeSideChat.Valid() {
		t.Fatalf("expected standard and side_chat session modes to be valid")
	}
	if SessionMode("").Valid() || SessionMode("ephemeral").Valid() {
		t.Fatalf("expected empty and unknown session modes to be invalid")
	}

	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	baseDraft := func(mode SessionMode) SessionDraft {
		return SessionDraft{
			Draft: ExtractedSessionDraft{
				Locator: SourceLocator{
					SourceKind: SourceKindZCode,
					ScopeKey:   "/home/dev/.zcode/db.sqlite",
					SourcePath: "/home/dev/.zcode/db.sqlite",
				},
				RawSessionID:   "raw-mode-1",
				StartedAt:      now,
				TerminalStatus: TerminalStatusCompleted,
				Identity:       PrimaryIdentity(),
				Origin:         DirectOrigin(),
				Mode:           mode,
				RootNodeID:     "n1",
				ActiveHeadID:   "n1",
				Nodes: []Node{
					{
						ID:             "n1",
						Visibility:     VisibilityVisible,
						InModelContext: true,
						Payload:        &UserPayload{Input: PromptInput("hi")},
					},
				},
				Fingerprint: "fp-1",
				Fidelity:    SourceFidelityFull,
			},
		}
	}

	defaulted := BuildSessionFromDraft(baseDraft(""), SourceStatusOnline, now)
	if defaulted.Mode != SessionModeStandard {
		t.Fatalf("BuildSessionFromDraft empty mode = %q, want %q", defaulted.Mode, SessionModeStandard)
	}
	if err := ValidateSessionTree(&defaulted); err != nil {
		t.Fatalf("defaulted session failed validation: %v", err)
	}

	sideChat := BuildSessionFromDraft(baseDraft(SessionModeSideChat), SourceStatusOnline, now)
	if sideChat.Mode != SessionModeSideChat {
		t.Fatalf("BuildSessionFromDraft side_chat mode = %q, want %q", sideChat.Mode, SessionModeSideChat)
	}
	if err := ValidateSessionTree(&sideChat); err != nil {
		t.Fatalf("side_chat session failed validation: %v", err)
	}

	raw, err := json.Marshal(sideChat)
	if err != nil {
		t.Fatalf("marshal side_chat session: %v", err)
	}
	var decoded Session
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal side_chat session: %v", err)
	}
	if decoded.Mode != SessionModeSideChat {
		t.Fatalf("decoded mode = %q, want %q", decoded.Mode, SessionModeSideChat)
	}

	invalid := BuildSessionFromDraft(baseDraft(SessionMode("bogus")), SourceStatusOnline, now)
	if err := ValidateSessionTree(&invalid); !errors.Is(err, ErrTreeInvariantViolation) {
		t.Fatalf("expected ErrTreeInvariantViolation for invalid draft mode, got %v", err)
	}

	modeFilter := SessionModeSideChat
	filter := SessionFilter{Mode: &modeFilter}
	summary := SessionSummary{ID: sideChat.ID, SourceKind: sideChat.SourceKind, Mode: SessionModeSideChat}
	if filter.Mode == nil || *filter.Mode != SessionModeSideChat || summary.Mode != SessionModeSideChat {
		t.Fatalf("expected Mode field on SessionFilter and SessionSummary")
	}
}

func TestFileReferenceAndUserPayloadReferencedFiles(t *testing.T) {
	validRefs := []FileReference{
		{Path: "/repo/main.go"},
		{Filename: "README.md"},
		{Path: "/repo/README.md", Filename: "README.md", MediaType: "text/markdown"},
	}
	for i, ref := range validRefs {
		if err := ref.Validate(); err != nil {
			t.Fatalf("valid FileReference[%d] rejected: %v", i, err)
		}
	}

	invalidRefs := []FileReference{
		{},
		{MediaType: "text/plain"},
		{Path: "   ", Filename: "\n\t"},
	}
	for i, ref := range invalidRefs {
		if err := ref.Validate(); err == nil {
			t.Fatalf("invalid FileReference[%d] accepted: %+v", i, ref)
		}
	}

	payload := &UserPayload{
		Input:           PromptInput("Summarize attached files"),
		ReferencedFiles: validRefs,
	}
	if err := payload.Validate(); err != nil {
		t.Fatalf("valid UserPayload with referenced_files rejected: %v", err)
	}

	node := Node{
		ID:             "u-ref",
		Visibility:     VisibilityVisible,
		InModelContext: true,
		Payload:        payload,
	}
	raw, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("marshal node with referenced_files: %v", err)
	}
	var decoded Node
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal node with referenced_files: %v", err)
	}
	up, ok := decoded.Payload.(*UserPayload)
	if !ok || len(up.ReferencedFiles) != len(validRefs) {
		t.Fatalf("unexpected decoded UserPayload: %+v", decoded.Payload)
	}
	if up.ReferencedFiles[2] != validRefs[2] {
		t.Fatalf("decoded FileReference = %+v, want %+v", up.ReferencedFiles[2], validRefs[2])
	}
}

func TestAttachmentSourceValidation(t *testing.T) {
	validCases := []struct {
		name string
		src  AttachmentSource
	}{
		{"inline bytes", InlineAttachmentSource([]byte{1, 2}, "image/png", "a.png")},
		{"local file", LocalFileAttachmentSource("/tmp/a.png", "image/png", "a.png")},
		{"unresolved minimal", UnresolvedAttachmentSource("unknown media payload", "", "")},
		{"unresolved with media type", UnresolvedAttachmentSource("unsupported step.media", "image/webp", "clip.webp")},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.src.Validate(); err != nil {
				t.Fatalf("expected valid attachment source, got %v", err)
			}
		})
	}

	invalidCases := []struct {
		name string
		src  AttachmentSource
	}{
		{"inline missing media type", InlineAttachmentSource([]byte{1}, "", "a.png")},
		{"inline with path", AttachmentSource{Kind: AttachmentSourceInlineBytes, MediaType: "image/png", Path: "/a"}},
		{"inline with reason", AttachmentSource{Kind: AttachmentSourceInlineBytes, MediaType: "image/png", Reason: "err"}},
		{"local file missing media type", LocalFileAttachmentSource("/tmp/a.png", "", "")},
		{"local file missing path", LocalFileAttachmentSource("   ", "image/png", "")},
		{"local file with bytes", AttachmentSource{Kind: AttachmentSourceLocalFile, Path: "/a", MediaType: "image/png", Bytes: []byte{1}}},
		{"local file with reason", AttachmentSource{Kind: AttachmentSourceLocalFile, Path: "/a", MediaType: "image/png", Reason: "err"}},
		{"unresolved empty reason", UnresolvedAttachmentSource("   ", "", "")},
		{"unresolved with path", AttachmentSource{Kind: AttachmentSourceUnresolved, Reason: "x", Path: "/a"}},
		{"unresolved with bytes", AttachmentSource{Kind: AttachmentSourceUnresolved, Reason: "x", Bytes: []byte{1}}},
		{"unknown kind", AttachmentSource{Kind: "bogus", MediaType: "image/png"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.src.Validate(); err == nil {
				t.Fatalf("expected invalid attachment source to fail: %+v", tc.src)
			}
		})
	}
}

func TestInventoryStatusAndScopeDiscovery(t *testing.T) {
	if !CompleteInventory().Valid() {
		t.Fatalf("CompleteInventory must be valid")
	}
	if (InventoryStatus{Kind: InventoryComplete, Reason: "should be empty"}).Valid() {
		t.Fatalf("complete inventory with reason must be invalid")
	}
	if !IncompleteInventory("conversation_summaries.db locked").Valid() {
		t.Fatalf("IncompleteInventory with reason must be valid")
	}
	if IncompleteInventory("").Valid() || IncompleteInventory("   ").Valid() {
		t.Fatalf("IncompleteInventory without reason must be invalid")
	}
	if (InventoryStatus{Kind: "other"}).Valid() {
		t.Fatalf("unknown inventory status kind must be invalid")
	}

	disc := ScopeDiscovery{
		SourceKind: SourceKindAntigravityCLI,
		ScopeKey:   "/home/dev/.gemini/antigravity-cli",
		Status:     IncompleteInventory("summary db locked"),
		Candidates: []DiscoveredCandidate{
			{
				Locator: SourceLocator{
					SourceKind: SourceKindAntigravityCLI,
					ScopeKey:   "/home/dev/.gemini/antigravity-cli",
					SourcePath: "/home/dev/.gemini/antigravity-cli/brain/u1/transcript_full.jsonl",
				},
				RawSessionID:     "u1",
				QuickFingerprint: "abc123",
				Fidelity:         SourceFidelityFull,
			},
		},
		FailedItems: []FailedItem{
			{SourcePath: "/home/dev/.gemini/antigravity-cli/brain/bad", Reason: "permission denied"},
		},
	}

	raw, err := json.Marshal(disc)
	if err != nil {
		t.Fatalf("marshal ScopeDiscovery: %v", err)
	}
	var decoded ScopeDiscovery
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ScopeDiscovery: %v", err)
	}
	if decoded.SourceKind != disc.SourceKind ||
		decoded.ScopeKey != disc.ScopeKey ||
		decoded.Status != disc.Status ||
		len(decoded.Candidates) != 1 ||
		len(decoded.FailedItems) != 1 {
		t.Fatalf("ScopeDiscovery round-trip mismatch: got %+v, want %+v", decoded, disc)
	}
}

func TestTypedErrors(t *testing.T) {
	unreadable := &SourceUnreadableError{Path: "/a", Reason: "denied", Err: os.ErrPermission}
	if !errors.Is(unreadable, ErrSourceUnreadable) || !errors.Is(unreadable, os.ErrPermission) {
		t.Fatalf("SourceUnreadableError wrapping failed")
	}

	corrupted := &SourceCorruptedError{Path: "/b", Reason: "bad json"}
	if !errors.Is(corrupted, ErrSourceCorrupted) {
		t.Fatalf("SourceCorruptedError Is failed")
	}

	childrenErr := &HasChildSubagentsError{SessionID: "s1", ChildIDs: []SessionID{"c1", "c2"}}
	if !errors.Is(childrenErr, ErrHasChildSubagents) {
		t.Fatalf("HasChildSubagentsError Is failed")
	}
	var asChildren *HasChildSubagentsError
	if !errors.As(childrenErr, &asChildren) || len(asChildren.ChildIDs) != 2 {
		t.Fatalf("HasChildSubagentsError As failed")
	}
}

func BenchmarkDeriveSessionID(b *testing.B) {
	scope := ScopeKey("/home/developer/.gemini/antigravity-cli")
	rawID := RawSessionID("59f7e1bc-f47c-4b57-85b0-4c10eb04a2cd")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DeriveSessionID(SourceKindAntigravityCLI, scope, rawID)
	}
}

func BenchmarkValidateSessionTree1000(b *testing.B) {
	const nodeCount = 1000
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	kind := SourceKindAntigravityCLI
	scope := ScopeKey("/home/dev/.gemini/antigravity-cli")
	rawID := RawSessionID("bench-1000")

	nodes := make([]Node, nodeCount)
	var attachments []SessionAttachment
	var bookmarks []NodeBookmark

	for i := 0; i < nodeCount; i++ {
		id := NodeID(fmt.Sprintf("n%d", i))
		var parentID NodeID
		if i > 0 {
			if i == 500 {
				parentID = "n100"
			} else {
				parentID = NodeID(fmt.Sprintf("n%d", i-1))
			}
		}
		var payload NodePayload
		switch {
		case i > 0 && i%200 == 0:
			kept := NodeID(fmt.Sprintf("n%d", i-50))
			if i == 500 {
				kept = "n100"
			}
			payload = &CompactPayload{Summary: "compact", FirstKeptNodeID: kept}
		case i%100 == 50:
			attID := AttachmentID(fmt.Sprintf("att-%d", i))
			attachments = append(attachments, SessionAttachment{
				AttachmentID: attID,
				NodeID:       id,
				MediaType:    "image/png",
				State:        ArchivedAttachmentState("0123456789abcdef", 2048),
			})
			payload = &UserPayload{Input: PromptInput("prompt"), AttachmentIDs: []AttachmentID{attID}}
			bookmarks = append(bookmarks, NodeBookmark{NodeID: id, Label: "bm", CreatedAt: now})
		case i%2 == 0:
			payload = &UserPayload{Input: PromptInput("hello")}
		default:
			payload = &AssistantPayload{
				Blocks: []AssistantBlock{TextBlock("reply")},
				Usage:  &TokenUsage{InputTokens: 100, OutputTokens: 50},
			}
		}
		nodes[i] = Node{
			ID:             id,
			ParentID:       parentID,
			Ordinal:        0,
			Visibility:     VisibilityVisible,
			InModelContext: true,
			Payload:        payload,
		}
	}

	session := &Session{
		ID:             DeriveSessionID(kind, scope, rawID),
		SourceKind:     kind,
		ScopeKey:       scope,
		RawSessionID:   rawID,
		StartedAt:      now,
		TerminalStatus: TerminalStatusCompleted,
		SourceStatus:   SourceStatusOnline,
		Identity:       PrimaryIdentity(),
		Origin:         DirectOrigin(),
		Mode:           SessionModeStandard,
		RootNodeID:     "n0",
		ActiveHeadID:   NodeID(fmt.Sprintf("n%d", nodeCount-1)),
		Nodes:          nodes,
		Attachments:    attachments,
		Bookmarks:      bookmarks,
		SyncState: SyncState{
			Fingerprint:  "benchfp",
			Fidelity:     SourceFidelityFull,
			LastSyncedAt: now,
		},
	}

	if err := ValidateSessionTree(session); err != nil {
		b.Fatalf("benchmark fixture invalid: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := ValidateSessionTree(session); err != nil {
			b.Fatal(err)
		}
	}
}
