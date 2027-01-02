package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// DockerProvider runs isolated containers with --network=none (or controlled proxy) and bind-mounted workspaces.
type DockerProvider struct {
	defaultImage string
	mu           sync.RWMutex
	instances    map[string]*dockerInstance
}

type dockerInstance struct {
	inst *SandboxInstance
	spec SandboxSpec
}

func NewDockerProvider(defaultImage string) *DockerProvider {
	if defaultImage == "" {
		defaultImage = "alpine:3.20"
	}
	return &DockerProvider{
		defaultImage: defaultImage,
		instances:    make(map[string]*dockerInstance),
	}
}

func (d *DockerProvider) Create(_ context.Context, spec SandboxSpec) (*SandboxInstance, error) {
	if spec.Image == "" {
		spec.Image = d.defaultImage
	}
	if spec.MemoryLimit == "" {
		spec.MemoryLimit = "512m"
	}
	if spec.CPULimit == "" {
		spec.CPULimit = "1.0"
	}
	now := time.Now()
	inst := &SandboxInstance{
		ID:         "sbx-docker-" + uuid.NewString()[:8],
		CreatedAt:  now,
		LastUsedAt: now,
	}
	d.mu.Lock()
	d.instances[inst.ID] = &dockerInstance{inst: inst, spec: spec}
	d.mu.Unlock()
	return inst, nil
}

func (d *DockerProvider) AttachWorkspace(_ context.Context, sandboxID, workspaceID, workDir string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	di, ok := d.instances[sandboxID]
	if !ok {
		return fmt.Errorf("docker sandbox %s not found", sandboxID)
	}
	di.inst.WorkspaceID = workspaceID
	di.inst.WorkDir = workDir
	di.inst.LastUsedAt = time.Now()
	return nil
}

func (d *DockerProvider) BuildRunArgs(sandboxID string, cmd ExecCommand) ([]string, error) {
	d.mu.RLock()
	di, ok := d.instances[sandboxID]
	d.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("docker sandbox %s not found", sandboxID)
	}

	containerWorkDir := "/workspace"
	if cmd.WorkDir != "" && di.inst.WorkDir != "" {
		if rel, err := filepath.Rel(di.inst.WorkDir, cmd.WorkDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			containerWorkDir = path.Join("/workspace", filepath.ToSlash(rel))
		}
	}

	args := []string{
		"run", "--rm",
		"--memory", di.spec.MemoryLimit,
		"--cpus", di.spec.CPULimit,
		"--pids-limit", "128",
		"-w", containerWorkDir,
		"-v", fmt.Sprintf("%s:/workspace:rw", di.inst.WorkDir),
	}
	// Default: completely air-gapped unless explicit egress proxy is provided.
	if di.spec.ProxyURL == "" {
		args = append(args, "--network", "none")
	} else {
		args = append(args,
			"-e", "HTTP_PROXY="+di.spec.ProxyURL,
			"-e", "HTTPS_PROXY="+di.spec.ProxyURL,
		)
	}
	keys := make([]string, 0, len(di.spec.Env))
	for k := range di.spec.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, di.spec.Env[k]))
	}
	args = append(args, di.spec.Image, "sh", "-c", cmd.Command)
	return args, nil
}

func (d *DockerProvider) Exec(ctx context.Context, sandboxID string, cmd ExecCommand) (*ExecResult, error) {
	d.mu.RLock()
	di, ok := d.instances[sandboxID]
	d.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("docker sandbox %s not found", sandboxID)
	}

	timeout := cmd.Timeout
	if timeout <= 0 {
		timeout = di.spec.Timeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args, err := d.BuildRunArgs(sandboxID, cmd)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	proc := exec.CommandContext(execCtx, "docker", args...)
	stdout := newLimitedBuffer(DefaultMaxOutputBytes)
	stderr := newLimitedBuffer(DefaultMaxOutputBytes)
	proc.Stdout = stdout
	proc.Stderr = stderr

	err = proc.Run()
	dur := time.Since(start).Milliseconds()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return &ExecResult{
				Stdout:     stdout.String(),
				Stderr:     strings.TrimSpace(stderr.String() + " " + err.Error()),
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

func (d *DockerProvider) Destroy(_ context.Context, sandboxID string) error {
	d.mu.Lock()
	delete(d.instances, sandboxID)
	d.mu.Unlock()
	return nil
}
