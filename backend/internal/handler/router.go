package handler

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"tinyharness/internal/gateway"
	"tinyharness/internal/harness"
	"tinyharness/internal/model"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
	"tinyharness/web"
)

// EvalTrigger allows the HTTP control plane to launch an ablation benchmark run.
type EvalTrigger interface {
	RunAblationSuite(ctx context.Context) ([]model.EvalRun, error)
}

type SystemInfo struct {
	SandboxDriver string   `json:"sandbox_driver"`
	LLMMode       string   `json:"llm_mode"`
	AllowedHosts  []string `json:"allowed_hosts"`
	IdleTTLSec    int      `json:"idle_ttl_sec"`
}

type Dependencies struct {
	Store          store.Store
	Workspace      sandbox.WorkspaceManager
	Policy         gateway.PolicyEngine
	SandboxService *sandbox.Service
	EgressProxy    *gateway.EgressProxy
	Runner         *harness.Runner
	Pool           *sandbox.WarmPool
	Events         *harness.EventHub
	EvalTrigger    EvalTrigger
	SystemInfo     SystemInfo
	APIToken       string
	AllowedOrigin  string
}

func NewRouter(deps Dependencies) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(corsMiddleware(deps.AllowedOrigin))

	api := r.Group("/api")
	{
		api.GET("/health", func(c *gin.Context) {
			OK(c, gin.H{
				"status":  "ok",
				"service": "tinyHarness",
			})
		})

		protected := api.Group("")
		if deps.APIToken != "" {
			protected.Use(bearerAuthMiddleware(deps.APIToken))
		}

		// Living System Invariant 1 & 6: expose runtime config, egress metrics, and security status.
		protected.GET("/system/status", func(c *gin.Context) {
			driver := deps.SystemInfo.SandboxDriver
			if driver == "" {
				driver = "local"
			}
			llmMode := deps.SystemInfo.LLMMode
			if llmMode == "" {
				llmMode = "demo"
			}
			warning := ""
			if driver == "local" {
				warning = "LocalProvider has no OS container isolation; set TINYHARNESS_SANDBOX_DRIVER=docker for untrusted workloads."
			}
			var allowed, blocked, injected int64
			if deps.EgressProxy != nil {
				allowed, blocked, injected = deps.EgressProxy.Metrics()
			}
			var poolStats sandbox.PoolStats
			if deps.Pool != nil {
				poolStats = deps.Pool.Stats()
			}
			OK(c, gin.H{
				"sandbox_driver":   driver,
				"security_warning": warning,
				"llm_mode":         llmMode,
				"allowed_hosts":    deps.SystemInfo.AllowedHosts,
				"idle_ttl_sec":     deps.SystemInfo.IdleTTLSec,
				"auth_enabled":     deps.APIToken != "",
				"egress_metrics": gin.H{
					"allowed":  allowed,
					"blocked":  blocked,
					"injected": injected,
				},
				"pool_stats": poolStats,
			})
		})

		registerSandboxRoutes(protected, deps)

		// Sessions, Async Start, Cancel (Time Law), & Time-Travel Fork
		protected.GET("/sessions", func(c *gin.Context) {
			if deps.Store == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "store not configured")
				return
			}
			list, err := deps.Store.ListSessions(c.Request.Context())
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, list)
		})

		protected.POST("/sessions", func(c *gin.Context) {
			if deps.Runner == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "runner not configured")
				return
			}
			var req harness.StartSessionRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				Fail(c, http.StatusBadRequest, 400, err.Error())
				return
			}
			if strings.TrimSpace(req.Prompt) == "" {
				Fail(c, http.StatusBadRequest, 400, "prompt is required")
				return
			}
			var (
				sess *model.Session
				err  error
			)
			if c.Query("async") == "true" {
				sess, err = deps.Runner.StartSessionAsync(c.Request.Context(), req)
			} else {
				sess, err = deps.Runner.StartSession(c.Request.Context(), req)
			}
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, sess)
		})

		protected.POST("/sessions/:id/cancel", func(c *gin.Context) {
			if deps.Runner == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "runner not configured")
				return
			}
			sess, err := deps.Runner.CancelSession(c.Request.Context(), c.Param("id"))
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, sess)
		})

		protected.GET("/sessions/:id/steps", func(c *gin.Context) {
			if deps.Store == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "store not configured")
				return
			}
			steps, err := deps.Store.ListSteps(c.Request.Context(), c.Param("id"))
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, steps)
		})

		protected.POST("/sessions/:id/fork", func(c *gin.Context) {
			if deps.Runner == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "runner not configured")
				return
			}
			var req struct {
				StepID    string `json:"step_id"`
				NewPrompt string `json:"new_prompt"`
			}
			if err := c.ShouldBindJSON(&req); err != nil || req.StepID == "" {
				Fail(c, http.StatusBadRequest, 400, "step_id is required")
				return
			}
			forked, err := deps.Runner.ForkSession(c.Request.Context(), c.Param("id"), req.StepID, req.NewPrompt)
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, forked)
		})

		// SSE real-time execution stream
		protected.GET("/sessions/:id/events", func(c *gin.Context) {
			if deps.Events == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "event hub not configured")
				return
			}
			ch, replay, cancel := deps.Events.Subscribe(c.Param("id"))
			defer cancel()

			c.Header("Content-Type", "text/event-stream")
			c.Header("Cache-Control", "no-cache")
			c.Header("Connection", "keep-alive")

			idx := 0
			c.Stream(func(w io.Writer) bool {
				if idx < len(replay) {
					ev := replay[idx]
					idx++
					b, _ := json.Marshal(ev)
					c.SSEvent(ev.Type, string(b))
					return true
				}
				select {
				case ev := <-ch:
					b, _ := json.Marshal(ev)
					c.SSEvent(ev.Type, string(b))
					return true
				case <-c.Request.Context().Done():
					return false
				}
			})
		})

		// Human-in-the-loop Approvals (with closed-loop remember_rule option)
		protected.GET("/approvals/pending", func(c *gin.Context) {
			if deps.Store == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "store not configured")
				return
			}
			list, err := deps.Store.ListPendingApprovals(c.Request.Context())
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, list)
		})

		protected.POST("/approvals/:id/resolve", func(c *gin.Context) {
			if deps.Runner == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "runner not configured")
				return
			}
			var req struct {
				Approve      bool   `json:"approve"`
				Comment      string `json:"comment"`
				RememberRule bool   `json:"remember_rule"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				Fail(c, http.StatusBadRequest, 400, err.Error())
				return
			}
			sess, err := deps.Runner.ResolveApprovalWithOptions(c.Request.Context(), c.Param("id"), req.Approve, req.Comment, req.RememberRule)
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, sess)
		})

		// Sandbox Pool Telemetry
		protected.GET("/pool/stats", func(c *gin.Context) {
			if deps.Pool == nil {
				OK(c, sandbox.PoolStats{})
				return
			}
			OK(c, deps.Pool.Stats())
		})

		// Eval / Ablation Runs
		protected.GET("/evals", func(c *gin.Context) {
			if deps.Store == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "store not configured")
				return
			}
			runs, err := deps.Store.ListEvalRuns(c.Request.Context())
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, runs)
		})

		protected.POST("/evals/run", func(c *gin.Context) {
			if deps.EvalTrigger == nil {
				Fail(c, http.StatusServiceUnavailable, 503, "eval runner not configured")
				return
			}
			runs, err := deps.EvalTrigger.RunAblationSuite(c.Request.Context())
			if err != nil {
				Fail(c, http.StatusInternalServerError, 500, err.Error())
				return
			}
			OK(c, runs)
		})
	}

	// Serve embedded frontend SPA for non-/api routes when built.
	distFS, err := fs.Sub(web.DistFS, "dist")
	if err == nil {
		fileServer := http.FileServer(http.FS(distFS))
		r.NoRoute(func(c *gin.Context) {
			if strings.HasPrefix(c.Request.URL.Path, "/api") {
				Fail(c, http.StatusNotFound, 404, "route not found")
				return
			}
			if _, statErr := fs.Stat(distFS, "index.html"); statErr != nil {
				Fail(c, http.StatusNotFound, 404, "route not found")
				return
			}
			reqPath := strings.TrimPrefix(c.Request.URL.Path, "/")
			if reqPath == "" {
				reqPath = "index.html"
			}
			if _, statErr := fs.Stat(distFS, reqPath); statErr != nil {
				c.Request.URL.Path = "/"
			}
			fileServer.ServeHTTP(c.Writer, c.Request)
		})
	} else {
		r.NoRoute(func(c *gin.Context) {
			Fail(c, http.StatusNotFound, 404, "route not found")
		})
	}

	return r
}

func bearerAuthMiddleware(expectedToken string) gin.HandlerFunc {
	expected := []byte(expectedToken)
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		if auth == token || subtle.ConstantTimeCompare([]byte(token), expected) != 1 {
			Fail(c, http.StatusUnauthorized, 401, "missing or invalid bearer token")
			c.Abort()
			return
		}
		c.Next()
	}
}

func corsMiddleware(allowedOrigin string) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if allowedOrigin != "" {
			c.Header("Access-Control-Allow-Origin", allowedOrigin)
		} else if strings.HasPrefix(origin, "http://localhost:") || strings.HasPrefix(origin, "http://127.0.0.1:") {
			c.Header("Access-Control-Allow-Origin", origin)
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
