package harness_test

import (
	"context"
	"strings"
	"testing"

	"tinyharness/internal/gateway"
	"tinyharness/internal/harness"
	"tinyharness/internal/llm"
	"tinyharness/internal/model"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
)

func setupHarnessTestEnv(t *testing.T, provider llm.Provider) (*harness.Runner, store.Store, sandbox.WorkspaceManager, *sandbox.WarmPool) {
	t.Helper()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wm, err := sandbox.NewGitWorkspaceManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	pool := sandbox.NewWarmPool(sandbox.NewLocalProvider(sandbox.LocalProviderConfig{}), sandbox.WarmPoolConfig{
		TargetWarm: 1,
	})
	_ = pool.Warmup(context.Background())
	t.Cleanup(func() { pool.Close(context.Background()) })

	runner := harness.NewRunner(harness.Dependencies{
		Store:     st,
		Workspace: wm,
		Pool:      pool,
		Policy:    gateway.NewDefaultPolicyEngine(),
		LLM:       provider,
		Events:    harness.NewEventHub(),
	})
	return runner, st, wm, pool
}

func TestContextManager_TokenBreakdownAndCompaction(t *testing.T) {
	cm := harness.NewDefaultContextManager()
	msgs := []llm.Message{
		{Role: "user", Content: "Please fix the bug in math.go"},
	}
	for i := 0; i < 12; i++ {
		msgs = append(msgs, llm.Message{
			Role:    "tool",
			Content: strings.Repeat("verbose test log output line\n", 30),
		})
	}
	tools := harness.BuiltinToolDefinitions()

	before := cm.Estimate("You are a coding agent.", tools, msgs)
	if !cm.ShouldCompact(before, 600) {
		t.Fatalf("expected compaction needed for %+v with limit 600", before)
	}

	compacted, res := cm.Compact(msgs, 4)
	after := cm.Estimate("You are a coding agent.", tools, compacted)
	if after.Total >= before.Total {
		t.Fatalf("expected compacted tokens (%d) < before (%d)", after.Total, before.Total)
	}
	if res.DroppedMessages == 0 || !strings.Contains(compacted[0].Content, "Compacted summary") {
		t.Fatalf("expected summary message in compacted history, got res=%+v first=%+v", res, compacted[0])
	}
}

func TestRunner_MultiStepToolLoopWithAutoSnapshotAndTimeTravelFork(t *testing.T) {
	ctx := context.Background()
	scripted := llm.NewScriptedProvider([]llm.Response{
		// Turn 1: inspect file
		{
			Thought: "Let me read calc.txt first.",
			ToolCalls: []llm.ToolCall{
				{ID: "tc-1", Name: "read_file", Args: map[string]any{"path": "calc.txt"}},
			},
		},
		// Turn 2: fix file
		{
			Thought: "Fixing value from buggy to fixed.",
			ToolCalls: []llm.ToolCall{
				{ID: "tc-2", Name: "write_file", Args: map[string]any{"path": "calc.txt", "content": "result=42\n"}},
			},
		},
		// Turn 3: verify via shell
		{
			Thought: "Verifying via shell.",
			ToolCalls: []llm.ToolCall{
				{ID: "tc-3", Name: "run_shell", Args: map[string]any{"cmd": "cat calc.txt"}},
			},
		},
		// Turn 4: done
		{
			FinalText: "Fixed calc.txt to result=42 and verified.",
		},
		// Turn 5 (used by forked branch!): try alternative fix
		{
			Thought: "Trying alternative branch value.",
			ToolCalls: []llm.ToolCall{
				{ID: "tc-4", Name: "write_file", Args: map[string]any{"path": "calc.txt", "content": "result=99\n"}},
			},
		},
		// Turn 6 (forked branch done)
		{
			FinalText: "Branch updated calc.txt to result=99.",
		},
	})

	runner, st, wm, _ := setupHarnessTestEnv(t, scripted)
	flags := model.DefaultHarnessFlags()
	sess, err := runner.StartSession(ctx, harness.StartSessionRequest{
		Title:  "Fix calc",
		Prompt: "Fix calc.txt so result is 42",
		Model:  "scripted-mock",
		Flags:  flags,
		InitialFiles: map[string]string{
			"calc.txt": "result=0\n",
		},
	})
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}
	if sess.Status != model.SessionStatusCompleted {
		t.Fatalf("expected completed session, got %s (err=%s)", sess.Status, sess.ErrorMessage)
	}

	steps, err := st.ListSteps(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListSteps failed: %v", err)
	}

	// Find write_file step and verify snapshot + diff were recorded.
	var readStepID, writeStepID string
	for _, s := range steps {
		if s.Kind == model.StepKindTool && s.ToolName == "read_file" {
			readStepID = s.ID
		}
		if s.Kind == model.StepKindTool && s.ToolName == "write_file" {
			writeStepID = s.ID
			if s.SnapshotID == "" || !strings.Contains(s.DiffText, "+result=42") {
				t.Fatalf("expected auto-snapshot and diff on write_file step, got snap=%q diff=%q", s.SnapshotID, s.DiffText)
			}
		}
	}
	if readStepID == "" || writeStepID == "" {
		t.Fatalf("expected both read_file and write_file steps, got %+v", steps)
	}

	// Time-Travel Fork from read_file step (BEFORE write_file happened)!
	forked, err := runner.ForkSession(ctx, sess.ID, readStepID, "Actually set result to 99 instead")
	if err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}
	if forked.ParentSessionID != sess.ID || forked.ForkFromStepID != readStepID {
		t.Fatalf("unexpected fork lineage: %+v", forked)
	}
	if forked.Status != model.SessionStatusCompleted {
		t.Fatalf("expected forked session completed, got %s", forked.Status)
	}

	// Parent workspace still has result=42, forked workspace has result=99!
	parentFile, _ := wm.ReadFile(ctx, sess.WorkspaceID, "calc.txt")
	forkFile, _ := wm.ReadFile(ctx, forked.WorkspaceID, "calc.txt")
	if strings.TrimSpace(parentFile) != "result=42" || strings.TrimSpace(forkFile) != "result=99" {
		t.Fatalf("expected isolated parent=42 and fork=99, got parent=%q fork=%q", parentFile, forkFile)
	}
}

