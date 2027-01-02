package sandbox_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"tinyharness/internal/sandbox"
)

func TestDockerProvider_BuildRunArgs_AirGapAndResourceIsolation(t *testing.T) {
	ctx := context.Background()
	dp := sandbox.NewDockerProvider("alpine:3.20")

	// 1. Default air-gapped container (no proxy): must set --network none & resource caps.
	inst, err := dp.Create(ctx, sandbox.SandboxSpec{
		MemoryLimit: "256m",
		CPULimit:    "0.5",
		Env: map[string]string{
			"GITHUB_TOKEN": "__TINYHARNESS_PLACEHOLDER__",
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := dp.AttachWorkspace(ctx, inst.ID, "ws-docker-1", "/tmp/ws-docker-1"); err != nil {
		t.Fatalf("AttachWorkspace failed: %v", err)
	}

	args, err := dp.BuildRunArgs(inst.ID, sandbox.ExecCommand{Command: "echo ok"})
	if err != nil {
		t.Fatalf("BuildRunArgs failed: %v", err)
	}

	joined := strings.Join(args, " ")
	for _, must := range []string{
		"run --rm",
		"--memory 256m",
		"--cpus 0.5",
		"--pids-limit 128",
		"-v /tmp/ws-docker-1:/workspace:rw",
		"--network none",
		"-e GITHUB_TOKEN=__TINYHARNESS_PLACEHOLDER__",
		"alpine:3.20 sh -c echo ok",
	} {
		if !strings.Contains(joined, must) {
			t.Fatalf("expected docker args to contain %q, got:\n%s", must, joined)
		}
	}

	// 2. Proxy-enabled container: injects HTTP_PROXY/HTTPS_PROXY without --network none.
	instProxy, err := dp.Create(ctx, sandbox.SandboxSpec{
		ProxyURL: "http://127.0.0.1:8081",
	})
	if err != nil {
		t.Fatalf("Create proxy inst failed: %v", err)
	}
	_ = dp.AttachWorkspace(ctx, instProxy.ID, "ws-docker-2", "/tmp/ws-docker-2")
	proxyArgs, err := dp.BuildRunArgs(instProxy.ID, sandbox.ExecCommand{Command: "env"})
	if err != nil {
		t.Fatalf("BuildRunArgs proxy failed: %v", err)
	}
	if slices.Contains(proxyArgs, "none") {
		t.Fatalf("proxy-enabled container must not pass --network none: %v", proxyArgs)
	}
	if !strings.Contains(strings.Join(proxyArgs, " "), "HTTP_PROXY=http://127.0.0.1:8081") {
		t.Fatalf("expected HTTP_PROXY env var in args: %v", proxyArgs)
	}

	// 3. Subdirectory WorkDir must map to -w /workspace/sub inside container.
	subArgs, err := dp.BuildRunArgs(inst.ID, sandbox.ExecCommand{
		Command: "cat info.txt",
		WorkDir: "/tmp/ws-docker-1/sub/pkg",
	})
	if err != nil {
		t.Fatalf("BuildRunArgs subdir failed: %v", err)
	}
	if !strings.Contains(strings.Join(subArgs, " "), "-w /workspace/sub/pkg") {
		t.Fatalf("expected -w /workspace/sub/pkg in docker args, got: %s", strings.Join(subArgs, " "))
	}
}
