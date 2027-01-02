package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"tinyharness/internal/gateway"
	"tinyharness/internal/llm"
	"tinyharness/internal/model"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
)

const defaultSystemPrompt = "You are tinyHarness, a reliable coding agent running inside an isolated storage-compute separated sandbox. Inspect files, apply minimal fixes, and verify with tests."

type Dependencies struct {
	Store     store.Store
	Workspace sandbox.WorkspaceManager
	Pool      *sandbox.WarmPool
	Policy    gateway.PolicyEngine
	Context   ContextManager
	Tools     *ToolRegistry
	LLM       llm.Provider
	Events    *EventHub
	MaxTurns  int
}

type StartSessionRequest struct {
	Title        string             `json:"title"`
	Prompt       string             `json:"prompt"`
	Model        string             `json:"model"`
	Flags        model.HarnessFlags `json:"flags"`
	InitialFiles map[string]string  `json:"initial_files,omitempty"`
}

type rememberedRule struct {
	toolName string
	key      string // normalized args signature or command prefix
	decision gateway.Decision
	reason   string
}

type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Runner struct {
	deps Dependencies

	mu           sync.Mutex
	sessionLocks map[string]*sync.Mutex
	activeRuns   map[string]*activeRun
	sessionRules map[string][]rememberedRule
}

func NewRunner(deps Dependencies) *Runner {
	if deps.Context == nil {
		deps.Context = NewDefaultContextManager()
	}
	if deps.Policy == nil {
		deps.Policy = gateway.NewDefaultPolicyEngine()
	}
	if deps.Events == nil {
		deps.Events = NewEventHub()
	}
	if deps.Tools == nil {
		deps.Tools = NewBuiltinToolRegistry(deps.Workspace, deps.Pool)
	}
	if deps.MaxTurns <= 0 {
		deps.MaxTurns = 12
	}
	return &Runner{
		deps:         deps,
		sessionLocks: make(map[string]*sync.Mutex),
		activeRuns:   make(map[string]*activeRun),
		sessionRules: make(map[string][]rememberedRule),
	}
}

func (r *Runner) lockSession(sessionID string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.sessionLocks[sessionID]
	if !ok {
		l = &sync.Mutex{}
		r.sessionLocks[sessionID] = l
	}
	return l
}

// StartSession initializes a workspace + session and executes synchronously until completion or approval pause.
func (r *Runner) StartSession(ctx context.Context, req StartSessionRequest) (*model.Session, error) {
	sess, err := r.prepareSession(ctx, req)
	if err != nil {
		return nil, err
	}
	return r.runTracked(ctx, sess)
}

// StartSessionAsync initializes the session immediately (returning session_id for live SSE streaming)
// and executes the agent loop in a cancellable background goroutine.
func (r *Runner) StartSessionAsync(ctx context.Context, req StartSessionRequest) (*model.Session, error) {
	sess, err := r.prepareSession(ctx, req)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	ar := &activeRun{cancel: cancel, done: make(chan struct{})}
	r.mu.Lock()
	r.activeRuns[sess.ID] = ar
	r.mu.Unlock()

	go func() {
		defer close(ar.done)
		defer func() {
			r.mu.Lock()
			if r.activeRuns[sess.ID] == ar {
				delete(r.activeRuns, sess.ID)
			}
			r.mu.Unlock()
		}()
		_, _ = r.executeLoopLocked(runCtx, sess)
	}()

	cp := *sess
	return &cp, nil
}

// CancelSession interrupts an in-flight session promptly and persists cancelled status.
func (r *Runner) CancelSession(ctx context.Context, sessionID string) (*model.Session, error) {
	r.mu.Lock()
	ar, running := r.activeRuns[sessionID]
	r.mu.Unlock()

	if running {
		ar.cancel()
		select {
		case <-ar.done:
		case <-time.After(3 * time.Second):
		}
	}

	sess, err := r.deps.Store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == model.SessionStatusRunning || sess.Status == model.SessionStatusWaitingApproval || sess.Status == model.SessionStatusPending {
		sess.Status = model.SessionStatusCancelled
		sess.ErrorMessage = "cancelled by operator"
		if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
			return nil, err
		}
		r.deps.Events.Publish(Event{
			Type:      "run_cancelled",
			SessionID: sess.ID,
			Payload:   map[string]string{"status": string(sess.Status)},
		})
	}
	return sess, nil
}

