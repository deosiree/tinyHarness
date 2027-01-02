package handler

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tinyharness/internal/gateway"
	"tinyharness/internal/model"
	"tinyharness/internal/sandbox"
)

func registerSandboxRoutes(api *gin.RouterGroup, deps Dependencies) {
	sbx := api.Group("/sandboxes")

	sbx.POST("/acquire", func(c *gin.Context) {
		if deps.Workspace == nil || deps.Pool == nil {
			Fail(c, http.StatusServiceUnavailable, 503, "sandbox control plane not configured")
			return
		}
		var req struct {
			WorkspaceID  string            `json:"workspace_id"`
			Name         string            `json:"name"`
			InitialFiles map[string]string `json:"initial_files"`
			TimeoutMs    int               `json:"timeout_ms"`
		}
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, os.ErrInvalid) && err.Error() != "EOF" {
			Fail(c, http.StatusBadRequest, 400, err.Error())
			return
		}

		wsID := strings.TrimSpace(req.WorkspaceID)
		var paths *sandbox.WorkspacePaths
		var baselineSnap string
		var err error

		if wsID != "" {
			paths, err = deps.Workspace.Paths(wsID)
			if err != nil {
				Fail(c, http.StatusBadRequest, 400, err.Error())
				return
			}
			// Initialize if the workspace directory does not exist yet.
			if _, statErr := os.Stat(paths.WorkDir); os.IsNotExist(statErr) {
				paths, err = deps.Workspace.Init(c.Request.Context(), wsID, req.InitialFiles)
				if err != nil {
					Fail(c, http.StatusInternalServerError, 500, err.Error())
					return
				}
				baselineSnap = paths.BaselineID
			} else if snap, snapErr := deps.Workspace.Snapshot(c.Request.Context(), wsID, "reattach"); snapErr == nil {
				baselineSnap = snap.SnapshotID
			}
		} else {
			wsID = "ws-" + uuid.NewString()[:8]
			paths, err = deps.Workspace.Init(c.Request.Context(), wsID, req.InitialFiles)
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			baselineSnap = paths.BaselineID
		}

		timeout := 20 * time.Second
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		inst, meta, err := deps.Pool.Acquire(c.Request.Context(), wsID, paths.WorkDir, sandbox.SandboxSpec{
			Timeout: timeout,
		})
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}

		if deps.Store != nil {
			now := time.Now()
			ws, getErr := deps.Store.GetWorkspace(c.Request.Context(), wsID)
			if getErr != nil {
				name := req.Name
				if name == "" {
					name = wsID
				}
				_ = deps.Store.CreateWorkspace(c.Request.Context(), &model.Workspace{
					ID:              wsID,
					Name:            name,
					HostPath:        paths.WorkDir,
					SnapshotDir:     paths.SnapshotDir,
					ActiveSandboxID: inst.ID,
					Status:          model.WorkspaceStatusActive,
					LastActiveAt:    now,
				})
			} else {
				ws.ActiveSandboxID = inst.ID
				ws.Status = model.WorkspaceStatusActive
				ws.LastActiveAt = now
				_ = deps.Store.UpdateWorkspace(c.Request.Context(), ws)
			}
		}

		OK(c, gin.H{
			"sandbox_id":           inst.ID,
			"workspace_id":         wsID,
			"from_warm_pool":       meta.FromWarmPool,
			"acquire_ms":           float64(meta.AcquireDuration.Microseconds()) / 1000.0,
			"baseline_snapshot_id": baselineSnap,
		})
	})

	sbx.POST("/:id/exec", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		var req struct {
			Cmd       string `json:"cmd"`
			Cwd       string `json:"cwd"`
			TimeoutMs int    `json:"timeout_ms"`
			Approved  bool   `json:"approved"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Cmd) == "" {
			Fail(c, http.StatusBadRequest, 400, "cmd is required")
			return
		}

		policyDecision := gateway.DecisionAllow
		if deps.Policy != nil {
			decision, reason := deps.Policy.Evaluate(c.Request.Context(), gateway.ToolCall{
				ToolName: "run_shell",
				Args:     map[string]any{"cmd": req.Cmd},
			})
			switch decision {
			case gateway.DecisionDeny:
				c.JSON(http.StatusForbidden, Response{
					Code:    403,
					Message: reason,
					Data: gin.H{
						"policy_decision": decision,
						"policy_reason":   reason,
					},
				})
				return
			case gateway.DecisionRequireApproval:
				if !req.Approved {
					c.JSON(http.StatusForbidden, Response{
						Code:    403,
						Message: reason,
						Data: gin.H{
							"policy_decision": decision,
							"policy_reason":   reason,
						},
					})
					return
				}
				policyDecision = gateway.Decision("approved")
			default:
				policyDecision = decision
			}
		}

		resolvedWorkDir := inst.WorkDir
		if strings.TrimSpace(req.Cwd) != "" {
			var err error
			resolvedWorkDir, err = sandbox.ResolveWorkspaceSubdir(inst.WorkDir, req.Cwd)
			if err != nil {
				Fail(c, http.StatusForbidden, 403, err.Error())
				return
			}
		}

		timeout := 20 * time.Second
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		res, execErr := deps.Pool.Exec(c.Request.Context(), inst.ID, sandbox.ExecCommand{
			Command: req.Cmd,
			WorkDir: resolvedWorkDir,
			Timeout: timeout,
		})

		var snapID, diffText string
		if snap, snapErr := deps.Workspace.Snapshot(c.Request.Context(), inst.WorkspaceID, "remote-exec"); snapErr == nil && snap != nil {
			snapID = snap.SnapshotID
			diffText = snap.Diff
		}

		payload := gin.H{
			"stdout":          "",
			"stderr":          "",
			"exit_code":       0,
			"duration_ms":     int64(0),
			"snapshot_id":     snapID,
			"diff":            diffText,
			"policy_decision": policyDecision,
		}
		if res != nil {
			payload["stdout"] = res.Stdout
			payload["stderr"] = res.Stderr
			payload["exit_code"] = res.ExitCode
			payload["duration_ms"] = res.DurationMs
		}
		if execErr != nil && (res == nil || res.ExitCode == -1) {
			payload["error"] = execErr.Error()
		}
		OK(c, payload)
	})

	sbx.GET("/:id/files", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		relPath := c.Query("path")
		if relPath == "" {
			Fail(c, http.StatusBadRequest, 400, "path query parameter is required")
			return
		}
		content, err := deps.Workspace.ReadFile(c.Request.Context(), inst.WorkspaceID, relPath)
		if err != nil {
			if errors.Is(err, sandbox.ErrPathTraversal) {
				Fail(c, http.StatusForbidden, 403, err.Error())
				return
			}
			Fail(c, http.StatusNotFound, 404, err.Error())
			return
		}
		OK(c, gin.H{"path": relPath, "content": content})
	})

	sbx.PUT("/:id/files", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		var req struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.Path == "" {
			Fail(c, http.StatusBadRequest, 400, "path is required")
			return
		}
		if err := deps.Workspace.WriteFile(c.Request.Context(), inst.WorkspaceID, req.Path, req.Content); err != nil {
			if errors.Is(err, sandbox.ErrPathTraversal) {
				Fail(c, http.StatusForbidden, 403, err.Error())
				return
			}
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		snap, err := deps.Workspace.Snapshot(c.Request.Context(), inst.WorkspaceID, "write-"+req.Path)
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		OK(c, gin.H{
			"path":        req.Path,
			"snapshot_id": snap.SnapshotID,
			"diff":        snap.Diff,
			"changed":     snap.Changed,
		})
	})

	sbx.GET("/:id/list", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		files, err := deps.Workspace.ListFiles(c.Request.Context(), inst.WorkspaceID)
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		OK(c, gin.H{"files": files})
	})

	sbx.POST("/:id/snapshot", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		var req struct {
			Label string `json:"label"`
		}
		_ = c.ShouldBindJSON(&req)
		snap, err := deps.Workspace.Snapshot(c.Request.Context(), inst.WorkspaceID, req.Label)
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		OK(c, gin.H{
			"snapshot_id": snap.SnapshotID,
			"diff":        snap.Diff,
			"changed":     snap.Changed,
		})
	})

	sbx.POST("/:id/fork", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		var req struct {
			SnapshotID     string `json:"snapshot_id"`
			NewWorkspaceID string `json:"new_workspace_id"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.SnapshotID == "" {
			Fail(c, http.StatusBadRequest, 400, "snapshot_id is required")
			return
		}
		dstWSID := strings.TrimSpace(req.NewWorkspaceID)
		if dstWSID == "" {
			dstWSID = "ws-" + uuid.NewString()[:8]
		}
		forkPaths, err := deps.Workspace.Fork(c.Request.Context(), inst.WorkspaceID, req.SnapshotID, dstWSID)
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		forkInst, meta, err := deps.Pool.Acquire(c.Request.Context(), dstWSID, forkPaths.WorkDir, sandbox.SandboxSpec{
			Timeout: 20 * time.Second,
		})
		if err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		if deps.Store != nil {
			now := time.Now()
			_ = deps.Store.CreateWorkspace(c.Request.Context(), &model.Workspace{
				ID:              dstWSID,
				Name:            dstWSID + " (fork)",
				HostPath:        forkPaths.WorkDir,
				SnapshotDir:     forkPaths.SnapshotDir,
				ActiveSandboxID: forkInst.ID,
				Status:          model.WorkspaceStatusActive,
				LastActiveAt:    now,
			})
		}
		OK(c, gin.H{
			"sandbox_id":           forkInst.ID,
			"workspace_id":         dstWSID,
			"from_warm_pool":       meta.FromWarmPool,
			"baseline_snapshot_id": forkPaths.BaselineID,
		})
	})

	sbx.POST("/:id/hibernate", func(c *gin.Context) {
		inst, ok := requireActiveSandbox(c, deps)
		if !ok {
			return
		}
		if err := deps.Pool.Hibernate(c.Request.Context(), inst.ID); err != nil {
			Fail(c, http.StatusInternalServerError, 500, err.Error())
			return
		}
		if deps.Store != nil {
			if ws, err := deps.Store.GetWorkspace(c.Request.Context(), inst.WorkspaceID); err == nil {
				ws.ActiveSandboxID = ""
				ws.Status = model.WorkspaceStatusHibernated
				ws.LastActiveAt = time.Now()
				_ = deps.Store.UpdateWorkspace(c.Request.Context(), ws)
			}
		}
		OK(c, gin.H{
			"sandbox_id":   inst.ID,
			"workspace_id": inst.WorkspaceID,
			"status":       "hibernated",
		})
	})
}

func requireActiveSandbox(c *gin.Context, deps Dependencies) (*sandbox.SandboxInstance, bool) {
	if deps.Workspace == nil || deps.Pool == nil {
		Fail(c, http.StatusServiceUnavailable, 503, "sandbox control plane not configured")
		return nil, false
	}
	inst, ok := deps.Pool.GetActive(c.Param("id"))
	if !ok {
		Fail(c, http.StatusNotFound, 404, "active sandbox not found")
		return nil, false
	}
	return inst, true
}
