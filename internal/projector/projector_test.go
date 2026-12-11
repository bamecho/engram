package projector_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/archive"
	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/projector"
)

type stubArchive struct {
	sessions        map[domain.SessionID]*domain.Session
	children        map[domain.SessionID][]domain.SessionSummary
	listResults     []domain.SessionSummary
	lastFilter      domain.SessionFilter
	listCalls       int
	syncStateErr    map[domain.SessionID]error
	getErr          map[domain.SessionID]error
	findChildrenErr map[domain.SessionID]error
}

func newStubArchive() *stubArchive {
	return &stubArchive{
		sessions:        make(map[domain.SessionID]*domain.Session),
		children:        make(map[domain.SessionID][]domain.SessionSummary),
		syncStateErr:    make(map[domain.SessionID]error),
		getErr:          make(map[domain.SessionID]error),
		findChildrenErr: make(map[domain.SessionID]error),
	}
}

func (s *stubArchive) addSession(sess *domain.Session) {
	if err := domain.ValidateSessionTree(sess); err != nil {
		panic(fmt.Sprintf("invalid test session %s: %v", sess.ID, err))
	}
	s.sessions[sess.ID] = sess
}

func (s *stubArchive) addChildLink(parentID domain.SessionID, child domain.SessionSummary) {
	s.children[parentID] = append(s.children[parentID], child)
}

func (s *stubArchive) Upsert(context.Context, domain.UpsertSessionCommand) (domain.UpsertOutcome, error) {
	return domain.UpsertOutcome{}, errors.New("not implemented")
}

func (s *stubArchive) Get(_ context.Context, id domain.SessionID) (*domain.Session, error) {
	if err, ok := s.getErr[id]; ok {
		return nil, err
	}
	sess, ok := s.sessions[id]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	return sess, nil
}

func (s *stubArchive) List(_ context.Context, filter domain.SessionFilter) ([]domain.SessionSummary, error) {
	s.listCalls++
	s.lastFilter = filter
	return s.listResults, nil
}

func (s *stubArchive) FindChildren(_ context.Context, parentID domain.SessionID) ([]domain.SessionSummary, error) {
	if err, ok := s.findChildrenErr[parentID]; ok {
		return nil, err
	}
	if explicit, ok := s.children[parentID]; ok {
		out := make([]domain.SessionSummary, len(explicit))
		copy(out, explicit)
		return out, nil
	}
	var out []domain.SessionSummary
	for _, sess := range s.sessions {
		if sess.Identity.IsSubagent() && sess.Identity.ParentSessionID == parentID {
			out = append(out, domain.SessionSummary{
				ID:             sess.ID,
				SourceKind:     sess.SourceKind,
				Title:          sess.Title,
				ProjectDir:     sess.ProjectDir,
				StartedAt:      sess.StartedAt,
				EndedAt:        sess.EndedAt,
				TerminalStatus: sess.TerminalStatus,
				SourceStatus:   sess.SourceStatus,
				Mode:           sess.Mode,
				IsSubagent:     true,
			})
		}
	}
	return out, nil
}

func (s *stubArchive) MarkMissingOutside(context.Context, domain.SourceKind, domain.ScopeKey, map[domain.SessionID]struct{}) (int, error) {
	return 0, errors.New("not implemented")
}

func (s *stubArchive) Delete(context.Context, domain.DeleteSessionCommand) (domain.DeleteSessionOutcome, error) {
	return domain.DeleteSessionOutcome{}, errors.New("not implemented")
}

func (s *stubArchive) PruneOrphans(context.Context) (domain.PruneOutcome, error) {
	return domain.PruneOutcome{}, errors.New("not implemented")
}

func (s *stubArchive) GetSyncState(_ context.Context, id domain.SessionID) (*domain.SyncState, error) {
	if err, ok := s.syncStateErr[id]; ok {
		return nil, err
	}
	sess, ok := s.sessions[id]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	st := sess.SyncState
	return &st, nil
}

var baseTime = time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

func makeSession(rawID domain.RawSessionID, nodes []domain.Node, activeHead domain.NodeID) *domain.Session {
	id := domain.DeriveSessionID(domain.SourceKindZCode, "/test/db.sqlite", rawID)
	end := baseTime.Add(5 * time.Minute)
	return &domain.Session{
		ID:             id,
		SourceKind:     domain.SourceKindZCode,
		ScopeKey:       "/test/db.sqlite",
		RawSessionID:   rawID,
		Title:          "Session " + string(rawID),
		ProjectDir:     "/repo/engram",
		StartedAt:      baseTime,
		EndedAt:        &end,
		TerminalStatus: domain.TerminalStatusCompleted,
		SourceStatus:   domain.SourceStatusOnline,
		Identity:       domain.PrimaryIdentity(),
		Origin:         domain.DirectOrigin(),
		Mode:           domain.SessionModeStandard,
		RootNodeID:     nodes[0].ID,
		ActiveHeadID:   activeHead,
		Nodes:          nodes,
		SyncState: domain.SyncState{
			Fingerprint:  domain.ContentHash("fp-" + string(rawID)),
			Fidelity:     domain.SourceFidelityFull,
			LastSyncedAt: baseTime,
		},
	}
}

func userNode(id, parent domain.NodeID, text string) domain.Node {
	return domain.Node{
		ID:             id,
		ParentID:       parent,
		Ordinal:        0,
		Visibility:     domain.VisibilityVisible,
		InModelContext: true,
		Payload:        &domain.UserPayload{Input: domain.PromptInput(text)},
	}
}

func assistantNode(id, parent domain.NodeID, text string, usage *domain.TokenUsage) domain.Node {
	return domain.Node{
		ID:             id,
		ParentID:       parent,
		Ordinal:        0,
		Visibility:     domain.VisibilityVisible,
		InModelContext: true,
		Payload: &domain.AssistantPayload{
			Blocks: []domain.AssistantBlock{domain.TextBlock(text)},
			Usage:  usage,
		},
	}
}

