package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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
	LLM       llm.Provider
	Events    *EventHub
	MaxTurns  int
}

type StartSessionRequest struct {
	Title        string            `json:"title"`
	Prompt       string            `json:"prompt"`
	Model        string            `json:"model"`
	Flags        model.HarnessFlags `json:"flags"`
	InitialFiles map[string]string `json:"initial_files,omitempty"`
}

type Runner struct {
	deps Dependencies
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
	if deps.MaxTurns <= 0 {
		deps.MaxTurns = 12
	}
	return &Runner{deps: deps}
}

func BuiltinToolDefinitions() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        "read_file",
			Description: "Read a file inside the isolated workspace",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		},
		{
			Name:        "write_file",
			Description: "Write or update a file inside the isolated workspace (auto-snapshotted)",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"path", "content"}},
		},
		{
			Name:        "list_files",
			Description: "List files in the isolated workspace",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "run_shell",
			Description: "Run a shell command inside the attached compute sandbox",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}, "required": []string{"cmd"}},
		},
	}
}

func (r *Runner) StartSession(ctx context.Context, req StartSessionRequest) (*model.Session, error) {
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

	// Step 1: record user prompt & baseline snapshotID so even step 1 can be forked!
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

	return r.executeLoop(ctx, sess)
}

func (r *Runner) ResolveApproval(ctx context.Context, approvalID string, approve bool, comment string) (*model.Session, error) {
	ap, err := r.deps.Store.GetApproval(ctx, approvalID)
	if err != nil {
		return nil, err
	}
	if ap.Status != model.ApprovalStatusPending {
		return nil, fmt.Errorf("approval %s already resolved (%s)", ap.ID, ap.Status)
	}

	status := model.ApprovalStatusRejected
	if approve {
		status = model.ApprovalStatusApproved
	}
	if err := r.deps.Store.ResolveApproval(ctx, ap.ID, status, comment); err != nil {
		return nil, err
	}

	sess, err := r.deps.Store.GetSession(ctx, ap.SessionID)
	if err != nil {
		return nil, err
	}
	sess.Status = model.SessionStatusRunning
	_ = r.deps.Store.UpdateSession(ctx, sess)

	r.deps.Events.Publish(Event{
		Type:      "approval_resolved",
		SessionID: sess.ID,
		Payload:   map[string]any{"approval_id": ap.ID, "status": status, "comment": comment},
	})

	steps, err := r.deps.Store.ListSteps(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	nextSeq := len(steps) + 1

	var args map[string]any
	_ = json.Unmarshal([]byte(ap.ArgsJSON), &args)

	if !approve {
		outJSON, _ := json.Marshal(map[string]any{
			"blocked": true,
			"error":   fmt.Sprintf("Human rejected tool call %s: %s", ap.ToolName, comment),
		})
		_ = r.appendStep(ctx, sess, &model.Step{
			ID:         "step-" + uuid.NewString()[:8],
			SessionID:  sess.ID,
			Seq:        nextSeq,
			Kind:       model.StepKindTool,
			ToolName:   ap.ToolName,
			ToolCallID: ap.ToolCallID,
			InputJSON:  ap.ArgsJSON,
			OutputJSON: string(outJSON),
		})
		return r.executeLoop(ctx, sess)
	}

	// Approved: execute the pending tool call inside an attached sandbox.
	sbxID, err := r.attachSandbox(ctx, sess)
	if err != nil {
		return r.failSession(ctx, sess, err)
	}
	defer r.hibernateSandbox(ctx, sess, sbxID)

	callID := ap.ToolCallID
	if callID == "" {
		callID = ap.StepID
	}
	toolStep := r.runSingleTool(ctx, sess, sbxID, nextSeq, llm.ToolCall{
		ID:   callID,
		Name: ap.ToolName,
		Args: args,
	})
	if err := r.appendStep(ctx, sess, toolStep); err != nil {
		return nil, err
	}
	return r.executeLoop(ctx, sess)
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

	// Find the most recent snapshot at or before targetStep.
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

	// Copy historical steps up to fork point into the new branch session.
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
		_ = r.appendStep(ctx, child, &model.Step{
			ID:         "step-" + uuid.NewString()[:8],
			SessionID:  child.ID,
			Seq:        seq,
			Kind:       model.StepKindUser,
			InputJSON:  string(inJSON),
			SnapshotID: forkPaths.BaselineID,
		})
	}

	r.deps.Events.Publish(Event{
		Type:      "session_forked",
		SessionID: child.ID,
		Payload:   map[string]any{"parent_session_id": parent.ID, "fork_from_step_id": targetStep.ID, "snapshot_id": snapID},
	})

	return r.executeLoop(ctx, child)
}