func (r *Runner) prepareSession(ctx context.Context, req StartSessionRequest) (*model.Session, error) {
	if req.Model == "" {
		req.Model = "demo-mock"
	}
	if req.Title == "" {
		req.Title = "Agent Session"
	}
	if req.Flags == (model.HarnessFlags{}) {
		req.Flags = model.DefaultHarnessFlags()
	}

	wsID := "ws-" + uuid.NewString()[:8]
	paths, err := r.deps.Workspace.Init(ctx, wsID, req.InitialFiles)
	if err != nil {
		return nil, fmt.Errorf("init workspace: %w", err)
	}

	now := time.Now()
	wsModel := &model.Workspace{
		ID:           wsID,
		Name:         req.Title,
		HostPath:     paths.WorkDir,
		SnapshotDir:  paths.SnapshotDir,
		Status:       model.WorkspaceStatusActive,
		LastActiveAt: now,
	}
	if err := r.deps.Store.CreateWorkspace(ctx, wsModel); err != nil {
		return nil, err
	}

	sess := &model.Session{
		ID:          "sess-" + uuid.NewString()[:8],
		Title:       req.Title,
		WorkspaceID: wsID,
		Model:       req.Model,
		Status:      model.SessionStatusRunning,
	}
	sess.SetFlags(req.Flags)
	if err := r.deps.Store.CreateSession(ctx, sess); err != nil {
		return nil, err
	}

	userInput, _ := json.Marshal(map[string]string{"prompt": req.Prompt})
	if err := r.appendStep(ctx, sess, &model.Step{
		ID:         "step-" + uuid.NewString()[:8],
		SessionID:  sess.ID,
		Seq:        1,
		Kind:       model.StepKindUser,
		InputJSON:  string(userInput),
		SnapshotID: paths.BaselineID,
	}); err != nil {
		return nil, err
	}
	return sess, nil
}

func (r *Runner) runTracked(ctx context.Context, sess *model.Session) (*model.Session, error) {
	runCtx, cancel := context.WithCancel(ctx)
	ar := &activeRun{cancel: cancel, done: make(chan struct{})}
	r.mu.Lock()
	r.activeRuns[sess.ID] = ar
	r.mu.Unlock()
	defer func() {
		close(ar.done)
		r.mu.Lock()
		if r.activeRuns[sess.ID] == ar {
			delete(r.activeRuns, sess.ID)
		}
		r.mu.Unlock()
	}()
	return r.executeLoopLocked(runCtx, sess)
}

func (r *Runner) ResolveApproval(ctx context.Context, approvalID string, approve bool, comment string) (*model.Session, error) {
	return r.ResolveApprovalWithOptions(ctx, approvalID, approve, comment, false)
}