func itemNodeIDs(items []domain.ProjectedItem) []domain.NodeID {
	ids := make([]domain.NodeID, len(items))
	for i := range items {
		ids[i] = items[i].NodeID
	}
	return ids
}

func TestFullTimelineVisibilityAndOrthogonalDimensions(t *testing.T) {
	nodes := []domain.Node{
		userNode("n1", "", "hello"),
		{
			ID:             "n2",
			ParentID:       "n1",
			Visibility:     domain.VisibilityHidden,
			InModelContext: true,
			Payload: &domain.SystemPayload{
				Kind:    domain.SystemEventSystemReminder,
				Content: "hidden reminder for model",
			},
		},
		{
			ID:             "n3",
			ParentID:       "n2",
			Visibility:     domain.VisibilityVisible,
			InModelContext: false,
			Payload: &domain.SystemPayload{
				Kind:    domain.SystemEventConfigOrModelChange,
				Content: "switched model",
			},
		},
		assistantNode("n4", "n3", "original assistant reply", &domain.TokenUsage{InputTokens: 100, OutputTokens: 50}),
		{
			ID:             "n5",
			ParentID:       "n4",
			Visibility:     domain.VisibilityVisible,
			InModelContext: false,
			Payload: &domain.ContextEditPayload{
				TargetNodeID: "n4",
				Operation:    domain.OmitEdit(),
			},
		},
		{
			ID:             "n6",
			ParentID:       "n5",
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload: &domain.CompactPayload{
				Summary:         "summary up to n5",
				FirstKeptNodeID: "n6",
			},
		},
	}

	stub := newStubArchive()
	sess := makeSession("orth", nodes, "n6")
	stub.addSession(sess)

	proj := projector.New(stub)
	ctx := context.Background()

	// Default empty ViewMode.Kind -> FullTimeline with includeHidden=false.
	viewDefault, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("Inspect default: %v", err)
	}
	wantDefault := []domain.NodeID{"n1", "n3", "n4", "n5", "n6"}
	if got := itemNodeIDs(viewDefault.Items); !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("default FullTimeline IDs = %v, want %v", got, wantDefault)
	}
	for i, item := range viewDefault.Items {
		if item.Kind != domain.ProjectedItemOriginalNode || item.Node == nil {
			t.Fatalf("item[%d] kind = %q, want OriginalNode with non-nil Node", i, item.Kind)
		}
	}
	// Verify omitted node n4 still keeps its original text in FullTimeline.
	ap, ok := viewDefault.Items[2].Node.Payload.(*domain.AssistantPayload)
	if !ok || len(ap.Blocks) != 1 || ap.Blocks[0].Text != "original assistant reply" {
		t.Fatalf("n4 original text not preserved in FullTimeline: %#v", viewDefault.Items[2].Node.Payload)
	}

	// FullTimeline with includeHidden=true includes n2 (Hidden + InModelContext=true).
	viewHidden, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.FullTimelineView(true, ""),
	})
	if err != nil {
		t.Fatalf("Inspect includeHidden=true: %v", err)
	}
	wantAll := []domain.NodeID{"n1", "n2", "n3", "n4", "n5", "n6"}
	if got := itemNodeIDs(viewHidden.Items); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("FullTimeline(includeHidden=true) IDs = %v, want %v", got, wantAll)
	}

	// Verify orthogonal dimensions in ModelContext without compaction by inspecting head n4.
	viewModel, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.ModelContextView("n4"),
	})
	if err != nil {
		t.Fatalf("Inspect ModelContext(n4): %v", err)
	}
	// n2 (Hidden+inCtx=true) MUST appear; n3 (Visible+inCtx=false) MUST be excluded.
	wantModel := []domain.NodeID{"n1", "n2", "n4"}
	if got := itemNodeIDs(viewModel.Items); !reflect.DeepEqual(got, wantModel) {
		t.Fatalf("ModelContext(n4) IDs = %v, want %v", got, wantModel)
	}
}

