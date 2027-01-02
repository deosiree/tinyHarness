package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tinyharness/internal/gateway"
	"tinyharness/internal/handler"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
)

func TestSandboxControlPlaneAPI_AcquireExecFilesForkAndHibernate(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer st.Close()

	wm, err := sandbox.NewGitWorkspaceManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	pool := sandbox.NewWarmPool(sandbox.NewLocalProvider(sandbox.LocalProviderConfig{}), sandbox.WarmPoolConfig{TargetWarm: 2})
	_ = pool.Warmup(ctx)
	defer pool.Close(ctx)

	router := handler.NewRouter(handler.Dependencies{
		Store:     st,
		Workspace: wm,
		Pool:      pool,
		Policy:    gateway.NewDefaultPolicyEngine(),
	})

	postJSON := func(path string, payload any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Acquire sandbox with initial files (hits WarmPool).
	wAcq := postJSON("/api/sandboxes/acquire", map[string]any{
		"initial_files": map[string]string{
			"math.txt": "val=1\n",
		},
	})
	if wAcq.Code != http.StatusOK {
		t.Fatalf("acquire status=%d body=%s", wAcq.Code, wAcq.Body.String())
	}
	var acqResp struct {
		Code int `json:"code"`
		Data struct {
			SandboxID          string `json:"sandbox_id"`
			WorkspaceID        string `json:"workspace_id"`
			FromWarmPool       bool   `json:"from_warm_pool"`
			BaselineSnapshotID string `json:"baseline_snapshot_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wAcq.Body.Bytes(), &acqResp)
	if acqResp.Data.SandboxID == "" || !acqResp.Data.FromWarmPool || acqResp.Data.BaselineSnapshotID == "" {
		t.Fatalf("unexpected acquire payload: %s", wAcq.Body.String())
	}
	sbxID := acqResp.Data.SandboxID
	wsID := acqResp.Data.WorkspaceID
	baseSnap := acqResp.Data.BaselineSnapshotID

	// 2. PUT /api/sandboxes/:id/files -> writes file and returns snapshot + diff.
	bPut, _ := json.Marshal(map[string]string{"path": "math.txt", "content": "val=2\n"})
	wPut := httptest.NewRecorder()
	reqPut := httptest.NewRequest(http.MethodPut, "/api/sandboxes/"+sbxID+"/files", bytes.NewReader(bPut))
	reqPut.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(wPut, reqPut)
	if wPut.Code != http.StatusOK || !strings.Contains(wPut.Body.String(), "+val=2") {
		t.Fatalf("PUT file failed: status=%d body=%s", wPut.Code, wPut.Body.String())
	}

	// 3. GET /api/sandboxes/:id/files?path=math.txt -> returns updated content.
	wGet := httptest.NewRecorder()
	router.ServeHTTP(wGet, httptest.NewRequest(http.MethodGet, "/api/sandboxes/"+sbxID+"/files?path=math.txt", nil))
	if wGet.Code != http.StatusOK || !strings.Contains(wGet.Body.String(), "val=2") {
		t.Fatalf("GET file failed: status=%d body=%s", wGet.Code, wGet.Body.String())
	}

	// 4. POST /api/sandboxes/:id/exec -> benign command runs cleanly.
	wExec := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "cat math.txt"})
	if wExec.Code != http.StatusOK || !strings.Contains(wExec.Body.String(), "val=2") {
		t.Fatalf("exec benign failed: status=%d body=%s", wExec.Code, wExec.Body.String())
	}

	// 5. POST /api/sandboxes/:id/exec -> destructive command blocked by PolicyEngine!
	wDeny := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "rm -rf /"})
	if wDeny.Code != http.StatusForbidden || !strings.Contains(wDeny.Body.String(), "deny") {
		t.Fatalf("expected 403 deny for rm -rf /, got status=%d body=%s", wDeny.Code, wDeny.Body.String())
	}

	// 6. POST /api/sandboxes/:id/fork -> forks from baseSnap (val=1) into isolated sandbox!
	wFork := postJSON("/api/sandboxes/"+sbxID+"/fork", map[string]any{"snapshot_id": baseSnap})
	if wFork.Code != http.StatusOK {
		t.Fatalf("fork failed: status=%d body=%s", wFork.Code, wFork.Body.String())
	}
	var forkResp struct {
		Data struct {
			SandboxID string `json:"sandbox_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wFork.Body.Bytes(), &forkResp)
	wForkRead := httptest.NewRecorder()
	router.ServeHTTP(wForkRead, httptest.NewRequest(http.MethodGet, "/api/sandboxes/"+forkResp.Data.SandboxID+"/files?path=math.txt", nil))
	if !strings.Contains(wForkRead.Body.String(), "val=1") {
		t.Fatalf("forked sandbox should read historical val=1, got %s", wForkRead.Body.String())
	}

	// 7. POST /api/sandboxes/:id/hibernate -> releases compute sandbox, re-acquiring workspace sees val=2!
	wHib := postJSON("/api/sandboxes/"+sbxID+"/hibernate", map[string]any{})
	if wHib.Code != http.StatusOK {
		t.Fatalf("hibernate failed: status=%d body=%s", wHib.Code, wHib.Body.String())
	}
	wReacq := postJSON("/api/sandboxes/acquire", map[string]any{"workspace_id": wsID})
	if wReacq.Code != http.StatusOK {
		t.Fatalf("re-acquire failed: status=%d body=%s", wReacq.Code, wReacq.Body.String())
	}
	var reacqResp struct {
		Data struct {
			SandboxID string `json:"sandbox_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wReacq.Body.Bytes(), &reacqResp)
	wPersisted := httptest.NewRecorder()
	router.ServeHTTP(wPersisted, httptest.NewRequest(http.MethodGet, "/api/sandboxes/"+reacqResp.Data.SandboxID+"/files?path=math.txt", nil))
	if !strings.Contains(wPersisted.Body.String(), "val=2") {
		t.Fatalf("re-acquired workspace must preserve val=2 after hibernation, got %s", wPersisted.Body.String())
	}
}

func TestSandboxControlPlaneAPI_ApprovalGateAndCwdIsolation(t *testing.T) {
	ctx := context.Background()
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
	_ = pool.Warmup(ctx)
	defer pool.Close(ctx)

	router := handler.NewRouter(handler.Dependencies{
		Store:     st,
		Workspace: wm,
		Pool:      pool,
		Policy:    gateway.NewDefaultPolicyEngine(),
	})

	postJSON := func(path string, payload any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		return w
	}

	wAcq := postJSON("/api/sandboxes/acquire", map[string]any{
		"initial_files": map[string]string{
			"sub/info.txt": "inside-sub\n",
		},
	})
	var acqResp struct {
		Data struct {
			SandboxID string `json:"sandbox_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(wAcq.Body.Bytes(), &acqResp)
	sbxID := acqResp.Data.SandboxID

	// 1. RequireApproval command without approved=true MUST be blocked (403 + require_approval).
	wReqAp := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "git push origin main"})
	if wReqAp.Code != http.StatusForbidden || !strings.Contains(wReqAp.Body.String(), "require_approval") {
		t.Fatalf("expected 403 require_approval for unapproved git push, got status=%d body=%s", wReqAp.Code, wReqAp.Body.String())
	}

	// 2. RequireApproval command with approved=true is allowed through policy gate.
	wApproved := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "curl --version >/dev/null 2>&1 || echo ok", "approved": true})
	if wApproved.Code != http.StatusOK {
		t.Fatalf("expected 200 for approved command, got status=%d body=%s", wApproved.Code, wApproved.Body.String())
	}

	// 3. Valid relative cwd runs inside workspace/sub.
	wSub := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "cat info.txt", "cwd": "sub"})
	if wSub.Code != http.StatusOK || !strings.Contains(wSub.Body.String(), "inside-sub") {
		t.Fatalf("expected cwd=sub to read inside-sub, got status=%d body=%s", wSub.Code, wSub.Body.String())
	}

	// 4. Escaping cwd (../../) MUST be blocked with 403.
	wEscape := postJSON("/api/sandboxes/"+sbxID+"/exec", map[string]any{"cmd": "pwd", "cwd": "../../"})
	if wEscape.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping cwd, got status=%d body=%s", wEscape.Code, wEscape.Body.String())
	}

	// 5. Server-side grep searches remote workspace in a single HTTP request (eliminating N+1 reads).
	wGrep := postJSON("/api/sandboxes/"+sbxID+"/grep", map[string]any{
		"pattern":     "INSIDE-SUB",
		"ignore_case": true,
	})
	if wGrep.Code != http.StatusOK || !strings.Contains(wGrep.Body.String(), "sub/info.txt:1: inside-sub") {
		t.Fatalf("expected server-side grep match, got status=%d body=%s", wGrep.Code, wGrep.Body.String())
	}
}