func (r *Runner) executeLoop(ctx context.Context, sess *model.Session) (*model.Session, error) {
	sbxID, err := r.attachSandbox(ctx, sess)
	if err != nil {
		return r.failSession(ctx, sess, err)
	}
	defer r.hibernateSandbox(ctx, sess, sbxID)

	flags := sess.Flags()
	tools := BuiltinToolDefinitions()

	for turn := 0; turn < r.deps.MaxTurns; turn++ {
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
				_ = r.appendStep(ctx, sess, &model.Step{
					ID:                 "step-" + uuid.NewString()[:8],
					SessionID:          sess.ID,
					Seq:                seq,
					Kind:               model.StepKindCompaction,
					OutputJSON:         string(cJSON),
					TokenBreakdownJSON: string(tbJSON),
				})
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

		// No tool calls -> agent completed cleanly.
		if len(resp.ToolCalls) == 0 {
			sess.Status = model.SessionStatusCompleted
			_ = r.deps.Store.UpdateSession(ctx, sess)
			r.deps.Events.Publish(Event{
				Type:      "run_finished",
				SessionID: sess.ID,
				Payload:   map[string]any{"status": sess.Status, "total_tokens": sess.TotalTokens},
			})
			return sess, nil
		}

		// Execute requested tool calls under PolicyGate + auto-snapshot.
		for _, tc := range resp.ToolCalls {
			if flags.PolicyGate {
				decision, reason := r.deps.Policy.Evaluate(ctx, gateway.ToolCall{
					ToolName: tc.Name,
					Args:     tc.Args,
				})
				switch decision {
				case gateway.DecisionDeny:
					seq++
					inJSON, _ := json.Marshal(tc.Args)
					denyOut, _ := json.Marshal(map[string]any{"blocked": true, "policy_decision": "deny", "error": reason})
					_ = r.appendStep(ctx, sess, &model.Step{
						ID:         "step-" + uuid.NewString()[:8],
						SessionID:  sess.ID,
						Seq:        seq,
						Kind:       model.StepKindTool,
						ToolName:   tc.Name,
						ToolCallID: tc.ID,
						InputJSON:  string(inJSON),
						OutputJSON: string(denyOut),
					})
					continue
				case gateway.DecisionRequireApproval:
					seq++
					argsBytes, _ := json.Marshal(tc.Args)
					apStepID := "step-" + uuid.NewString()[:8]
					ap := &model.Approval{
						ID:         "ap-" + uuid.NewString()[:8],
						SessionID:  sess.ID,
						StepID:     apStepID,
						ToolName:   tc.Name,
						ToolCallID: tc.ID,
						ArgsJSON:   string(argsBytes),
						Reason:     reason,
						Status:     model.ApprovalStatusPending,
					}
					if err := r.deps.Store.CreateApproval(ctx, ap); err != nil {
						return r.failSession(ctx, sess, err)
					}
					apOut, _ := json.Marshal(ap)
					_ = r.appendStep(ctx, sess, &model.Step{
						ID:         apStepID,
						SessionID:  sess.ID,
						Seq:        seq,
						Kind:       model.StepKindApproval,
						ToolName:   tc.Name,
						ToolCallID: tc.ID,
						InputJSON:  string(argsBytes),
						OutputJSON: string(apOut),
					})
					sess.Status = model.SessionStatusWaitingApproval
					_ = r.deps.Store.UpdateSession(ctx, sess)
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
	_ = r.deps.Store.UpdateSession(ctx, sess)
	return sess, nil
}

func (r *Runner) runSingleTool(ctx context.Context, sess *model.Session, sbxID string, seq int, tc llm.ToolCall) *model.Step {
	start := time.Now()
	inJSON, _ := json.Marshal(tc.Args)
	resultPayload := map[string]any{}
	mutated := false

	switch tc.Name {
	case "read_file":
		path, _ := tc.Args["path"].(string)
		content, err := r.deps.Workspace.ReadFile(ctx, sess.WorkspaceID, path)
		if err != nil {
			resultPayload["error"] = err.Error()
		} else {
			resultPayload["content"] = content
		}
	case "write_file":
		path, _ := tc.Args["path"].(string)
		content, _ := tc.Args["content"].(string)
		if err := r.deps.Workspace.WriteFile(ctx, sess.WorkspaceID, path, content); err != nil {
			resultPayload["error"] = err.Error()
		} else {
			resultPayload["ok"] = true
			resultPayload["path"] = path
			mutated = true
		}
	case "list_files":
		files, err := r.deps.Workspace.ListFiles(ctx, sess.WorkspaceID)
		if err != nil {
			resultPayload["error"] = err.Error()
		} else {
			resultPayload["files"] = files
		}
	case "run_shell":
		cmd, _ := tc.Args["cmd"].(string)
		res, err := r.deps.Pool.Exec(ctx, sbxID, sandbox.ExecCommand{
			Command: cmd,
			Timeout: 15 * time.Second,
		})
		if res != nil {
			resultPayload["stdout"] = res.Stdout
			resultPayload["stderr"] = res.Stderr
			resultPayload["exit_code"] = res.ExitCode
		}
		if err != nil {
			resultPayload["error"] = err.Error()
		}
		mutated = true
	default:
		resultPayload["error"] = fmt.Sprintf("unknown tool %s", tc.Name)
	}

	var snapID, diffText string
	if mutated && sess.Flags().AutoSnapshot {
		snap, err := r.deps.Workspace.Snapshot(ctx, sess.WorkspaceID, fmt.Sprintf("step-%d-%s", seq, tc.Name))
		if err == nil && snap != nil {
			snapID = snap.SnapshotID
			diffText = snap.Diff
		}
	}

	outJSON, _ := json.Marshal(resultPayload)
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
		_ = r.deps.Store.UpdateWorkspace(ctx, ws)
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
	_ = r.deps.Pool.Hibernate(ctx, sbxID)
	if ws, err := r.deps.Store.GetWorkspace(ctx, sess.WorkspaceID); err == nil {
		ws.ActiveSandboxID = ""
		ws.Status = model.WorkspaceStatusHibernated
		ws.LastActiveAt = time.Now()
		_ = r.deps.Store.UpdateWorkspace(ctx, ws)
	}
}

func (r *Runner) appendStep(ctx context.Context, sess *model.Session, st *model.Step) error {
	if err := r.deps.Store.CreateStep(ctx, st); err != nil {
		return err
	}
	_ = r.deps.Store.UpdateSession(ctx, sess)
	r.deps.Events.Publish(Event{
		Type:      "step_recorded",
		SessionID: sess.ID,
		Payload:   st,
	})
	return nil
}

func (r *Runner) failSession(ctx context.Context, sess *model.Session, err error) (*model.Session, error) {
	sess.Status = model.SessionStatusFailed
	sess.ErrorMessage = err.Error()
	_ = r.deps.Store.UpdateSession(ctx, sess)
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
			// Restore compacted summary plus the preserved recent messages cleanly.
			rebuilt := make([]llm.Message, 0, 1+len(c.KeptMessages))
			rebuilt = append(rebuilt, llm.Message{Role: "user", Content: c.Summary})
			rebuilt = append(rebuilt, c.KeptMessages...)
			msgs = rebuilt
		}
	}
	return msgs
}