func TestModelContextCompactionAndSequentialEdits(t *testing.T) {
	t.Run("partial compaction with context edits and filtering", func(t *testing.T) {
		nodes := []domain.Node{
			userNode("n1", "", "old turn"),
			assistantNode("n2", "n1", "old reply", nil),
			userNode("n3", "n2", "kept turn"),
			{
				ID:             "n4",
				ParentID:       "n3",
				Visibility:     domain.VisibilityVisible,
				InModelContext: false,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventConfigOrModelChange,
					Content: "model change",
				},
			},
			assistantNode("n5", "n4", "will be replaced twice", nil),
			assistantNode("n6", "n5", "will be replaced then omitted", nil),
			{
				ID:             "n7",
				ParentID:       "n6",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "compacted n1..n2",
					FirstKeptNodeID: "n3",
				},
			},
			{
				ID:             "n8",
				ParentID:       "n7",
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n1", // before firstKeptNodeId -> safe no-op
					Operation:    domain.OmitEdit(),
				},
			},
			{
				ID:             "n9",
				ParentID:       "n8",
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n5",
					Operation:    domain.ReplaceEdit("first edit"),
				},
			},
			{
				ID:             "n10",
				ParentID:       "n9",
				Visibility:     domain.VisibilityHidden,
				InModelContext: true,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n5",
					Operation:    domain.ReplaceEdit("second edit wins"),
				},
			},
			{
				ID:             "n11",
				ParentID:       "n10",
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n6",
					Operation:    domain.ReplaceEdit("temp replace"),
				},
			},
			{
				ID:             "n12",
				ParentID:       "n11",
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n6",
					Operation:    domain.OmitEdit(),
				},
			},
			{
				ID:             "n13",
				ParentID:       "n12",
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n6", // already omitted -> safe no-op
					Operation:    domain.ReplaceEdit("should not resurrect"),
				},
			},
			userNode("n14", "n13", "final prompt"),
		}

		stub := newStubArchive()
		sess := makeSession("partial-compact", nodes, "n14")
		stub.addSession(sess)

		view, err := projector.New(stub).Inspect(context.Background(), domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.ModelContextView(""),
		})
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}

		wantIDs := []domain.NodeID{"n7", "n3", "n5", "n14"}
		if got := itemNodeIDs(view.Items); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("ModelContext IDs = %v, want %v", got, wantIDs)
		}
		if view.Items[0].Kind != domain.ProjectedItemCompactionSummary ||
			view.Items[0].Summary != "compacted n1..n2" ||
			view.Items[0].FirstKeptNodeID != "n3" {
			t.Fatalf("items[0] = %#v, want CompactionSummary(n7, firstKept=n3)", view.Items[0])
		}
		if view.Items[1].Kind != domain.ProjectedItemOriginalNode {
			t.Fatalf("items[1] kind = %q, want OriginalNode", view.Items[1].Kind)
		}
		if view.Items[2].Kind != domain.ProjectedItemEditedNode || view.Items[2].Content != "second edit wins" {
			t.Fatalf("items[2] = %#v, want EditedNode(n5, 'second edit wins')", view.Items[2])
		}
		if view.Items[3].Kind != domain.ProjectedItemOriginalNode {
			t.Fatalf("items[3] kind = %q, want OriginalNode", view.Items[3].Kind)
		}
	})

	t.Run("self-referencing full compaction", func(t *testing.T) {
		nodes := []domain.Node{
			userNode("n1", "", "before checkpoint"),
			assistantNode("n2", "n1", "reply before checkpoint", nil),
			{
				ID:             "c1",
				ParentID:       "n2",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "full checkpoint summary",
					FirstKeptNodeID: "c1",
				},
			},
			userNode("n3", "c1", "after checkpoint"),
		}

		stub := newStubArchive()
		sess := makeSession("self-compact", nodes, "n3")
		stub.addSession(sess)

		view, err := projector.New(stub).Inspect(context.Background(), domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.ModelContextView(""),
		})
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		wantIDs := []domain.NodeID{"c1", "n3"}
		if got := itemNodeIDs(view.Items); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("ModelContext IDs = %v, want %v", got, wantIDs)
		}
		if view.Items[0].Kind != domain.ProjectedItemCompactionSummary || view.Items[0].FirstKeptNodeID != "c1" {
			t.Fatalf("items[0] = %#v, want CompactionSummary(c1)", view.Items[0])
		}
	})

	t.Run("multiple compactions last wins", func(t *testing.T) {
		nodes := []domain.Node{
			userNode("n1", "", "turn 1"),
			{
				ID:             "c1",
				ParentID:       "n1",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "first compact",
					FirstKeptNodeID: "c1",
				},
			},
			userNode("n2", "c1", "turn 2"),
			assistantNode("n3", "n2", "reply 2", nil),
			{
				ID:             "c2",
				ParentID:       "n3",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "second compact",
					FirstKeptNodeID: "n3",
				},
			},
			userNode("n4", "c2", "turn 3"),
		}

		stub := newStubArchive()
		sess := makeSession("multi-compact", nodes, "n4")
		stub.addSession(sess)

		view, err := projector.New(stub).Inspect(context.Background(), domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.ModelContextView(""),
		})
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		wantIDs := []domain.NodeID{"c2", "n3", "n4"}
		if got := itemNodeIDs(view.Items); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("ModelContext IDs = %v, want %v", got, wantIDs)
		}
		if view.Items[0].Summary != "second compact" {
			t.Fatalf("summary = %q, want 'second compact'", view.Items[0].Summary)
		}
		if view.Session.CompactionCount != 2 {
			t.Fatalf("CompactionCount = %d, want 2", view.Session.CompactionCount)
		}
	})

	t.Run("earlier compact inside kept range emits CompactionSummaryItem", func(t *testing.T) {
		nodes := []domain.Node{
			userNode("n1", "", "turn 1"),
			{
				ID:             "c1",
				ParentID:       "n1",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "earlier compact",
					FirstKeptNodeID: "n1",
				},
			},
			userNode("n2", "c1", "turn 2"),
			{
				ID:             "c2",
				ParentID:       "n2",
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "later compact keeping c1",
					FirstKeptNodeID: "n1",
				},
			},
			userNode("n3", "c2", "turn 3"),
		}

		stub := newStubArchive()
		sess := makeSession("nested-compact", nodes, "n3")
		stub.addSession(sess)

		view, err := projector.New(stub).Inspect(context.Background(), domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.ModelContextView(""),
		})
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		wantIDs := []domain.NodeID{"c2", "n1", "c1", "n2", "n3"}
		if got := itemNodeIDs(view.Items); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("ModelContext IDs = %v, want %v", got, wantIDs)
		}
		if view.Items[2].Kind != domain.ProjectedItemCompactionSummary || view.Items[2].Summary != "earlier compact" {
			t.Fatalf("items[2] = %#v, want CompactionSummary(c1)", view.Items[2])
		}
	})
}

