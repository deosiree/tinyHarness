package handler

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"tinyharness/internal/sandbox"
)

func registerSandboxRoutes(api *gin.RouterGroup, deps Dependencies) {
	var svc *sandbox.Service
	if deps.SandboxService != nil {
		svc = deps.SandboxService
	} else if deps.Workspace != nil && deps.Pool != nil {
		svc = sandbox.NewService(deps.Store, deps.Workspace, deps.Pool, deps.Policy)
	}

	requireSvc := func(c *gin.Context) bool {
		if svc == nil {
			Fail(c, http.StatusServiceUnavailable, 503, "sandbox control plane not configured")
			return false
		}
		return true
	}

	sbx := api.Group("/sandboxes")

	sbx.POST("/acquire", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		var req sandbox.AcquireRequest
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, os.ErrInvalid) && err.Error() != "EOF" {
			Fail(c, http.StatusBadRequest, 400, err.Error())
			return
		}
		resp, err := svc.Acquire(c.Request.Context(), req)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, resp)
	})

	sbx.POST("/:id/exec", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		var req sandbox.ExecRequest
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Cmd) == "" {
			Fail(c, http.StatusBadRequest, 400, "cmd is required")
			return
		}
		resp, err := svc.Exec(c.Request.Context(), c.Param("id"), req)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, resp)
	})

	sbx.GET("/:id/files", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		relPath := c.Query("path")
		if relPath == "" {
			Fail(c, http.StatusBadRequest, 400, "path query parameter is required")
			return
		}
		content, err := svc.ReadFile(c.Request.Context(), c.Param("id"), relPath)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, gin.H{"path": relPath, "content": content})
	})

	sbx.PUT("/:id/files", func(c *gin.Context) {
		if !requireSvc(c) {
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
		resp, err := svc.WriteFile(c.Request.Context(), c.Param("id"), req.Path, req.Content)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, resp)
	})

	sbx.GET("/:id/list", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		files, err := svc.ListFiles(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, gin.H{"files": files})
	})

	sbx.POST("/:id/grep", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		var req sandbox.GrepRequest
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Pattern) == "" {
			Fail(c, http.StatusBadRequest, 400, "pattern is required")
			return
		}
		resp, err := svc.Grep(c.Request.Context(), c.Param("id"), req)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, resp)
	})

	sbx.POST("/:id/snapshot", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		var req struct {
			Label string `json:"label"`
		}
		_ = c.ShouldBindJSON(&req)
		snap, err := svc.Snapshot(c.Request.Context(), c.Param("id"), req.Label)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, gin.H{
			"snapshot_id": snap.SnapshotID,
			"diff":        snap.Diff,
			"changed":     snap.Changed,
		})
	})

	sbx.POST("/:id/fork", func(c *gin.Context) {
		if !requireSvc(c) {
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
		resp, err := svc.Fork(c.Request.Context(), c.Param("id"), req.SnapshotID, req.NewWorkspaceID)
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, resp)
	})

	sbx.POST("/:id/hibernate", func(c *gin.Context) {
		if !requireSvc(c) {
			return
		}
		wsID, err := svc.Hibernate(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeSandboxError(c, err)
			return
		}
		OK(c, gin.H{
			"sandbox_id":   c.Param("id"),
			"workspace_id": wsID,
			"status":       "hibernated",
		})
	})
}

func writeSandboxError(c *gin.Context, err error) {
	var policyErr *sandbox.PolicyBlockedError
	if errors.As(err, &policyErr) {
		c.JSON(http.StatusForbidden, Response{
			Code:    403,
			Message: policyErr.Reason,
			Data: gin.H{
				"policy_decision": policyErr.Decision,
				"policy_reason":   policyErr.Reason,
			},
		})
		return
	}
	switch {
	case errors.Is(err, sandbox.ErrSandboxNotFound), os.IsNotExist(err):
		Fail(c, http.StatusNotFound, 404, err.Error())
	case errors.Is(err, sandbox.ErrPathTraversal):
		Fail(c, http.StatusForbidden, 403, err.Error())
	case errors.Is(err, sandbox.ErrInvalidWorkspaceID):
		Fail(c, http.StatusBadRequest, 400, err.Error())
	default:
		Fail(c, http.StatusInternalServerError, 500, err.Error())
	}
}