// ResolveApprovalWithOptions resolves a pending human gate and optionally remembers the decision
// as a session-scoped policy rule (Living System Invariant 7: closed feedback loop).
func (r *Runner) ResolveApprovalWithOptions(ctx context.Context, approvalID string, approve bool, comment string, rememberRule bool) (*model.Session, error) {
	ap, err := r.deps.Store.GetApproval(ctx, approvalID)
	if err != nil {
		return nil, err
	}

	l := r.lockSession(ap.SessionID)
	l.Lock()
	// Re-read approval under per-session lock to guard against double-click races.
	ap, err = r.deps.Store.GetApproval(ctx, approvalID)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	if ap.Status != model.ApprovalStatusPending {
		l.Unlock()
		return nil, fmt.Errorf("approval %s already resolved (%s)", ap.ID, ap.Status)
	}

	status := model.ApprovalStatusRejected
	if approve {
		status = model.ApprovalStatusApproved
	}
	if err := r.deps.Store.ResolveApproval(ctx, ap.ID, status, comment); err != nil {
		l.Unlock()
		return nil, err
	}

	var args map[string]any
	_ = json.Unmarshal([]byte(ap.ArgsJSON), &args)

	if rememberRule {
		dec := gateway.DecisionDeny
		reason := fmt.Sprintf("remembered human rejection: %s", comment)
		if approve {
			dec = gateway.DecisionAllow
			reason = fmt.Sprintf("remembered human approval: %s", comment)
		}
		r.rememberSessionRule(ap.SessionID, rememberedRule{
			toolName: ap.ToolName,
			key:      toolRuleKey(ap.ToolName, args),
			decision: dec,
			reason:   reason,
		})
	}

	sess, err := r.deps.Store.GetSession(ctx, ap.SessionID)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	sess.Status = model.SessionStatusRunning
	if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
		l.Unlock()
		return nil, err
	}

	r.deps.Events.Publish(Event{
		Type:      "approval_resolved",
		SessionID: sess.ID,
		Payload: map[string]any{
			"approval_id":   ap.ID,
			"status":        status,
			"comment":       comment,
			"remember_rule": rememberRule,
		},
	})

	steps, err := r.deps.Store.ListSteps(ctx, sess.ID)
	if err != nil {
		l.Unlock()
		return nil, err
	}
	nextSeq := len(steps) + 1

	if !approve {
		outJSON, _ := json.Marshal(map[string]any{
			"blocked": true,
			"error":   fmt.Sprintf("Human rejected tool call %s: %s", ap.ToolName, comment),
		})
		if err := r.appendStep(ctx, sess, &model.Step{
			ID:         "step-" + uuid.NewString()[:8],
			SessionID:  sess.ID,
			Seq:        nextSeq,
			Kind:       model.StepKindTool,
			ToolName:   ap.ToolName,
			ToolCallID: ap.ToolCallID,
			InputJSON:  ap.ArgsJSON,
			OutputJSON: string(outJSON),
		}); err != nil {
			l.Unlock()
			return nil, err
		}
		l.Unlock()
		return r.runTracked(ctx, sess)
	}

	sbxID, err := r.attachSandbox(ctx, sess)
	if err != nil {
		l.Unlock()
		return r.failSession(ctx, sess, err)
	}
	callID := ap.ToolCallID
	if callID == "" {
		callID = ap.StepID
	}
	toolStep := r.runSingleTool(ctx, sess, sbxID, nextSeq, llm.ToolCall{
		ID:   callID,
		Name: ap.ToolName,
		Args: args,
	})
	r.hibernateSandbox(ctx, sess, sbxID)
	if err := r.appendStep(ctx, sess, toolStep); err != nil {
		l.Unlock()
		return nil, err
	}
	l.Unlock()
	return r.runTracked(ctx, sess)
}