func TestBranchNavigationAndTargetHeadErrors(t *testing.T) {
	// Shared prefix n1 -> n2; old branch (Ordinal 0): n3 -> c1 -> n4; active branch (Ordinal 1): n5 -> n6.
	n3 := userNode("n3", "n2", "old branch user")
	n3.Ordinal = 0
	c1 := domain.Node{
		ID:             "c1",
		ParentID:       "n3",
		Ordinal:        0,
		Visibility:     domain.VisibilityVisible,
		InModelContext: true,
		Payload: &domain.CompactPayload{
			Summary:         "old branch compact",
			FirstKeptNodeID: "n3",
			Usage:           &domain.TokenUsage{InputTokens: 30, OutputTokens: 10},
		},
	}
	n4 := assistantNode("n4", "c1", "old branch assistant", &domain.TokenUsage{InputTokens: 40, OutputTokens: 20})

	n5 := userNode("n5", "n2", "active branch user")
	n5.Ordinal = 1
	n6 := assistantNode("n6", "n5", "active branch assistant", &domain.TokenUsage{InputTokens: 50, OutputTokens: 25})

	nodes := []domain.Node{
		userNode("n1", "", "root"),
		assistantNode("n2", "n1", "shared assistant", &domain.TokenUsage{InputTokens: 10, OutputTokens: 5}),
		n3, c1, n4,
		n5, n6,
	}

	stub := newStubArchive()
	sess := makeSession("branching", nodes, "n6")
	stub.addSession(sess)

	proj := projector.New(stub)
	ctx := context.Background()

	// Default active head bypasses c1 on the old branch.
	activeView, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.ModelContextView(""),
	})
	if err != nil {
		t.Fatalf("Inspect active head: %v", err)
	}
	if got := itemNodeIDs(activeView.Items); !reflect.DeepEqual(got, []domain.NodeID{"n1", "n2", "n5", "n6"}) {
		t.Fatalf("active ModelContext IDs = %v, want [n1 n2 n5 n6]", got)
	}
	wantBranchPoints := []domain.BranchPoint{{ForkNodeID: "n2", BranchHeadIDs: []domain.NodeID{"n4", "n6"}}}
	if !reflect.DeepEqual(activeView.BranchPoints, wantBranchPoints) {
		t.Fatalf("BranchPoints = %#v, want %#v", activeView.BranchPoints, wantBranchPoints)
	}

	// Explicit side-branch head replays old branch compaction.
	sideView, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.ModelContextView("n4"),
	})
	if err != nil {
		t.Fatalf("Inspect side branch n4: %v", err)
	}
	if got := itemNodeIDs(sideView.Items); !reflect.DeepEqual(got, []domain.NodeID{"c1", "n3", "n4"}) {
		t.Fatalf("side branch ModelContext IDs = %v, want [c1 n3 n4]", got)
	}
	// ActiveBranch usage still measures session.ActivePath() (n1,n2,n5,n6), not the inspected side branch.
	wantActiveUsage := domain.TokenUsage{InputTokens: 60, OutputTokens: 30}
	wantFullUsage := domain.TokenUsage{InputTokens: 130, OutputTokens: 60}
	if sideView.Usage.ActiveBranch != wantActiveUsage {
		t.Fatalf("sideView.Usage.ActiveBranch = %+v, want %+v", sideView.Usage.ActiveBranch, wantActiveUsage)
	}
	if sideView.Usage.FullTree != wantFullUsage {
		t.Fatalf("sideView.Usage.FullTree = %+v, want %+v", sideView.Usage.FullTree, wantFullUsage)
	}

	// Non-existent target head returns ErrTargetHeadNotFound.
	if _, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.FullTimelineView(false, "does-not-exist"),
	}); !errors.Is(err, domain.ErrTargetHeadNotFound) {
		t.Fatalf("err = %v, want ErrTargetHeadNotFound", err)
	}

	// Non-existent session returns ErrSessionNotFound.
	if _, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: "missing-session"}); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}

	// Unsupported view mode returns an error.
	if _, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: sess.ID,
		Mode:      domain.ViewMode{Kind: "bogus"},
	}); err == nil {
		t.Fatalf("expected error for unsupported view mode")
	}
}

