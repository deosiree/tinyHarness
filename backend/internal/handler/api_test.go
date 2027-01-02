package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"tinyharness/internal/gateway"
	"tinyharness/internal/handler"
	"tinyharness/internal/harness"
	"tinyharness/internal/llm"
	"tinyharness/internal/model"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
)

func TestControlPlaneAPI_SessionLifecycleAndForkEndpoint(t *testing.T) {
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer st.Close()

	wm, err := sandbox.NewGitWorkspaceManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	pool := sandbox.NewWarmPool(sandbox.NewLocalProvider(sandbox.LocalProviderConfig{}), sandbox.WarmPoolConfig{TargetWarm: 1})
	_ = pool.Warmup(context.Background())
	defer pool.Close(context.Background())

	events := harness.NewEventHub()
	scripted := llm.NewScriptedProvider([]llm.Response{
		{
			ToolCalls: []llm.ToolCall{
				{ID: "t1", Name: "write_file", Args: map[string]any{"path": "hello.txt", "content": "v1\n"}},
			},
		},
		{FinalText: "Created hello.txt"},
	})
	runner := harness.NewRunner(harness.Dependencies{
		Store:     st,
		Workspace: wm,
		Pool:      pool,
		Policy:    gateway.NewDefaultPolicyEngine(),
		LLM:       scripted,
		Events:    events,
	})

	router := handler.NewRouter(handler.Dependencies{
		Store:  st,
		Runner: runner,
		Pool:   pool,
		Events: events,
	})

	// POST /api/sessions -> runs session synchronously (or returns completed session in test mode)
	body, _ := json.Marshal(map[string]any{
		"title":         "API demo session",
		"prompt":        "Create hello.txt",
		"model":         "scripted-mock",
		"initial_files": map[string]string{"hello.txt": "v0\n"},
	})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/sessions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/sessions status=%d body=%s", w.Code, w.Body.String())
	}

	var createResp struct {
		Code int           `json:"code"`
		Data model.Session `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &createResp); err != nil || createResp.Code != 0 || createResp.Data.ID == "" {
		t.Fatalf("unexpected create session response: %s", w.Body.String())
	}

	// GET /api/sessions/:id/steps -> returns recorded steps with snapshot
	wSteps := httptest.NewRecorder()
	router.ServeHTTP(wSteps, httptest.NewRequest(http.MethodGet, "/api/sessions/"+createResp.Data.ID+"/steps", nil))
	if wSteps.Code != http.StatusOK {
		t.Fatalf("GET steps status=%d body=%s", wSteps.Code, wSteps.Body.String())
	}
	var stepsResp struct {
		Code int          `json:"code"`
		Data []model.Step `json:"data"`
	}
	if err := json.Unmarshal(wSteps.Body.Bytes(), &stepsResp); err != nil || len(stepsResp.Data) < 2 {
		t.Fatalf("expected >=2 steps, got %s", wSteps.Body.String())
	}

	// GET /api/pool/stats -> returns warm pool stats
	wStats := httptest.NewRecorder()
	router.ServeHTTP(wStats, httptest.NewRequest(http.MethodGet, "/api/pool/stats", nil))
	if wStats.Code != http.StatusOK {
		t.Fatalf("GET /api/pool/stats failed: %d %s", wStats.Code, wStats.Body.String())
	}
}

func TestControlPlaneAPI_SystemStatusAndBearerAuth(t *testing.T) {
	proxy := gateway.NewEgressProxy(gateway.EgressProxyConfig{
		AllowedHosts: []string{"api.github.com"},
	})
	router := handler.NewRouter(handler.Dependencies{
		EgressProxy: proxy,
		APIToken:    "secret-control-token",
		SystemInfo: handler.SystemInfo{
			SandboxDriver: "local",
			LLMMode:       "demo",
			AllowedHosts:  []string{"api.github.com"},
			IdleTTLSec:    600,
		},
	})

	// 1. /api/health stays accessible without auth.
	wHealth := httptest.NewRecorder()
	router.ServeHTTP(wHealth, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if wHealth.Code != http.StatusOK {
		t.Fatalf("health should be 200 without auth, got %d", wHealth.Code)
	}

	// 2. /api/system/status without Bearer token -> 401.
	wUnauth := httptest.NewRecorder()
	router.ServeHTTP(wUnauth, httptest.NewRequest(http.MethodGet, "/api/system/status", nil))
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", wUnauth.Code)
	}

	// 3. /api/system/status with Bearer token -> 200 + local driver security warning + egress metrics.
	wAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/system/status", nil)
	reqAuth.Header.Set("Authorization", "Bearer secret-control-token")
	router.ServeHTTP(wAuth, reqAuth)
	if wAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d body=%s", wAuth.Code, wAuth.Body.String())
	}
	var statusResp struct {
		Code int `json:"code"`
		Data struct {
			SandboxDriver   string `json:"sandbox_driver"`
			SecurityWarning string `json:"security_warning"`
			IdleTTLSec      int    `json:"idle_ttl_sec"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wAuth.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusResp.Data.SandboxDriver != "local" || statusResp.Data.SecurityWarning == "" || statusResp.Data.IdleTTLSec != 600 {
		t.Fatalf("unexpected system status payload: %+v", statusResp.Data)
	}
}