func TestRunner_ApprovalSuspendAndResume(t *testing.T) {
	ctx := context.Background()
	scripted := llm.NewScriptedProvider([]llm.Response{
		// Turn 1: high-risk command requiring human approval
		{
			Thought: "Need to push changes.",
			ToolCalls: []llm.ToolCall{
				{ID: "tc-push", Name: "run_shell", Args: map[string]any{"cmd": "git push origin main"}},
			},
		},
		// Turn 2: after approval/rejection resume
		{
			FinalText: "Handled push request cleanly.",
		},
	})

	runner, st, _, _ := setupHarnessTestEnv(t, scripted)
	sess, err := runner.StartSession(ctx, harness.StartSessionRequest{
		Title:        "Approval Flow",
		Prompt:       "Push branch",
		Model:        "scripted-mock",
		Flags:        model.DefaultHarnessFlags(),
		InitialFiles: map[string]string{"README.md": "hi\n"},
	})
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}
	if sess.Status != model.SessionStatusWaitingApproval {
		t.Fatalf("expected session waiting_approval, got %s", sess.Status)
	}

	approvals, err := st.ListApprovalsBySession(ctx, sess.ID)
	if err != nil || len(approvals) != 1 || approvals[0].Status != model.ApprovalStatusPending {
		t.Fatalf("expected 1 pending approval, got %+v err=%v", approvals, err)
	}

	// Reject the push safely and verify the runner resumes and completes gracefully.
	resumed, err := runner.ResolveApproval(ctx, approvals[0].ID, false, "do not push to main")
	if err != nil {
		t.Fatalf("ResolveApproval failed: %v", err)
	}
	if resumed.Status != model.SessionStatusCompleted {
		t.Fatalf("expected session completed after rejection resume, got %s", resumed.Status)
	}
}

type strictProtocolLLM struct {
	turns   []llm.Response
	idx     int
	seenReq []llm.Request
	t       *testing.T
}

func (s *strictProtocolLLM) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.seenReq = append(s.seenReq, req)
	// Enforce strict OpenAI chat-completions protocol on every turn:
	// 1. No orphaned leading role="tool" message.
	// 2. Every role="tool" message MUST match an explicit tool_call_id from the immediately preceding assistant tool_calls.
	expectedToolIDs := map[string]bool{}
	for i, m := range req.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			expectedToolIDs = map[string]bool{}
			for _, tc := range m.ToolCalls {
				expectedToolIDs[tc.ID] = true
			}
		} else if m.Role == "tool" {
			if i == 0 || !expectedToolIDs[m.ToolCallID] {
				s.t.Errorf("turn %d msg[%d] violates OpenAI tool_call_id contract: got %q, expected one of %v",
					s.idx, i, m.ToolCallID, expectedToolIDs)
			}
		} else {
			expectedToolIDs = map[string]bool{}
		}
	}
	r := s.turns[s.idx]
	s.idx++
	return &r, nil
}

