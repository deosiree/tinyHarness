package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/google/uuid"
)

type LocalProviderConfig struct {
	SimulatedColdStart time.Duration
	MaxOutputBytes     int
}

// LocalProvider executes commands in an isolated working directory with sanitized environment.
type LocalProvider struct {
	cfg       LocalProviderConfig
	mu        sync.RWMutex
	instances map[string]*localInstance
}

type localInstance struct {
	inst *SandboxInstance
	spec SandboxSpec
}

func NewLocalProvider(cfg LocalProviderConfig) *LocalProvider {
	return &LocalProvider{
		cfg:       cfg,
		instances: make(map[string]*localInstance),
	}
}

func (p *LocalProvider) Create(ctx context.Context, spec SandboxSpec) (*SandboxInstance, error) {
	if p.cfg.SimulatedColdStart > 0 {
		select {
		case <-time.After(p.cfg.SimulatedColdStart):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	now := time.Now()
	inst := &SandboxInstance{
		ID:         "sbx-local-" + uuid.NewString()[:8],
		CreatedAt:  now,
		LastUsedAt: now,
	}
	p.mu.Lock()
	p.instances[inst.ID] = &localInstance{inst: inst, spec: spec}
	p.mu.Unlock()
	return inst, nil
}

func (p *LocalProvider) AttachWorkspace(_ context.Context, sandboxID, workspaceID, workDir string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	li, ok := p.instances[sandboxID]
	if !ok {
		return fmt.Errorf("sandbox %s not found", sandboxID)
	}
	li.inst.WorkspaceID = workspaceID
	li.inst.WorkDir = workDir
	li.inst.LastUsedAt = time.Now()
	return nil
}

func (p *LocalProvider) Exec(ctx context.Context, sandboxID string, cmd ExecCommand) (*ExecResult, error) {
	p.mu.RLock()
	li, ok := p.instances[sandboxID]
	p.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("sandbox %s not found", sandboxID)
	}

	timeout := cmd.Timeout
	if timeout <= 0 {
		timeout = li.spec.Timeout
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	workDir := li.inst.WorkDir
	if cmd.WorkDir != "" {
		workDir = cmd.WorkDir
	}

	start := time.Now()
	sh := exec.CommandContext(execCtx, "sh", "-c", cmd.Command)
	sh.Dir = workDir

	// Sanitized environment: never leak host API keys into sandbox process.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + workDir,
		"TMPDIR=" + os.TempDir(),
	}
	if li.spec.ProxyURL != "" {
		env = append(env, "HTTP_PROXY="+li.spec.ProxyURL, "HTTPS_PROXY="+li.spec.ProxyURL)
	}
	for k, v := range li.spec.Env {
		env = append(env, k+"="+v)
	}
	sh.Env = env

	stdout := newLimitedBuffer(p.cfg.MaxOutputBytes)
	stderr := newLimitedBuffer(p.cfg.MaxOutputBytes)
	sh.Stdout = stdout
	sh.Stderr = stderr

	err := sh.Run()
	dur := time.Since(start).Milliseconds()

	p.mu.Lock()
	li.inst.LastUsedAt = time.Now()
	p.mu.Unlock()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return &ExecResult{
				Stdout:     stdout.String(),
				Stderr:     stderr.String() + "\n" + err.Error(),
				ExitCode:   -1,
				DurationMs: dur,
			}, err
		}
	}

	return &ExecResult{
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		ExitCode:   exitCode,
		DurationMs: dur,
	}, nil
}

func (p *LocalProvider) Destroy(_ context.Context, sandboxID string) error {
	p.mu.Lock()
	delete(p.instances, sandboxID)
	p.mu.Unlock()
	return nil
}