func TestThreeScopeUsageAndSubagentRollup(t *testing.T) {
	// Root session exercises all 5 billable payload types, an omitted node retaining billing,
	// and a side branch so ActiveBranch < FullTree.
	activeNodes := []domain.Node{
		userNode("r1", "", "start"),
		assistantNode("r2", "r1", "assistant call", &domain.TokenUsage{
			InputTokens: 100, OutputTokens: 20, CacheReadTokens: 50, CacheWriteTokens: 10, ReasoningTokens: 5,
		}),
		{
			ID:             "r3",
			ParentID:       "r2",
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload: &domain.ToolResultPayload{
				ToolCallID:  "tc1",
				ToolName:    "search",
				OutputText:  "ok",
				Outcome:     domain.ToolSucceeded(),
				NestedUsage: &domain.TokenUsage{InputTokens: 15, OutputTokens: 7},
			},
		},
		{
			ID:             "r4",
			ParentID:       "r3",
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload: &domain.CompactPayload{
				Summary:         "compact",
				FirstKeptNodeID: "r3",
				Usage:           &domain.TokenUsage{InputTokens: 25, OutputTokens: 8},
			},
		},
		{
			ID:             "r5",
			ParentID:       "r4",
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload: &domain.BranchSummaryPayload{
				Summary:    "branch sum",
				FromNodeID: "r2",
				Usage:      &domain.TokenUsage{InputTokens: 12, OutputTokens: 4},
			},
		},
		{
			ID:             "r6",
			ParentID:       "r5",
			Visibility:     domain.VisibilityHidden,
			InModelContext: false,
			Payload: &domain.SystemPayload{
				Kind:    domain.SystemEventStandaloneBilling,
				Content: "standalone billing",
				Usage:   &domain.TokenUsage{InputTokens: 8, OutputTokens: 3, ReasoningTokens: 2},
			},
		},
		{
			ID:             "r7",
			ParentID:       "r6",
			Visibility:     domain.VisibilityHidden,
			InModelContext: false,
			Payload: &domain.ContextEditPayload{
				TargetNodeID: "r2", // r2 is omitted from model context, MUST keep billing!
				Operation:    domain.OmitEdit(),
			},
		},
	}
	sideBranchNode := assistantNode("r_side", "r1", "abandoned side branch", &domain.TokenUsage{
		InputTokens: 40, OutputTokens: 11, CacheReadTokens: 9,
	})
	sideBranchNode.Ordinal = 1
	rootNodes := append(activeNodes, sideBranchNode)

	root := makeSession("root", rootNodes, "r7")

	// Direct child with its own side branch (child FullTree should be rolled up).
	childNodes := []domain.Node{
		userNode("c1", "", "child task"),
		assistantNode("c2", "c1", "child active", &domain.TokenUsage{InputTokens: 200, OutputTokens: 40}),
		func() domain.Node {
			n := assistantNode("c_side", "c1", "child side", &domain.TokenUsage{InputTokens: 30, OutputTokens: 6})
			n.Ordinal = 1
			return n
		}(),
	}
	child := makeSession("child", childNodes, "c2")
	child.Identity = domain.SubagentIdentity(root.ID, root.RawSessionID, "tc1")

	// Grandchild nested under child.
	grandChildNodes := []domain.Node{
		userNode("g1", "", "grandchild task"),
		assistantNode("g2", "g1", "grandchild reply", &domain.TokenUsage{InputTokens: 50, OutputTokens: 10, ReasoningTokens: 4}),
	}
	grandChild := makeSession("grandchild", grandChildNodes, "g2")
	grandChild.Identity = domain.SubagentIdentity(child.ID, child.RawSessionID, "")

	// Vanished child listed in FindChildren whose Get returns ErrSessionNotFound.
	missingChildID := domain.DeriveSessionID(domain.SourceKindZCode, "/test/db.sqlite", "vanished-child")

	stub := newStubArchive()
	stub.addSession(root)
	stub.addSession(child)
	stub.addSession(grandChild)

	// Explicitly include vanished child alongside real child, plus a cyclic back-edge to root
	// on grandchild to verify cycle-safe BFS.
	stub.addChildLink(root.ID, domain.SessionSummary{ID: child.ID, IsSubagent: true})
	stub.addChildLink(root.ID, domain.SessionSummary{ID: missingChildID, IsSubagent: true})
	stub.addChildLink(child.ID, domain.SessionSummary{ID: grandChild.ID, IsSubagent: true})
	stub.addChildLink(grandChild.ID, domain.SessionSummary{ID: root.ID, IsSubagent: true})
	stub.addChildLink(grandChild.ID, domain.SessionSummary{ID: child.ID, IsSubagent: true})

	view, err := projector.New(stub).Inspect(context.Background(), domain.InspectQuery{
		SessionID: root.ID,
		Mode:      domain.ModelContextView(""),
	})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	wantActive := domain.TokenUsage{
		InputTokens:      160,
		OutputTokens:     42,
		CacheReadTokens:  50,
		CacheWriteTokens: 10,
		ReasoningTokens:  7,
	}
	wantFull := domain.TokenUsage{
		InputTokens:      200,
		OutputTokens:     53,
		CacheReadTokens:  59,
		CacheWriteTokens: 10,
		ReasoningTokens:  7,
	}
	wantSubagents := domain.TokenUsage{
		InputTokens:     280,
		OutputTokens:    56,
		ReasoningTokens: 4,
	}

	if view.Usage.ActiveBranch != wantActive {
		t.Fatalf("ActiveBranch = %+v, want %+v", view.Usage.ActiveBranch, wantActive)
	}
	if view.Usage.FullTree != wantFull {
		t.Fatalf("FullTree = %+v, want %+v", view.Usage.FullTree, wantFull)
	}
	if view.Usage.SubagentsRollup != wantSubagents {
		t.Fatalf("SubagentsRollup = %+v, want %+v", view.Usage.SubagentsRollup, wantSubagents)
	}
	if view.Usage.MissingSubagentCount != 1 {
		t.Fatalf("MissingSubagentCount = %d, want 1", view.Usage.MissingSubagentCount)
	}
	if view.Session.ChildSubagentCount != 2 {
		t.Fatalf("ChildSubagentCount = %d, want 2", view.Session.ChildSubagentCount)
	}
}

func TestParentLinkStatusLifecycle(t *testing.T) {
	parent := makeSession("parent-1", []domain.Node{userNode("p1", "", "main")}, "p1")
	child := makeSession("child-1", []domain.Node{userNode("c1", "", "sub")}, "c1")
	child.Identity = domain.SubagentIdentity(parent.ID, parent.RawSessionID, "call-1")

	stub := newStubArchive()
	stub.addSession(child)

	proj := projector.New(stub)
	ctx := context.Background()

	// Before parent arrives: ParentMissing.
	orphanView, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: child.ID})
	if err != nil {
		t.Fatalf("Inspect orphan child: %v", err)
	}
	wantMissing := domain.MissingParentStatus(parent.ID)
	if orphanView.ParentStatus != wantMissing {
		t.Fatalf("ParentStatus before parent arrives = %+v, want %+v", orphanView.ParentStatus, wantMissing)
	}
	if !orphanView.Session.IsSubagent {
		t.Fatalf("IsSubagent = false, want true")
	}

	// After parent arrives (child untouched): automatically Linked.
	stub.addSession(parent)
	linkedView, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: child.ID})
	if err != nil {
		t.Fatalf("Inspect linked child: %v", err)
	}
	wantLinked := domain.LinkedParentStatus(parent.ID)
	if linkedView.ParentStatus != wantLinked {
		t.Fatalf("ParentStatus after parent arrives = %+v, want %+v", linkedView.ParentStatus, wantLinked)
	}

	// Primary session: NotSubagent.
	parentView, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: parent.ID})
	if err != nil {
		t.Fatalf("Inspect parent: %v", err)
	}
	if parentView.ParentStatus != domain.NotSubagentParentStatus() {
		t.Fatalf("parent ParentStatus = %+v, want NotSubagent", parentView.ParentStatus)
	}
	if parentView.Session.IsSubagent {
		t.Fatalf("parent IsSubagent = true, want false")
	}
}

