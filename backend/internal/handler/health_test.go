package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"tinyharness/internal/handler"
)

type apiEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func TestHealthEndpointAndUnifiedError(t *testing.T) {
	router := handler.NewRouter(handler.Dependencies{})

	// 1. Health check must return unified {code:0, message:"ok", data:{...}}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var env apiEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if env.Code != 0 || env.Message != "ok" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	var data map[string]string
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("invalid data payload: %v", err)
	}
	if data["service"] != "tinyHarness" || data["status"] != "ok" {
		t.Fatalf("unexpected health data: %+v", data)
	}

	// 2. Unknown API route must return 404 with non-zero unified code.
	w404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil)
	router.ServeHTTP(w404, req404)

	if w404.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w404.Code)
	}
	var env404 apiEnvelope
	if err := json.Unmarshal(w404.Body.Bytes(), &env404); err != nil {
		t.Fatalf("invalid 404 json: %v", err)
	}
	if env404.Code == 0 {
		t.Fatalf("expected non-zero error code for 404, got %+v", env404)
	}
}
