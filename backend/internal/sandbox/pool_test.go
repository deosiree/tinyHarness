package sandbox_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tinyharness/internal/sandbox"
)

func TestWarmPool_PrewarmAcquireAndHibernatePreservesWorkspace(t *testing.T) {
	ctx := context.Background()
	wm, err := sandbox.NewGitWorkspaceManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	paths, err := wm.Init(ctx, "ws-pool-1", map[string]string{
		"hello.txt": "persistent-data\n",
	})
	if err != nil {
		t.Fatalf("Init workspace: %v", err)
	}

	// Simulated cold start latency to prove warm pool eliminates cold start overhead.
	base := sandbox.NewLocalProvider(sandbox.LocalProviderConfig{
		SimulatedColdStart: 40 * time.Millisecond,
	})
	pool := sandbox.NewWarmPool(base, sandbox.WarmPoolConfig{
		TargetWarm: 2,
		IdleTTL:    100 * time.Millisecond,
	})
	defer pool.Close(ctx)

	if err := pool.Warmup(ctx); err != nil {
		t.Fatalf("Warmup failed: %v", err)
	}

	// Warm acquire should be much faster than simulated 40ms cold start.
	inst, meta, err := pool.Acquire(ctx, "ws-pool-1", paths.WorkDir, sandbox.SandboxSpec{
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if !meta.FromWarmPool {
		t.Fatalf("expected acquisition to hit warm pool, got meta=%+v", meta)
	}
	if meta.AcquireDuration >= 35*time.Millisecond {
		t.Fatalf("expected warm acquire < 35ms, got %v", meta.AcquireDuration)
	}

	// Execute command inside sandbox bound to persistent workspace.
	res, err := pool.Exec(ctx, inst.ID, sandbox.ExecCommand{
		Command: "cat hello.txt && echo 'written-in-sandbox' > out.txt",
		Timeout: 5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "persistent-data") {
		t.Fatalf("Exec failed: res=%+v err=%v", res, err)
	}

	// Hibernate compute instance (storage-compute separation): sandbox stops, files survive!
	if err := pool.Hibernate(ctx, inst.ID); err != nil {
		t.Fatalf("Hibernate failed: %v", err)
	}
	outContent, err := wm.ReadFile(ctx, "ws-pool-1", "out.txt")
	if err != nil || strings.TrimSpace(outContent) != "written-in-sandbox" {
		t.Fatalf("workspace file must survive sandbox hibernation: got %q err=%v", outContent, err)
	}

	// Re-acquiring for the same workspace mounts the preserved state in a fresh compute instance.
	inst2, _, err := pool.Acquire(ctx, "ws-pool-1", paths.WorkDir, sandbox.SandboxSpec{
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("second Acquire failed: %v", err)
	}
	res2, err := pool.Exec(ctx, inst2.ID, sandbox.ExecCommand{Command: "cat out.txt"})
	if err != nil || strings.TrimSpace(res2.Stdout) != "written-in-sandbox" {
		t.Fatalf("re-attached sandbox did not see persisted workspace file: res=%+v err=%v", res2, err)
	}
}

func TestWarmPool_IdleTTLAutoHibernateReaper(t *testing.T) {
	ctx := context.Background()
	wm, err := sandbox.NewGitWorkspaceManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	paths, err := wm.Init(ctx, "ws-idle-1", map[string]string{"keep.txt": "still-here\n"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	pool := sandbox.NewWarmPool(sandbox.NewLocalProvider(sandbox.LocalProviderConfig{}), sandbox.WarmPoolConfig{
		TargetWarm:   1,
		IdleTTL:      40 * time.Millisecond,
		ReapInterval: 15 * time.Millisecond,
	})
	defer pool.Close(ctx)

	inst, _, err := pool.Acquire(ctx, "ws-idle-1", paths.WorkDir, sandbox.SandboxSpec{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Wait past IdleTTL so background reaper hibernates the idle compute sandbox automatically.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, active := pool.GetActive(inst.ID); !active {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, active := pool.GetActive(inst.ID); active {
		t.Fatalf("expected idle sandbox %s to be auto-hibernated after IdleTTL", inst.ID)
	}
	if pool.Stats().Hibernations == 0 {
		t.Fatalf("expected Hibernations counter > 0 after idle reap")
	}

	// Persistent workspace files must remain intact after auto-hibernation.
	got, err := wm.ReadFile(ctx, "ws-idle-1", "keep.txt")
	if err != nil || strings.TrimSpace(got) != "still-here" {
		t.Fatalf("workspace file lost after idle reap: got %q err=%v", got, err)
	}
}

func TestLocalProvider_OutputBoundedToPreventOOM(t *testing.T) {
	ctx := context.Background()
	lp := sandbox.NewLocalProvider(sandbox.LocalProviderConfig{
		MaxOutputBytes: 1024,
	})
	inst, err := lp.Create(ctx, sandbox.SandboxSpec{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_ = lp.AttachWorkspace(ctx, inst.ID, "ws-oom", t.TempDir())

	// Produce ~64KB of output; provider must cap strictly near 1024 bytes with truncation marker.
	res, err := lp.Exec(ctx, inst.ID, sandbox.ExecCommand{
		Command: "head -c 65536 /dev/zero | tr '\\0' 'A'",
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if len(res.Stdout) > 1200 {
		t.Fatalf("stdout was not bounded! got %d bytes", len(res.Stdout))
	}
	if !strings.Contains(res.Stdout, "truncated") {
		t.Fatalf("expected truncation notice in capped stdout, got tail=%q", res.Stdout[max(0, len(res.Stdout)-80):])
	}
}