func TestSideChatModeAndReferencedFilesPreserved(t *testing.T) {
	refs := []domain.FileReference{
		{Path: "/repo/engram/README.md", Filename: "README.md", MediaType: "text/markdown"},
		{Path: "/repo/engram/main.go", Filename: "main.go", MediaType: "text/x-go"},
	}
	nodes := []domain.Node{
		{
			ID:             "u1",
			Visibility:     domain.VisibilityVisible,
			InModelContext: true,
			Payload: &domain.UserPayload{
				Input:           domain.PromptInput("Summarize these files"),
				AttachmentIDs:   []domain.AttachmentID{"att-ok", "att-missing"},
				ReferencedFiles: refs,
			},
		},
		assistantNode("a1", "u1", "Done", &domain.TokenUsage{InputTokens: 20, OutputTokens: 10}),
	}

	sideChat := makeSession("side-chat-1", nodes, "a1")
	sideChat.Mode = domain.SessionModeSideChat
	sideChat.Attachments = []domain.SessionAttachment{
		{
			AttachmentID: "att-ok",
			NodeID:       "u1",
			MediaType:    "image/png",
			OriginalName: "shot.png",
			State:        domain.ArchivedAttachmentState("sha256-abc", 1024),
		},
		{
			AttachmentID: "att-missing",
			NodeID:       "u1",
			MediaType:    "image/png",
			OriginalName: "gone.png",
			State:        domain.MissingAttachmentState("file not found"),
		},
	}

	stub := newStubArchive()
	stub.addSession(sideChat)
	mode := domain.SessionModeSideChat
	stub.listResults = []domain.SessionSummary{{
		ID:                     sideChat.ID,
		SourceKind:             sideChat.SourceKind,
		Title:                  sideChat.Title,
		Mode:                   domain.SessionModeSideChat,
		MissingAttachmentCount: 1,
	}}

	proj := projector.New(stub)
	ctx := context.Background()

	// List delegates filter including Mode.
	listed, err := proj.List(ctx, domain.SessionFilter{Mode: &mode})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if stub.listCalls != 1 || stub.lastFilter.Mode == nil || *stub.lastFilter.Mode != domain.SessionModeSideChat {
		t.Fatalf("List filter not delegated properly: calls=%d filter=%+v", stub.listCalls, stub.lastFilter)
	}
	if len(listed) != 1 || listed[0].Mode != domain.SessionModeSideChat {
		t.Fatalf("listed = %+v, want 1 SideChat summary", listed)
	}

	// Inspect preserves Mode, Attachments, MissingAttachmentCount, and UserPayload.ReferencedFiles.
	for _, viewMode := range []domain.ViewMode{domain.FullTimelineView(false, ""), domain.ModelContextView("")} {
		view, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: sideChat.ID, Mode: viewMode})
		if err != nil {
			t.Fatalf("Inspect(%s): %v", viewMode.Kind, err)
		}
		if view.Session.Mode != domain.SessionModeSideChat {
			t.Fatalf("Session.Mode = %q, want side_chat", view.Session.Mode)
		}
		if view.ParentStatus != domain.NotSubagentParentStatus() {
			t.Fatalf("ParentStatus = %+v, want NotSubagent", view.ParentStatus)
		}
		if view.Session.MissingAttachmentCount != 1 {
			t.Fatalf("MissingAttachmentCount = %d, want 1", view.Session.MissingAttachmentCount)
		}
		if len(view.Attachments) != 2 {
			t.Fatalf("len(Attachments) = %d, want 2", len(view.Attachments))
		}
		up, ok := view.Items[0].Node.Payload.(*domain.UserPayload)
		if !ok || !reflect.DeepEqual(up.ReferencedFiles, refs) {
			t.Fatalf("ReferencedFiles = %#v, want %#v", up, refs)
		}
	}
}

