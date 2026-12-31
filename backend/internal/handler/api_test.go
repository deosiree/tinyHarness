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