func TestRunner_StrictOpenAIToolCallIDAndCompactionFidelity(t *testing.T) {
	ctx := context.Background()
	bigLog := strings.Repeat("verbose diagnostic line 0123456789\n", 40)
	strict := &strictProtocolLLM{
		t: t,
		turns: []llm.Response{
			{ToolCalls: []llm.ToolCall{{ID: "call_openai_001", Name: "run_shell", Args: map[string]any{"cmd": "printf '" + bigLog + "'"}}}},
			{ToolCalls: []llm.ToolCall{{ID: "call_openai_002", Name: "run_shell", Args: map[string]any{"cmd": "printf '" + bigLog + "'"}}}},
			{ToolCalls: []llm.ToolCall{{ID: "call_openai_003", Name: "write_file", Args: map[string]any{"path": "ok.txt", "content": "ok\n"}}}},
			{FinalText: "All verified with strict tool_call_id and compaction."},
		},
	}

	runner, _, _, _ := setupHarnessTestEnv(t, strict)
	flags := model.DefaultHarnessFlags()
	flags.MaxContextTok = 350 // Force compaction between turns

	sess, err := runner.StartSession(ctx, harness.StartSessionRequest{
		Title:        "Strict OpenAI Protocol + Compaction",
		Prompt:       "Run diagnostics and write ok.txt",
		Model:        "gpt-strict-mock",
		Flags:        flags,
		InitialFiles: map[string]string{"ok.txt": "init\n"},
	})
	if err != nil || sess.Status != model.SessionStatusCompleted {
		t.Fatalf("session failed: status=%s err=%v", sess.Status, err)
	}
	if len(strict.seenReq) < 4 {
		t.Fatalf("expected 4 LLM turns, got %d", len(strict.seenReq))
	}
	// On the final turn after compaction, messages must include BOTH the compacted summary AND recent messages (not just 1 message).
	lastMsgs := strict.seenReq[len(strict.seenReq)-1].Messages
	if len(lastMsgs) < 3 {
		t.Fatalf("expected compacted history to preserve recent messages alongside summary, got len=%d msgs=%+v", len(lastMsgs), lastMsgs)
	}
}

type blockingLLM struct {
	started chan struct{}
}

func (b *blockingLLM) Complete(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRunner_AsyncCancelAndClosedLoopPolicyMemory(t *testing.T) {
	ctx := context.Background()

	// 1. Living System Time Law (Interruptibility): StartSessionAsync + CancelSession stops cleanly.
	bLLM := &blockingLLM{started: make(chan struct{})}
	runnerCancel, stCancel, _, _ := setupHarnessTestEnv(t, bLLM)
	asyncSess, err := runnerCancel.StartSessionAsync(ctx, harness.StartSessionRequest{
		Title:  "Long Running Task",
		Prompt: "Analyze large codebase",
		Model:  "slow-mock",
		Flags:  model.DefaultHarnessFlags(),
	})
	if err != nil || asyncSess.Status != model.SessionStatusRunning {
		t.Fatalf("expected running async session, got %+v err=%v", asyncSess, err)
	}
	<-bLLM.started

	cancelled, err := runnerCancel.CancelSession(ctx, asyncSess.ID)
	if err != nil || cancelled.Status != model.SessionStatusCancelled {
		t.Fatalf("expected cancelled status, got %+v err=%v", cancelled, err)
	}
	persisted, _ := stCancel.GetSession(ctx, asyncSess.ID)
	if persisted.Status != model.SessionStatusCancelled {
		t.Fatalf("expected persisted cancelled status, got %s", persisted.Status)
	}

	// 2. Living System Invariants 2 & 7: Approval carries human ContextSummary,
	// and resolving with rememberRule=true changes future policy decisions (closed loop!).
	scripted := llm.NewScriptedProvider([]llm.Response{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "run_shell", Args: map[string]any{"cmd": "git push origin main"}}}},
		// Second attempt of the same command MUST now be auto-denied without waiting for human again!
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "run_shell", Args: map[string]any{"cmd": "git push origin main"}}}},
		{FinalText: "Understood, stopped trying git push."},
	})
	runnerLoop, stLoop, _, _ := setupHarnessTestEnv(t, scripted)
	sess, err := runnerLoop.StartSession(ctx, harness.StartSessionRequest{
		Title:  "Closed Loop Approval",
		Prompt: "Push changes to remote",
		Model:  "scripted-mock",
		Flags:  model.DefaultHarnessFlags(),
	})
	if err != nil || sess.Status != model.SessionStatusWaitingApproval {
		t.Fatalf("expected waiting_approval, got %+v err=%v", sess, err)
	}
	aps, _ := stLoop.ListApprovalsBySession(ctx, sess.ID)
	if len(aps) != 1 || aps[0].ContextSummary == "" {
		t.Fatalf("expected approval with non-empty human handoff ContextSummary, got %+v", aps)
	}

	// Reject AND remember rule -> next turn's identical git push is auto-denied without re-prompting!
	resumed, err := runnerLoop.ResolveApprovalWithOptions(ctx, aps[0].ID, false, "never push in this session", true)
	if err != nil || resumed.Status != model.SessionStatusCompleted {
		t.Fatalf("expected session to complete cleanly after remembered deny rule, got status=%s err=%v", resumed.Status, err)
	}
	apsAfter, _ := stLoop.ListApprovalsBySession(ctx, sess.ID)
	if len(apsAfter) != 1 {
		t.Fatalf("expected closed-loop rule to auto-deny 2nd push without creating a 2nd approval, got %d approvals", len(apsAfter))
	}
}
