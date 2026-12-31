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

	wm, err := sandbox.NewGitWorkspaceManager(filepath.Join(dataDir, "storage"))
	if err != nil {
		log.Fatalf("init workspace manager: %v", err)
	}

	// Start Egress Security Proxy on dedicated port (secrets never enter sandbox).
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

	var baseProvider sandbox.SandboxProvider
	if os.Getenv("TINYHARNESS_SANDBOX_DRIVER") == "docker" {
		baseProvider = sandbox.NewDockerProvider(os.Getenv("TINYHARNESS_SANDBOX_IMAGE"))
	} else {
		baseProvider = sandbox.NewLocalProvider(sandbox.LocalProviderConfig{
			SimulatedColdStart: 25 * time.Millisecond,
		})
	}
	pool := sandbox.NewWarmPool(baseProvider, sandbox.WarmPoolConfig{
		TargetWarm: 2,
		DefaultSpec: sandbox.SandboxSpec{
			ProxyURL: "http://" + proxyAddr,
			Timeout:  20 * time.Second,
		},
	})
	if err := pool.Warmup(context.Background()); err != nil {
		log.Printf("warm pool init warning: %v", err)
	}
	defer pool.Close(context.Background())

	var llmProvider llm.Provider = llm.NewDemoProvider()
	if apiKey := os.Getenv("OPENAI_API_KEY"); apiKey != "" {
		llmProvider = llm.NewOpenAICompatibleProvider(os.Getenv("OPENAI_BASE_URL"), apiKey)
		log.Printf("tinyHarness LLM mode: OpenAI-compatible (%s)", os.Getenv("OPENAI_BASE_URL"))
	} else {
		log.Printf("tinyHarness LLM mode: DemoProvider (set OPENAI_API_KEY for live model)")
	}

	policy := gateway.NewDefaultPolicyEngine()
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
		Store:       st,
		Workspace:   wm,
		Policy:      policy,
		Runner:      runner,
		Pool:        pool,
		Events:      events,
		EvalTrigger: evalRunner,
	})

	addr := os.Getenv("TINYHARNESS_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("tinyHarness Control Plane listening on http://localhost%s", addr)
	if err := router.Run(addr); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}
