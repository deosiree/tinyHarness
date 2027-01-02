package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"tinyharness/internal/model"
	"tinyharness/internal/store"
)

func TestSQLiteStore_WorkspaceSessionStepLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("failed to open in-memory sqlite store: %v", err)
	}
	defer st.Close()

	ws := &model.Workspace{
		ID:           "ws-1",
		Name:         "demo-repo",
		HostPath:     "/tmp/ws-1",
		SnapshotDir:  "/tmp/ws-1-snaps",
		Status:       model.WorkspaceStatusActive,
		LastActiveAt: time.Now(),
	}
	if err := st.CreateWorkspace(ctx, ws); err != nil {
		t.Fatalf("CreateWorkspace failed: %v", err)
	}

	gotWS, err := st.GetWorkspace(ctx, "ws-1")
	if err != nil || gotWS.Name != "demo-repo" {
		t.Fatalf("GetWorkspace mismatch: got=%+v err=%v", gotWS, err)
	}

	parent := &model.Session{
		ID:          "sess-root",
		Title:       "Fix failing unit test",
		WorkspaceID: ws.ID,
		Model:       "mock-sonnet",
		Status:      model.SessionStatusRunning,
	}
	parent.SetFlags(model.DefaultHarnessFlags())
	if err := st.CreateSession(ctx, parent); err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}

	// Append steps out of insertion timing order and verify Seq ordering.
	s2 := &model.Step{ID: "step-2", SessionID: parent.ID, Seq: 2, Kind: model.StepKindTool, ToolName: "write_file", SnapshotID: "snap-2"}
	s1 := &model.Step{ID: "step-1", SessionID: parent.ID, Seq: 1, Kind: model.StepKindLLM, OutputJSON: `{"text":"checking"}`}
	if err := st.CreateStep(ctx, s2); err != nil {
		t.Fatalf("CreateStep s2 failed: %v", err)
	}
	if err := st.CreateStep(ctx, s1); err != nil {
		t.Fatalf("CreateStep s1 failed: %v", err)
	}

	steps, err := st.ListSteps(ctx, parent.ID)
	if err != nil {
		t.Fatalf("ListSteps failed: %v", err)
	}
	if len(steps) != 2 || steps[0].Seq != 1 || steps[1].Seq != 2 {
		t.Fatalf("expected steps ordered by seq [1,2], got %+v", steps)
	}

	// Verify Time-Travel child session linking.
	child := &model.Session{
		ID:              "sess-branch-1",
		Title:           "Fork from step 1",
		ParentSessionID: parent.ID,
		ForkFromStepID:  s1.ID,
		WorkspaceID:     ws.ID,
		Model:           "mock-sonnet",
		Status:          model.SessionStatusPending,
	}
	child.SetFlags(model.DefaultHarnessFlags())
	if err := st.CreateSession(ctx, child); err != nil {
		t.Fatalf("CreateSession child failed: %v", err)
	}

	allSessions, err := st.ListSessions(ctx)
	if err != nil || len(allSessions) != 2 {
		t.Fatalf("expected 2 sessions, got len=%d err=%v", len(allSessions), err)
	}
}

