package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"tinyharness/internal/gateway"
	"tinyharness/internal/model"
	"tinyharness/internal/store"
)

var ErrSandboxNotFound = errors.New("active sandbox not found")

type PolicyBlockedError struct {
	Decision gateway.Decision
	Reason   string
}

func (e *PolicyBlockedError) Error() string {
	return e.Reason
}

type AcquireRequest struct {
	WorkspaceID  string            `json:"workspace_id"`
	Name         string            `json:"name"`
	InitialFiles map[string]string `json:"initial_files"`
	TimeoutMs    int               `json:"timeout_ms"`
}

type AcquireResponse struct {
	SandboxID          string  `json:"sandbox_id"`
	WorkspaceID        string  `json:"workspace_id"`
	FromWarmPool       bool    `json:"from_warm_pool"`
	AcquireMs          float64 `json:"acquire_ms"`
	BaselineSnapshotID string  `json:"baseline_snapshot_id"`
}

type ExecRequest struct {
	Cmd       string `json:"cmd"`
	Cwd       string `json:"cwd"`
	TimeoutMs int    `json:"timeout_ms"`
	Approved  bool   `json:"approved"`
}

type ExecResponse struct {
	Stdout         string           `json:"stdout"`
	Stderr         string           `json:"stderr"`
	ExitCode       int              `json:"exit_code"`
	DurationMs     int64            `json:"duration_ms"`
	SnapshotID     string           `json:"snapshot_id"`
	Diff           string           `json:"diff"`
	PolicyDecision gateway.Decision `json:"policy_decision"`
	Error          string           `json:"error,omitempty"`
}

type WriteFileResponse struct {
	Path       string `json:"path"`
	SnapshotID string `json:"snapshot_id"`
	Diff       string `json:"diff"`
	Changed    bool   `json:"changed"`
}

type GrepRequest struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Include    string `json:"include"`
	IgnoreCase bool   `json:"ignore_case"`
	MaxResults int    `json:"max_results"`
}

type GrepResponse struct {
	Matches       []string `json:"matches"`
	FilesSearched int      `json:"files_searched"`
	Truncated     bool     `json:"truncated"`
}

// Service encapsulates all storage-compute separated sandbox control plane operations
// so HTTP handlers, CLI, and future gRPC/MCP adapters share one cohesive domain layer.
type Service struct {
	store     store.Store
	workspace WorkspaceManager
	pool      *WarmPool
	policy    gateway.PolicyEngine
}

func NewService(st store.Store, wm WorkspaceManager, pool *WarmPool, policy gateway.PolicyEngine) *Service {
	return &Service{
		store:     st,
		workspace: wm,
		pool:      pool,
		policy:    policy,
	}
}

func (s *Service) Acquire(ctx context.Context, req AcquireRequest) (*AcquireResponse, error) {
	wsID := strings.TrimSpace(req.WorkspaceID)
	var paths *WorkspacePaths
	var baselineSnap string
	var err error

	if wsID != "" {
		paths, err = s.workspace.Paths(wsID)
		if err != nil {
			return nil, err
		}
		if _, statErr := os.Stat(paths.WorkDir); os.IsNotExist(statErr) {
			paths, err = s.workspace.Init(ctx, wsID, req.InitialFiles)
			if err != nil {
				return nil, err
			}
			baselineSnap = paths.BaselineID
		} else if snap, snapErr := s.workspace.Snapshot(ctx, wsID, "reattach"); snapErr == nil {
			baselineSnap = snap.SnapshotID
		}
	} else {
		wsID = "ws-" + uuid.NewString()[:8]
		paths, err = s.workspace.Init(ctx, wsID, req.InitialFiles)
		if err != nil {
			return nil, err
		}
		baselineSnap = paths.BaselineID
	}

	timeout := 20 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	inst, meta, err := s.pool.Acquire(ctx, wsID, paths.WorkDir, SandboxSpec{Timeout: timeout})
	if err != nil {
		return nil, err
	}

	if s.store != nil {
		now := time.Now()
		ws, getErr := s.store.GetWorkspace(ctx, wsID)
		if getErr != nil {
			name := req.Name
			if name == "" {
				name = wsID
			}
			if err := s.store.CreateWorkspace(ctx, &model.Workspace{
				ID:              wsID,
				Name:            name,
				HostPath:        paths.WorkDir,
				SnapshotDir:     paths.SnapshotDir,
				ActiveSandboxID: inst.ID,
				Status:          model.WorkspaceStatusActive,
				LastActiveAt:    now,
			}); err != nil {
				log.Printf("sandbox.Service.Acquire: persist workspace %s failed: %v", wsID, err)
			}
		} else {
			ws.ActiveSandboxID = inst.ID
			ws.Status = model.WorkspaceStatusActive
			ws.LastActiveAt = now
			if err := s.store.UpdateWorkspace(ctx, ws); err != nil {
				log.Printf("sandbox.Service.Acquire: update workspace %s failed: %v", wsID, err)
			}
		}
	}

	return &AcquireResponse{
		SandboxID:          inst.ID,
		WorkspaceID:        wsID,
		FromWarmPool:       meta.FromWarmPool,
		AcquireMs:          float64(meta.AcquireDuration.Microseconds()) / 1000.0,
		BaselineSnapshotID: baselineSnap,
	}, nil
}

