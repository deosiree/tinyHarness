package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tinyharness/internal/eval"
	"tinyharness/internal/gateway"
	"tinyharness/internal/handler"
	"tinyharness/internal/harness"
	"tinyharness/internal/llm"
	"tinyharness/internal/sandbox"
	"tinyharness/internal/store"
)

func main() {
	dataDir := os.Getenv("TINYHARNESS_DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("create data dir: %v", err)
	}

	st, err := store.NewSQLite(filepath.Join(dataDir, "tinyharness.db"))
	if err != nil {
		log.Fatalf("init sqlite store: %v", err)
	}
	defer st.Close()

	// Living System Invariant 4: self-heal orphaned sessions & workspaces left from prior crashes.
	if recSess, recWS, recErr := st.RecoverOrphanedState(context.Background()); recErr != nil {
		log.Printf("startup self-heal warning: %v", recErr)
	} else if recSess > 0 || recWS > 0 {
		log.Printf("startup self-heal reconciled %d orphaned session(s) and %d workspace(s)", recSess, recWS)
	}

	wm, err := sandbox.NewGitWorkspaceManager(filepath.Join(dataDir, "storage"))
	if err != nil {
		log.Fatalf("init workspace manager: %v", err)
	}

	// Start Egress Security Proxy on dedicated loopback port (secrets never enter sandbox).
	proxyAddr := os.Getenv("TINYHARNESS_PROXY_ADDR")
	if proxyAddr == "" {
		proxyAddr = "127.0.0.1:8081"
	}
	allowedHosts := []string{"api.github.com", "api.openai.com"}
	if extra := os.Getenv("TINYHARNESS_ALLOWED_HOSTS"); extra != "" {
		allowedHosts = strings.Split(extra, ",")
	}
	secrets := map[string]string{}
	if ghTok := os.Getenv("GITHUB_TOKEN"); ghTok != "" {
		secrets["__TINYHARNESS_GITHUB_TOKEN__"] = ghTok
	}
	egressProxy := gateway.NewEgressProxy(gateway.EgressProxyConfig{
		AllowedHosts:   allowedHosts,
		SecretMappings: secrets,
	})
	go func() {
		log.Printf("tinyHarness Egress Proxy listening on http://%s", proxyAddr)
		if err := http.ListenAndServe(proxyAddr, egressProxy); err != nil {
			log.Printf("egress proxy exited: %v", err)
		}
	}()

	driver := "local"
	var baseProvider sandbox.SandboxProvider
	if os.Getenv("TINYHARNESS_SANDBOX_DRIVER") == "docker" {
		driver = "docker"
		baseProvider = sandbox.NewDockerProvider(os.Getenv("TINYHARNESS_SANDBOX_IMAGE"))
	} else {
		log.Printf("WARNING: running with LocalProvider (no OS container isolation). Set TINYHARNESS_SANDBOX_DRIVER=docker for untrusted workloads.")
		baseProvider = sandbox.NewLocalProvider(sandbox.LocalProviderConfig{
			SimulatedColdStart: 25 * time.Millisecond,
			MaxOutputBytes:     sandbox.DefaultMaxOutputBytes,
		})
	}

	idleTTL := 10 * time.Minute
	if rawTTL := os.Getenv("TINYHARNESS_IDLE_TTL"); rawTTL != "" {
		if d, parseErr := time.ParseDuration(rawTTL); parseErr == nil && d > 0 {
			idleTTL = d
		}
	}
	pool := sandbox.NewWarmPool(baseProvider, sandbox.WarmPoolConfig{
		TargetWarm: 2,
		IdleTTL:    idleTTL,
		DefaultSpec: sandbox.SandboxSpec{
			ProxyURL: "http://" + proxyAddr,
			Timeout:  20 * time.Second,
		},
	})
	if err := pool.Warmup(context.Background()); err != nil {
		log.Printf("warm pool init warning: %v", err)
	}
	defer pool.Close(context.Background())

	llmMode := "demo"
	var llmProvider llm.Provider = llm.NewDemoProvider()
	if apiKey := os.Getenv("OPENAI_API_KEY"); apiKey != "" {
		llmMode = "openai-compatible"
		llmProvider = llm.NewOpenAICompatibleProvider(os.Getenv("OPENAI_BASE_URL"), apiKey)
		log.Printf("tinyHarness LLM mode: OpenAI-compatible (%s)", os.Getenv("OPENAI_BASE_URL"))
	} else {
		log.Printf("tinyHarness LLM mode: DemoProvider (set OPENAI_API_KEY for live model)")
	}

	policy := gateway.NewDefaultPolicyEngine()
	sandboxSvc := sandbox.NewService(st, wm, pool, policy)
	events := harness.NewEventHub()
	runner := harness.NewRunner(harness.Dependencies{
		Store:     st,
		Workspace: wm,
		Pool:      pool,
		Policy:    policy,
		LLM:       llmProvider,
		Events:    events,
	})
	evalRunner := eval.NewSuiteRunner(st, filepath.Join(dataDir, "evals"))

	router := handler.NewRouter(handler.Dependencies{
		Store:          st,
		Workspace:      wm,
		Policy:         policy,
		SandboxService: sandboxSvc,
		EgressProxy:    egressProxy,
		Runner:         runner,
		Pool:           pool,
		Events:         events,
		EvalTrigger:    evalRunner,
		APIToken:       os.Getenv("TINYHARNESS_API_TOKEN"),
		AllowedOrigin:  os.Getenv("TINYHARNESS_CORS_ORIGIN"),
		SystemInfo: handler.SystemInfo{
			SandboxDriver: driver,
			LLMMode:       llmMode,
			AllowedHosts:  allowedHosts,
			IdleTTLSec:    int(idleTTL.Seconds()),
		},
	})

	addr := os.Getenv("TINYHARNESS_ADDR")
	if addr == "" {
		// Default loopback bind to constrain network blast radius.
		addr = "127.0.0.1:8080"
	}
	log.Printf("tinyHarness Control Plane listening on http://%s (driver=%s, idleTTL=%s)", addr, driver, idleTTL)
	if err := router.Run(addr); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}