func TestArchiveStoreIntegration(t *testing.T) {
	ctx := context.Background()
	store, err := archive.Open(filepath.Join(t.TempDir(), "engram.db"), nil)
	if err != nil {
		t.Fatalf("archive.Open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	}()

	proj := projector.New(store)
	scope := domain.ScopeKey("/integration/zcode/db.sqlite")
	locator := domain.SourceLocator{
		SourceKind: domain.SourceKindZCode,
		ScopeKey:   scope,
		SourcePath: "/integration/zcode/db.sqlite",
	}

	parentID := domain.DeriveSessionID(domain.SourceKindZCode, scope, "main-sess")

	// 1. Insert orphan subagent BEFORE parent arrives (R9).
	childDraft := domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator:        locator,
			RawSessionID:   "sub-sess",
			Title:          "Subagent worker",
			ProjectDir:     "/repo/app",
			StartedAt:      baseTime.Add(time.Minute),
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.SubagentIdentity(parentID, "main-sess", ""),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeStandard,
			RootNodeID:     "sc1",
			ActiveHeadID:   "sc2",
			Nodes: []domain.Node{
				userNode("sc1", "", "subagent prompt"),
				assistantNode("sc2", "sc1", "subagent reply", &domain.TokenUsage{InputTokens: 70, OutputTokens: 30}),
			},
			Fingerprint: "fp-sub",
			Fidelity:    domain.SourceFidelityFull,
		},
	}
	childOut, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: childDraft})
	if err != nil {
		t.Fatalf("Upsert child: %v", err)
	}

	// Verify child reports ParentMissing before parent exists.
	orphanView, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: childOut.SessionID})
	if err != nil {
		t.Fatalf("Inspect orphan child: %v", err)
	}
	if orphanView.ParentStatus != domain.MissingParentStatus(parentID) {
		t.Fatalf("orphan ParentStatus = %+v, want ParentMissing(%s)", orphanView.ParentStatus, parentID)
	}

	// 2. Insert parent session with compaction + missing attachment.
	parentDraft := domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator:        locator,
			RawSessionID:   "main-sess",
			Title:          "Main feature work",
			ProjectDir:     "/repo/app",
			StartedAt:      baseTime,
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.PrimaryIdentity(),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeStandard,
			RootNodeID:     "p1",
			ActiveHeadID:   "p4",
			Nodes: []domain.Node{
				{
					ID:             "p1",
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.UserPayload{
						Input:         domain.PromptInput("build feature"),
						AttachmentIDs: []domain.AttachmentID{"a1"},
					},
				},
				assistantNode("p2", "p1", "initial reply", &domain.TokenUsage{InputTokens: 100, OutputTokens: 40}),
				{
					ID:             "p3",
					ParentID:       "p2",
					Visibility:     domain.VisibilityVisible,
					InModelContext: true,
					Payload: &domain.CompactPayload{
						Summary:         "compacted p1..p2",
						FirstKeptNodeID: "p3",
						Usage:           &domain.TokenUsage{InputTokens: 20, OutputTokens: 10},
					},
				},
				userNode("p4", "p3", "continue"),
			},
			Fingerprint: "fp-main",
			Fidelity:    domain.SourceFidelityFull,
		},
		Attachments: []domain.SessionAttachment{{
			AttachmentID: "a1",
			NodeID:       "p1",
			MediaType:    "image/png",
			OriginalName: "missing.png",
			State:        domain.MissingAttachmentState("deleted on disk"),
		}},
	}
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: parentDraft}); err != nil {
		t.Fatalf("Upsert parent: %v", err)
	}

	// 3. Insert independent SideChat session.
	sideDraft := domain.SessionDraft{
		Draft: domain.ExtractedSessionDraft{
			Locator:        locator,
			RawSessionID:   "side-sess",
			Title:          "Selection quick ask",
			ProjectDir:     "/repo/app",
			StartedAt:      baseTime.Add(2 * time.Minute),
			TerminalStatus: domain.TerminalStatusCompleted,
			Identity:       domain.PrimaryIdentity(),
			Origin:         domain.DirectOrigin(),
			Mode:           domain.SessionModeSideChat,
			RootNodeID:     "s1",
			ActiveHeadID:   "s1",
			Nodes:          []domain.Node{userNode("s1", "", "explain this line")},
			Fingerprint:    "fp-side",
			Fidelity:       domain.SourceFidelityFull,
		},
	}
	if _, err := store.Upsert(ctx, domain.UpsertSessionCommand{SessionDraft: sideDraft}); err != nil {
		t.Fatalf("Upsert side chat: %v", err)
	}

	// Child is now automatically Linked without rewriting child!
	linkedView, err := proj.Inspect(ctx, domain.InspectQuery{SessionID: childOut.SessionID})
	if err != nil {
		t.Fatalf("Inspect linked child: %v", err)
	}
	if linkedView.ParentStatus != domain.LinkedParentStatus(parentID) {
		t.Fatalf("linked ParentStatus = %+v, want Linked(%s)", linkedView.ParentStatus, parentID)
	}

	// Inspect parent: verifies ChildSubagents, SubagentsRollup, CompactionCount, MissingAttachmentCount, ModelContext.
	parentView, err := proj.Inspect(ctx, domain.InspectQuery{
		SessionID: parentID,
		Mode:      domain.ModelContextView(""),
	})
	if err != nil {
		t.Fatalf("Inspect parent: %v", err)
	}
	if len(parentView.ChildSubagents) != 1 || parentView.ChildSubagents[0].ID != childOut.SessionID {
		t.Fatalf("ChildSubagents = %+v, want [%s]", parentView.ChildSubagents, childOut.SessionID)
	}
	if parentView.Session.ChildSubagentCount != 1 || parentView.Session.CompactionCount != 1 || parentView.Session.MissingAttachmentCount != 1 {
		t.Fatalf("Session summary counts = %+v, want 1/1/1", parentView.Session)
	}
	if got := itemNodeIDs(parentView.Items); !reflect.DeepEqual(got, []domain.NodeID{"p3", "p4"}) {
		t.Fatalf("parent ModelContext IDs = %v, want [p3 p4]", got)
	}
	if parentView.Usage.ActiveBranch != (domain.TokenUsage{InputTokens: 120, OutputTokens: 50}) {
		t.Fatalf("parent ActiveBranch = %+v, want {120 50}", parentView.Usage.ActiveBranch)
	}
	if parentView.Usage.SubagentsRollup != (domain.TokenUsage{InputTokens: 70, OutputTokens: 30}) {
		t.Fatalf("parent SubagentsRollup = %+v, want {70 30}", parentView.Usage.SubagentsRollup)
	}

	// List filtering by Mode=SideChat returns only the side chat session.
	sideMode := domain.SessionModeSideChat
	sideList, err := proj.List(ctx, domain.SessionFilter{Mode: &sideMode})
	if err != nil {
		t.Fatalf("List SideChat: %v", err)
	}
	if len(sideList) != 1 || sideList[0].Mode != domain.SessionModeSideChat || sideList[0].Title != "Selection quick ask" {
		t.Fatalf("List SideChat = %+v, want only side-sess", sideList)
	}

	// List filtering by HasSubagents=true, HasCompactions=true, HasMissingAttachments=true returns only main-sess.
	yes := true
	mainList, err := proj.List(ctx, domain.SessionFilter{
		HasSubagents:          &yes,
		HasCompactions:        &yes,
		HasMissingAttachments: &yes,
	})
	if err != nil {
		t.Fatalf("List feature flags: %v", err)
	}
	if len(mainList) != 1 || mainList[0].ID != parentID {
		t.Fatalf("List feature flags = %+v, want only parentID", mainList)
	}
}