func (s *Service) Exec(ctx context.Context, sandboxID string, req ExecRequest) (*ExecResponse, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}

	policyDecision := gateway.DecisionAllow
	if s.policy != nil {
		decision, reason := s.policy.Evaluate(ctx, gateway.ToolCall{
			ToolName: "run_shell",
			Args:     map[string]any{"cmd": req.Cmd},
		})
		switch decision {
		case gateway.DecisionDeny:
			return nil, &PolicyBlockedError{Decision: decision, Reason: reason}
		case gateway.DecisionRequireApproval:
			if !req.Approved {
				return nil, &PolicyBlockedError{Decision: decision, Reason: reason}
			}
			policyDecision = gateway.Decision("approved")
		default:
			policyDecision = decision
		}
	}

	resolvedWorkDir := inst.WorkDir
	if strings.TrimSpace(req.Cwd) != "" {
		var err error
		resolvedWorkDir, err = ResolveWorkspaceSubdir(inst.WorkDir, req.Cwd)
		if err != nil {
			return nil, err
		}
	}

	timeout := 20 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	res, execErr := s.pool.Exec(ctx, inst.ID, ExecCommand{
		Command: req.Cmd,
		WorkDir: resolvedWorkDir,
		Timeout: timeout,
	})

	var snapID, diffText string
	if snap, snapErr := s.workspace.Snapshot(ctx, inst.WorkspaceID, "remote-exec"); snapErr == nil && snap != nil {
		snapID = snap.SnapshotID
		diffText = snap.Diff
	}

	out := &ExecResponse{
		SnapshotID:     snapID,
		Diff:           diffText,
		PolicyDecision: policyDecision,
	}
	if res != nil {
		out.Stdout = res.Stdout
		out.Stderr = res.Stderr
		out.ExitCode = res.ExitCode
		out.DurationMs = res.DurationMs
	}
	if execErr != nil && (res == nil || res.ExitCode == -1) {
		out.Error = execErr.Error()
	}
	return out, nil
}

func (s *Service) ReadFile(ctx context.Context, sandboxID, relPath string) (string, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return "", ErrSandboxNotFound
	}
	return s.workspace.ReadFile(ctx, inst.WorkspaceID, relPath)
}

func (s *Service) WriteFile(ctx context.Context, sandboxID, relPath, content string) (*WriteFileResponse, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}
	if err := s.workspace.WriteFile(ctx, inst.WorkspaceID, relPath, content); err != nil {
		return nil, err
	}
	snap, err := s.workspace.Snapshot(ctx, inst.WorkspaceID, "write-"+relPath)
	if err != nil {
		return nil, err
	}
	return &WriteFileResponse{
		Path:       relPath,
		SnapshotID: snap.SnapshotID,
		Diff:       snap.Diff,
		Changed:    snap.Changed,
	}, nil
}

func (s *Service) ListFiles(ctx context.Context, sandboxID string) ([]string, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}
	return s.workspace.ListFiles(ctx, inst.WorkspaceID)
}