func (r *Runner) ForkSession(ctx context.Context, parentSessionID, stepID, newPrompt string) (*model.Session, error) {
	parent, err := r.deps.Store.GetSession(ctx, parentSessionID)
	if err != nil {
		return nil, fmt.Errorf("load parent session: %w", err)
	}
	targetStep, err := r.deps.Store.GetStep(ctx, stepID)
	if err != nil {
		return nil, fmt.Errorf("load target step: %w", err)
	}
	if targetStep.SessionID != parent.ID {
		return nil, fmt.Errorf("step %s does not belong to session %s", stepID, parent.ID)
	}

	history, err := r.deps.Store.ListStepsUpToSeq(ctx, parent.ID, targetStep.Seq)
	if err != nil {
		return nil, err
	}

	var snapID string
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].SnapshotID != "" {
			snapID = history[i].SnapshotID
			break
		}
	}
	if snapID == "" {
		res, err := r.deps.Workspace.Snapshot(ctx, parent.WorkspaceID, "fork-fallback")
		if err != nil {
			return nil, err
		}
		snapID = res.SnapshotID
	}

	forkWSID := "ws-" + uuid.NewString()[:8]
	forkPaths, err := r.deps.Workspace.Fork(ctx, parent.WorkspaceID, snapID, forkWSID)
	if err != nil {
		return nil, fmt.Errorf("fork workspace: %w", err)
	}
	if err := r.deps.Store.CreateWorkspace(ctx, &model.Workspace{
		ID:           forkWSID,
		Name:         parent.Title + " (fork)",
		HostPath:     forkPaths.WorkDir,
		SnapshotDir:  forkPaths.SnapshotDir,
		Status:       model.WorkspaceStatusActive,
		LastActiveAt: time.Now(),
	}); err != nil {
		return nil, err
	}

	child := &model.Session{
		ID:               "sess-" + uuid.NewString()[:8],
		Title:            fmt.Sprintf("%s [fork #%d]", parent.Title, targetStep.Seq),
		ParentSessionID:  parent.ID,
		ForkFromStepID:   targetStep.ID,
		WorkspaceID:      forkWSID,
		Model:            parent.Model,
		Status:           model.SessionStatusRunning,
		HarnessFlagsJSON: parent.HarnessFlagsJSON,
	}
	if err := r.deps.Store.CreateSession(ctx, child); err != nil {
		return nil, err
	}

	seq := 0
	for _, old := range history {
		seq++
		cloned := old
		cloned.ID = "step-" + uuid.NewString()[:8]
		cloned.SessionID = child.ID
		cloned.Seq = seq
		if err := r.deps.Store.CreateStep(ctx, &cloned); err != nil {
			return nil, err
		}
	}

	if strings.TrimSpace(newPrompt) != "" {
		seq++
		inJSON, _ := json.Marshal(map[string]string{"prompt": newPrompt})
		if err := r.appendStep(ctx, child, &model.Step{
			ID:         "step-" + uuid.NewString()[:8],
			SessionID:  child.ID,
			Seq:        seq,
			Kind:       model.StepKindUser,
			InputJSON:  string(inJSON),
			SnapshotID: forkPaths.BaselineID,
		}); err != nil {
			return nil, err
		}
	}

	r.deps.Events.Publish(Event{
		Type:      "session_forked",
		SessionID: child.ID,
		Payload:   map[string]any{"parent_session_id": parent.ID, "fork_from_step_id": targetStep.ID, "snapshot_id": snapID},
	})

	return r.runTracked(ctx, child)
}