func TestSQLiteStore_ApprovalAndEvalRunAndConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite failed: %v", err)
	}
	defer st.Close()

	ap := &model.Approval{
		ID:        "ap-1",
		SessionID: "sess-1",
		StepID:    "step-3",
		ToolName:  "run_shell",
		ArgsJSON:  `{"cmd":"curl https://example.com"}`,
		Reason:    "network command requires approval",
		Status:    model.ApprovalStatusPending,
	}
	if err := st.CreateApproval(ctx, ap); err != nil {
		t.Fatalf("CreateApproval failed: %v", err)
	}

	if err := st.ResolveApproval(ctx, ap.ID, model.ApprovalStatusApproved, "looks safe"); err != nil {
		t.Fatalf("ResolveApproval failed: %v", err)
	}
	gotAp, err := st.GetApproval(ctx, ap.ID)
	if err != nil || gotAp.Status != model.ApprovalStatusApproved || gotAp.Comment != "looks safe" {
		t.Fatalf("unexpected resolved approval: %+v err=%v", gotAp, err)
	}

	ev := &model.EvalRun{
		ID:               "eval-1",
		Name:             "baseline-v0",
		Suite:            "swebench-mini",
		HarnessFlagsJSON: `{"compaction":false}`,
		TotalCases:       10,
		PassedCases:      6,
		PassRate:         0.6,
		AvgTokens:        4200,
		P95ColdStartMs:   320,
		AttackBlockRate:  0.2,
	}
	if err := st.CreateEvalRun(ctx, ev); err != nil {
		t.Fatalf("CreateEvalRun failed: %v", err)
	}
	runs, err := st.ListEvalRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].PassRate != 0.6 {
		t.Fatalf("unexpected eval runs: %+v err=%v", runs, err)
	}

	// Concurrent step writes should be race-free.
	var wg sync.WaitGroup
	for i := 1; i <= 10; i++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			_ = st.CreateStep(ctx, &model.Step{
				ID:        "c-step-" + time.Now().Format("150405.000000000") + "-" + string(rune('a'+seq)),
				SessionID: "sess-concurrent",
				Seq:       seq,
				Kind:      model.StepKindTool,
			})
		}(i)
	}
	wg.Wait()

	cSteps, err := st.ListSteps(ctx, "sess-concurrent")
	if err != nil || len(cSteps) != 10 {
		t.Fatalf("expected 10 concurrent steps, got %d err=%v", len(cSteps), err)
	}
}

func TestSQLiteStore_RecoverOrphanedStateAndUniqueSeq(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer st.Close()

	// Seed an orphaned running session and an active workspace from a simulated crash.
	_ = st.CreateWorkspace(ctx, &model.Workspace{
		ID:              "ws-orphan",
		Name:            "orphan",
		HostPath:        "/tmp/ws-orphan",
		SnapshotDir:     "/tmp/ws-orphan.git",
		ActiveSandboxID: "sbx-dead-1",
		Status:          model.WorkspaceStatusActive,
		LastActiveAt:    time.Now(),
	})
	_ = st.CreateSession(ctx, &model.Session{
		ID:          "sess-orphan",
		Title:       "Crashed Mid-Run",
		WorkspaceID: "ws-orphan",
		Model:       "mock",
		Status:      model.SessionStatusRunning,
	})

	recSess, recWS, err := st.RecoverOrphanedState(ctx)
	if err != nil {
		t.Fatalf("RecoverOrphanedState failed: %v", err)
	}
	if recSess != 1 || recWS != 1 {
		t.Fatalf("expected 1 recovered session and 1 workspace, got sess=%d ws=%d", recSess, recWS)
	}
	gotSess, _ := st.GetSession(ctx, "sess-orphan")
	if gotSess.Status != model.SessionStatusFailed || gotSess.ErrorMessage == "" {
		t.Fatalf("expected orphaned session marked failed with recovery hint, got %+v", gotSess)
	}
	gotWS, _ := st.GetWorkspace(ctx, "ws-orphan")
	if gotWS.Status != model.WorkspaceStatusHibernated || gotWS.ActiveSandboxID != "" {
		t.Fatalf("expected orphaned workspace reset to hibernated with empty sandbox ID, got %+v", gotWS)
	}

	// Duplicate (session_id, seq) must be rejected by DB unique constraint.
	if err := st.CreateStep(ctx, &model.Step{ID: "u-1", SessionID: "s-uniq", Seq: 1, Kind: model.StepKindUser}); err != nil {
		t.Fatalf("first CreateStep failed: %v", err)
	}
	if err := st.CreateStep(ctx, &model.Step{ID: "u-2", SessionID: "s-uniq", Seq: 1, Kind: model.StepKindLLM}); err == nil {
		t.Fatalf("expected duplicate (session_id, seq) insert to fail unique constraint")
	}
}