func (s *Service) Grep(ctx context.Context, sandboxID string, req GrepRequest) (*GrepResponse, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}
	if strings.TrimSpace(req.Pattern) == "" {
		return nil, fmt.Errorf("pattern is required")
	}
	expr := req.Pattern
	if req.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = 100
	}

	files, err := s.workspace.ListFiles(ctx, inst.WorkspaceID)
	if err != nil {
		return nil, err
	}

	prefix := strings.Trim(strings.TrimSpace(req.Path), "/")
	if prefix == "." {
		prefix = ""
	}

	matches := make([]string, 0)
	filesSearched := 0
	truncated := false

	for _, f := range files {
		if len(matches) >= maxResults {
			truncated = true
			break
		}
		if prefix != "" && f != prefix && !strings.HasPrefix(f, prefix+"/") {
			continue
		}
		if req.Include != "" {
			matchedFull, _ := filepath.Match(req.Include, f)
			matchedBase, _ := filepath.Match(req.Include, filepath.Base(f))
			if !matchedFull && !matchedBase {
				continue
			}
		}
		content, readErr := s.workspace.ReadFile(ctx, inst.WorkspaceID, f)
		if readErr != nil || len(content) > 512*1024 || strings.ContainsRune(content, 0) {
			continue
		}
		filesSearched++
		lines := strings.Split(content, "\n")
		for idx, line := range lines {
			if re.MatchString(line) {
				matches = append(matches, fmt.Sprintf("%s:%d: %s", f, idx+1, line))
				if len(matches) >= maxResults {
					truncated = true
					break
				}
			}
		}
	}

	return &GrepResponse{
		Matches:       matches,
		FilesSearched: filesSearched,
		Truncated:     truncated,
	}, nil
}

func (s *Service) Snapshot(ctx context.Context, sandboxID, label string) (*SnapshotResult, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}
	return s.workspace.Snapshot(ctx, inst.WorkspaceID, label)
}

func (s *Service) Fork(ctx context.Context, sandboxID, snapshotID, newWorkspaceID string) (*AcquireResponse, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return nil, ErrSandboxNotFound
	}
	dstWSID := strings.TrimSpace(newWorkspaceID)
	if dstWSID == "" {
		dstWSID = "ws-" + uuid.NewString()[:8]
	}
	forkPaths, err := s.workspace.Fork(ctx, inst.WorkspaceID, snapshotID, dstWSID)
	if err != nil {
		return nil, err
	}
	forkInst, meta, err := s.pool.Acquire(ctx, dstWSID, forkPaths.WorkDir, SandboxSpec{Timeout: 20 * time.Second})
	if err != nil {
		return nil, err
	}
	if s.store != nil {
		now := time.Now()
		if err := s.store.CreateWorkspace(ctx, &model.Workspace{
			ID:              dstWSID,
			Name:            dstWSID + " (fork)",
			HostPath:        forkPaths.WorkDir,
			SnapshotDir:     forkPaths.SnapshotDir,
			ActiveSandboxID: forkInst.ID,
			Status:          model.WorkspaceStatusActive,
			LastActiveAt:    now,
		}); err != nil {
			log.Printf("sandbox.Service.Fork: persist workspace %s failed: %v", dstWSID, err)
		}
	}
	return &AcquireResponse{
		SandboxID:          forkInst.ID,
		WorkspaceID:        dstWSID,
		FromWarmPool:       meta.FromWarmPool,
		AcquireMs:          float64(meta.AcquireDuration.Microseconds()) / 1000.0,
		BaselineSnapshotID: forkPaths.BaselineID,
	}, nil
}

func (s *Service) Hibernate(ctx context.Context, sandboxID string) (string, error) {
	inst, ok := s.pool.GetActive(sandboxID)
	if !ok {
		return "", ErrSandboxNotFound
	}
	if err := s.pool.Hibernate(ctx, inst.ID); err != nil {
		return "", err
	}
	if s.store != nil {
		if ws, err := s.store.GetWorkspace(ctx, inst.WorkspaceID); err == nil {
			ws.ActiveSandboxID = ""
			ws.Status = model.WorkspaceStatusHibernated
			ws.LastActiveAt = time.Now()
			if err := s.store.UpdateWorkspace(ctx, ws); err != nil {
				log.Printf("sandbox.Service.Hibernate: update workspace %s failed: %v", inst.WorkspaceID, err)
			}
		}
	}
	return inst.WorkspaceID, nil
}
