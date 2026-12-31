package sandbox

import (
	"context"
	"time"
)

type SandboxSpec struct {
	Image       string
	CPULimit    string
	MemoryLimit string
	Env         map[string]string // ONLY non-secret or placeholder tokens
	ProxyURL    string
	Timeout     time.Duration
}

type SandboxInstance struct {
	ID          string
	WorkspaceID string
	WorkDir     string
	CreatedAt   time.Time
	LastUsedAt  time.Time
}

type ExecCommand struct {
	Command string
	WorkDir string
	Timeout time.Duration
}

type ExecResult struct {
	Stdout     string
	Stderr     string
	ExitCode   int
	DurationMs int64
}

type AcquireMeta struct {
	FromWarmPool    bool
	AcquireDuration time.Duration
}

// SandboxProvider abstracts ephemeral compute sandboxes (Local, Docker, E2B, Firecracker).
type SandboxProvider interface {
	Create(ctx context.Context, spec SandboxSpec) (*SandboxInstance, error)
	AttachWorkspace(ctx context.Context, sandboxID, workspaceID, workDir string) error
	Exec(ctx context.Context, sandboxID string, cmd ExecCommand) (*ExecResult, error)
	Destroy(ctx context.Context, sandboxID string) error
}