func (r *Runner) executeLoopLocked(ctx context.Context, sess *model.Session) (*model.Session, error) {
	l := r.lockSession(sess.ID)
	l.Lock()
	defer l.Unlock()

	sbxID, err := r.attachSandbox(ctx, sess)
	if err != nil {
		return r.failSession(ctx, sess, err)
	}
	defer r.hibernateSandbox(context.Background(), sess, sbxID)

	flags := sess.Flags()
	tools := r.deps.Tools.Definitions()

	for turn := 0; turn < r.deps.MaxTurns; turn++ {
		if ctx.Err() != nil {
			return r.markCancelled(sess)
		}

		steps, err := r.deps.Store.ListSteps(ctx, sess.ID)
		if err != nil {
			return r.failSession(ctx, sess, err)
		}
		seq := len(steps)
		msgs := rebuildMessages(steps)

		breakdown := r.deps.Context.Estimate(defaultSystemPrompt, tools, msgs)
		if flags.Compaction && flags.MaxContextTok > 0 && r.deps.Context.ShouldCompact(breakdown, flags.MaxContextTok) {
			compacted, cRes := r.deps.Context.Compact(msgs, 4)
			if cRes.DroppedMessages > 0 {
				msgs = compacted
				breakdown = r.deps.Context.Estimate(defaultSystemPrompt, tools, msgs)
				cJSON, _ := json.Marshal(cRes)
				tbJSON, _ := json.Marshal(breakdown)
				seq++
				if err := r.appendStep(ctx, sess, &model.Step{
					ID:                 "step-" + uuid.NewString()[:8],
					SessionID:          sess.ID,
					Seq:                seq,
					Kind:               model.StepKindCompaction,
					OutputJSON:         string(cJSON),
					TokenBreakdownJSON: string(tbJSON),
				}); err != nil {
					return r.failSession(ctx, sess, err)
				}
			}
		}

		start := time.Now()
		resp, err := r.deps.LLM.Complete(ctx, llm.Request{
			Model:        sess.Model,
			SystemPrompt: defaultSystemPrompt,
			Messages:     msgs,
			Tools:        tools,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return r.markCancelled(sess)
			}
			return r.failSession(ctx, sess, err)
		}

		stepTokens := resp.PromptTokens + resp.CompletionTokens
		if stepTokens == 0 {
			stepTokens = breakdown.Total
		}
		sess.TotalTokens += stepTokens

		outJSON, _ := json.Marshal(resp)
		tbJSON, _ := json.Marshal(breakdown)
		seq++
		llmStep := &model.Step{
			ID:                 "step-" + uuid.NewString()[:8],
			SessionID:          sess.ID,
			Seq:                seq,
			Kind:               model.StepKindLLM,
			OutputJSON:         string(outJSON),
			TokenBreakdownJSON: string(tbJSON),
			DurationMs:         time.Since(start).Milliseconds(),
		}
		if err := r.appendStep(ctx, sess, llmStep); err != nil {
			return nil, err
		}

		if len(resp.ToolCalls) == 0 {
			sess.Status = model.SessionStatusCompleted
			if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
				log.Printf("harness: update completed session %s failed: %v", sess.ID, err)
			}
			r.deps.Events.Publish(Event{
				Type:      "run_finished",
				SessionID: sess.ID,
				Payload:   map[string]any{"status": sess.Status, "total_tokens": sess.TotalTokens},
			})
			return sess, nil
		}

		for _, tc := range resp.ToolCalls {
			if ctx.Err() != nil {
				return r.markCancelled(sess)
			}
			if flags.PolicyGate {
				decision, reason := r.evaluatePolicy(ctx, sess.ID, tc)
				switch decision {
				case gateway.DecisionDeny:
					seq++
					inJSON, _ := json.Marshal(tc.Args)
					denyOut, _ := json.Marshal(map[string]any{"blocked": true, "policy_decision": "deny", "error": reason})
					if err := r.appendStep(ctx, sess, &model.Step{
						ID:         "step-" + uuid.NewString()[:8],
						SessionID:  sess.ID,
						Seq:        seq,
						Kind:       model.StepKindTool,
						ToolName:   tc.Name,
						ToolCallID: tc.ID,
						InputJSON:  string(inJSON),
						OutputJSON: string(denyOut),
					}); err != nil {
						return nil, err
					}
					continue
				case gateway.DecisionRequireApproval:
					seq++
					argsBytes, _ := json.Marshal(tc.Args)
					apStepID := "step-" + uuid.NewString()[:8]
					ap := &model.Approval{
						ID:             "ap-" + uuid.NewString()[:8],
						SessionID:      sess.ID,
						StepID:         apStepID,
						ToolName:       tc.Name,
						ToolCallID:     tc.ID,
						ArgsJSON:       string(argsBytes),
						Reason:         reason,
						ContextSummary: buildApprovalContextSummary(sess, steps, tc),
						Status:         model.ApprovalStatusPending,
					}
					if err := r.deps.Store.CreateApproval(ctx, ap); err != nil {
						return r.failSession(ctx, sess, err)
					}
					apOut, _ := json.Marshal(ap)
					if err := r.appendStep(ctx, sess, &model.Step{
						ID:         apStepID,
						SessionID:  sess.ID,
						Seq:        seq,
						Kind:       model.StepKindApproval,
						ToolName:   tc.Name,
						ToolCallID: tc.ID,
						InputJSON:  string(argsBytes),
						OutputJSON: string(apOut),
					}); err != nil {
						return nil, err
					}
					sess.Status = model.SessionStatusWaitingApproval
					if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
						log.Printf("harness: update waiting_approval session %s failed: %v", sess.ID, err)
					}
					r.deps.Events.Publish(Event{
						Type:      "approval_required",
						SessionID: sess.ID,
						Payload:   ap,
					})
					return sess, nil
				}
			}

			seq++
			toolStep := r.runSingleTool(ctx, sess, sbxID, seq, tc)
			if err := r.appendStep(ctx, sess, toolStep); err != nil {
				return nil, err
			}
		}
	}

	sess.Status = model.SessionStatusCompleted
	if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
		log.Printf("harness: update session %s failed: %v", sess.ID, err)
	}
	return sess, nil
}