func TestErrorPropagationAndNilArchive(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("storage failure")

	nilProj := projector.New(nil)
	if _, err := nilProj.List(ctx, domain.SessionFilter{}); err == nil {
		t.Fatal("expected error from List with nil archive")
	}
	if _, err := nilProj.Inspect(ctx, domain.InspectQuery{SessionID: "x"}); err == nil {
		t.Fatal("expected error from Inspect with nil archive")
	}

	parent := makeSession("err-parent", []domain.Node{userNode("p1", "", "hi")}, "p1")
	child := makeSession("err-child", []domain.Node{userNode("c1", "", "sub")}, "c1")
	child.Identity = domain.SubagentIdentity(parent.ID, parent.RawSessionID, "")

	t.Run("GetSyncState unexpected error", func(t *testing.T) {
		stub := newStubArchive()
		stub.addSession(child)
		stub.syncStateErr[parent.ID] = boom
		if _, err := projector.New(stub).Inspect(ctx, domain.InspectQuery{SessionID: child.ID}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("FindChildren root error", func(t *testing.T) {
		stub := newStubArchive()
		stub.addSession(parent)
		stub.findChildrenErr[parent.ID] = boom
		if _, err := projector.New(stub).Inspect(ctx, domain.InspectQuery{SessionID: parent.ID}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("rollup child Get unexpected error", func(t *testing.T) {
		stub := newStubArchive()
		stub.addSession(parent)
		stub.addSession(child)
		stub.getErr[child.ID] = boom
		if _, err := projector.New(stub).Inspect(ctx, domain.InspectQuery{SessionID: parent.ID}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("rollup grandchild FindChildren error", func(t *testing.T) {
		stub := newStubArchive()
		stub.addSession(parent)
		stub.addSession(child)
		stub.findChildrenErr[child.ID] = boom
		if _, err := projector.New(stub).Inspect(ctx, domain.InspectQuery{SessionID: parent.ID}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})
}

func BenchmarkProjectorInspect1000(b *testing.B) {
	const nodeCount = 1000
	nodes := make([]domain.Node, 0, nodeCount)
	var prev domain.NodeID
	for i := 0; i < nodeCount; i++ {
		id := domain.NodeID(fmt.Sprintf("n%04d", i))
		var node domain.Node
		switch {
		case i == 700:
			node = domain.Node{
				ID:             id,
				ParentID:       prev,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.CompactPayload{
					Summary:         "compacted summary",
					FirstKeptNodeID: "n0650",
					Usage:           &domain.TokenUsage{InputTokens: 500, OutputTokens: 120},
				},
			}
		case i == 800:
			node = domain.Node{
				ID:             id,
				ParentID:       prev,
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n0750",
					Operation:    domain.ReplaceEdit("trimmed tool output"),
				},
			}
		case i == 850:
			node = domain.Node{
				ID:             id,
				ParentID:       prev,
				Visibility:     domain.VisibilityHidden,
				InModelContext: false,
				Payload: &domain.ContextEditPayload{
					TargetNodeID: "n0760",
					Operation:    domain.OmitEdit(),
				},
			}
		case i%4 == 0:
			node = userNode(id, prev, "user prompt payload")
		case i%4 == 1:
			node = assistantNode(id, prev, "assistant response payload", &domain.TokenUsage{
				InputTokens:     120,
				OutputTokens:    45,
				CacheReadTokens: 80,
			})
		case i%4 == 2:
			node = domain.Node{
				ID:             id,
				ParentID:       prev,
				Visibility:     domain.VisibilityVisible,
				InModelContext: true,
				Payload: &domain.ToolResultPayload{
					ToolCallID:  domain.ToolCallID(fmt.Sprintf("tc%04d", i)),
					ToolName:    "read_file",
					OutputText:  "file contents",
					Outcome:     domain.ToolSucceeded(),
					NestedUsage: &domain.TokenUsage{InputTokens: 10, OutputTokens: 5},
				},
			}
		default:
			node = domain.Node{
				ID:             id,
				ParentID:       prev,
				Visibility:     domain.VisibilityHidden,
				InModelContext: i%8 == 3,
				Payload: &domain.SystemPayload{
					Kind:    domain.SystemEventSystemReminder,
					Content: "system note",
				},
			}
		}
		nodes = append(nodes, node)
		prev = id
	}

	stub := newStubArchive()
	sess := makeSession("bench-1000", nodes, prev)
	stub.addSession(sess)
	proj := projector.New(stub)
	ctx := context.Background()

	b.Run("FullTimeline", func(b *testing.B) {
		query := domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.FullTimelineView(false, ""),
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			view, err := proj.Inspect(ctx, query)
			if err != nil {
				b.Fatalf("Inspect: %v", err)
			}
			if len(view.Items) == 0 {
				b.Fatal("empty items")
			}
		}
	})

	b.Run("ModelContext", func(b *testing.B) {
		query := domain.InspectQuery{
			SessionID: sess.ID,
			Mode:      domain.ModelContextView(""),
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			view, err := proj.Inspect(ctx, query)
			if err != nil {
				b.Fatalf("Inspect: %v", err)
			}
			if len(view.Items) == 0 {
				b.Fatal("empty items")
			}
		}
	})
}