func (r *Runner) evaluatePolicy(ctx context.Context, sessionID string, tc llm.ToolCall) (gateway.Decision, string) {
	key := toolRuleKey(tc.Name, tc.Args)
	r.mu.Lock()
	rules := append([]rememberedRule(nil), r.sessionRules[sessionID]...)
	r.mu.Unlock()
	for i := len(rules) - 1; i >= 0; i-- {
		if rules[i].toolName == tc.Name && rules[i].key == key {
			return rules[i].decision, rules[i].reason
		}
	}
	return r.deps.Policy.Evaluate(ctx, gateway.ToolCall{
		ToolName: tc.Name,
		Args:     tc.Args,
	})
}

func (r *Runner) rememberSessionRule(sessionID string, rule rememberedRule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionRules[sessionID] = append(r.sessionRules[sessionID], rule)
}

func toolRuleKey(toolName string, args map[string]any) string {
	if toolName == "run_shell" {
		if cmd, ok := args["cmd"].(string); ok {
			fields := strings.Fields(strings.ToLower(cmd))
			if len(fields) >= 2 {
				return fields[0] + " " + fields[1]
			}
			if len(fields) == 1 {
				return fields[0]
			}
		}
	}
	b, _ := json.Marshal(args)
	return string(b)
}

func buildApprovalContextSummary(sess *model.Session, steps []model.Step, tc llm.ToolCall) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Task: %s (steps so far: %d)", sess.Title, len(steps)))
	recentTools := 0
	for i := len(steps) - 1; i >= 0 && recentTools < 2; i-- {
		if steps[i].Kind == model.StepKindTool {
			parts = append(parts, fmt.Sprintf("Recent #%d %s (snap=%s)", steps[i].Seq, steps[i].ToolName, steps[i].SnapshotID))
			recentTools++
		}
	}
	parts = append(parts, fmt.Sprintf("Pending action: %s — approving will execute inside sandbox %s; rejecting feeds reason back to model.", tc.Name, sess.WorkspaceID))
	return strings.Join(parts, " | ")
}

func (r *Runner) runSingleTool(ctx context.Context, sess *model.Session, sbxID string, seq int, tc llm.ToolCall) *model.Step {
	start := time.Now()
	inJSON, _ := json.Marshal(tc.Args)

	execRes := r.deps.Tools.Execute(ctx, tc.Name, ToolExecContext{
		WorkspaceID: sess.WorkspaceID,
		SandboxID:   sbxID,
	}, tc.Args)

	var snapID, diffText string
	if execRes.Mutated && sess.Flags().AutoSnapshot {
		snap, err := r.deps.Workspace.Snapshot(ctx, sess.WorkspaceID, fmt.Sprintf("step-%d-%s", seq, tc.Name))
		if err == nil && snap != nil {
			snapID = snap.SnapshotID
			diffText = snap.Diff
		}
	}

	outJSON, _ := json.Marshal(execRes.Payload)
	return &model.Step{
		ID:         "step-" + uuid.NewString()[:8],
		SessionID:  sess.ID,
		Seq:        seq,
		Kind:       model.StepKindTool,
		ToolName:   tc.Name,
		ToolCallID: tc.ID,
		InputJSON:  string(inJSON),
		OutputJSON: string(outJSON),
		SnapshotID: snapID,
		DiffText:   diffText,
		DurationMs: time.Since(start).Milliseconds(),
	}
}

func (r *Runner) attachSandbox(ctx context.Context, sess *model.Session) (string, error) {
	paths, err := r.deps.Workspace.Paths(sess.WorkspaceID)
	if err != nil {
		return "", err
	}
	inst, meta, err := r.deps.Pool.Acquire(ctx, sess.WorkspaceID, paths.WorkDir, sandbox.SandboxSpec{
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return "", err
	}
	if ws, err := r.deps.Store.GetWorkspace(ctx, sess.WorkspaceID); err == nil {
		ws.ActiveSandboxID = inst.ID
		ws.Status = model.WorkspaceStatusActive
		ws.LastActiveAt = time.Now()
		if err := r.deps.Store.UpdateWorkspace(ctx, ws); err != nil {
			log.Printf("harness: update active workspace %s failed: %v", sess.WorkspaceID, err)
		}
	}
	r.deps.Events.Publish(Event{
		Type:      "sandbox_attached",
		SessionID: sess.ID,
		Payload: map[string]any{
			"sandbox_id":     inst.ID,
			"from_warm_pool": meta.FromWarmPool,
			"acquire_ms":     meta.AcquireDuration.Milliseconds(),
		},
	})
	return inst.ID, nil
}

func (r *Runner) hibernateSandbox(ctx context.Context, sess *model.Session, sbxID string) {
	if err := r.deps.Pool.Hibernate(ctx, sbxID); err != nil {
		log.Printf("harness: hibernate sandbox %s failed: %v", sbxID, err)
	}
	if ws, err := r.deps.Store.GetWorkspace(ctx, sess.WorkspaceID); err == nil {
		ws.ActiveSandboxID = ""
		ws.Status = model.WorkspaceStatusHibernated
		ws.LastActiveAt = time.Now()
		if err := r.deps.Store.UpdateWorkspace(ctx, ws); err != nil {
			log.Printf("harness: update hibernated workspace %s failed: %v", sess.WorkspaceID, err)
		}
	}
}

func (r *Runner) appendStep(ctx context.Context, sess *model.Session, st *model.Step) error {
	if err := r.deps.Store.CreateStep(ctx, st); err != nil {
		return err
	}
	if err := r.deps.Store.UpdateSession(ctx, sess); err != nil {
		log.Printf("harness: update session %s after step %d failed: %v", sess.ID, st.Seq, err)
	}
	r.deps.Events.Publish(Event{
		Type:      "step_recorded",
		SessionID: sess.ID,
		Payload:   st,
	})
	return nil
}

func (r *Runner) markCancelled(sess *model.Session) (*model.Session, error) {
	sess.Status = model.SessionStatusCancelled
	sess.ErrorMessage = "cancelled by operator"
	if err := r.deps.Store.UpdateSession(context.Background(), sess); err != nil {
		log.Printf("harness: mark cancelled session %s failed: %v", sess.ID, err)
	}
	r.deps.Events.Publish(Event{
		Type:      "run_cancelled",
		SessionID: sess.ID,
		Payload:   map[string]string{"status": string(sess.Status)},
	})
	return sess, nil
}

func (r *Runner) failSession(ctx context.Context, sess *model.Session, err error) (*model.Session, error) {
	sess.Status = model.SessionStatusFailed
	sess.ErrorMessage = err.Error()
	if updErr := r.deps.Store.UpdateSession(context.Background(), sess); updErr != nil {
		log.Printf("harness: update failed session %s error: %v", sess.ID, updErr)
	}
	r.deps.Events.Publish(Event{
		Type:      "run_failed",
		SessionID: sess.ID,
		Payload:   map[string]string{"error": err.Error()},
	})
	return sess, err
}

func rebuildMessages(steps []model.Step) []llm.Message {
	msgs := make([]llm.Message, 0, len(steps))
	for _, st := range steps {
		switch st.Kind {
		case model.StepKindUser:
			var in struct {
				Prompt string `json:"prompt"`
			}
			_ = json.Unmarshal([]byte(st.InputJSON), &in)
			msgs = append(msgs, llm.Message{Role: "user", Content: in.Prompt})
		case model.StepKindLLM:
			var resp llm.Response
			_ = json.Unmarshal([]byte(st.OutputJSON), &resp)
			content := resp.FinalText
			if content == "" {
				content = resp.Thought
			}
			msgs = append(msgs, llm.Message{
				Role:      "assistant",
				Content:   content,
				ToolCalls: resp.ToolCalls,
			})
		case model.StepKindTool:
			callID := st.ToolCallID
			if callID == "" {
				callID = st.ID
			}
			msgs = append(msgs, llm.Message{
				Role:       "tool",
				ToolCallID: callID,
				Content:    st.OutputJSON,
			})
		case model.StepKindCompaction:
			var c CompactionResult
			_ = json.Unmarshal([]byte(st.OutputJSON), &c)
			rebuilt := make([]llm.Message, 0, 1+len(c.KeptMessages))
			rebuilt = append(rebuilt, llm.Message{Role: "user", Content: c.Summary})
			rebuilt = append(rebuilt, c.KeptMessages...)
			msgs = rebuilt
		}
	}
	return msgs
}
