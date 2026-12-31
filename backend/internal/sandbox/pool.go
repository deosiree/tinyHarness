package sandbox

import (
	"context"
	"sync"
	"time"
)

type WarmPoolConfig struct {
	TargetWarm  int
	IdleTTL     time.Duration
	DefaultSpec SandboxSpec
}

type PoolStats struct {
	WarmReady    int
	ActiveCount  int
	WarmHits     int64
	ColdStarts   int64
	Hibernations int64
}

// WarmPool manages pre-warmed stateless sandboxes decoupled from persistent workspaces.
type WarmPool struct {
	provider SandboxProvider
	cfg      WarmPoolConfig

	mu           sync.Mutex
	warm         []*SandboxInstance
	active       map[string]*SandboxInstance
	warmHits     int64
	coldStarts   int64
	hibernations int64
	closed       bool
}

func NewWarmPool(provider SandboxProvider, cfg WarmPoolConfig) *WarmPool {
	return &WarmPool{
		provider: provider,
		cfg:      cfg,
		active:   make(map[string]*SandboxInstance),
	}
}

// Warmup pre-creates TargetWarm idle sandbox instances so Acquire avoids cold-start latency.
func (p *WarmPool) Warmup(ctx context.Context) error {
	for {
		p.mu.Lock()
		need := p.cfg.TargetWarm - len(p.warm)
		closed := p.closed
		p.mu.Unlock()
		if need <= 0 || closed {
			return nil
		}
		inst, err := p.provider.Create(ctx, p.cfg.DefaultSpec)
		if err != nil {
			return err
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = p.provider.Destroy(ctx, inst.ID)
			return nil
		}
		p.warm = append(p.warm, inst)
		p.mu.Unlock()
	}
}

// Acquire returns a sandbox attached to workspaceID/workDir, preferring a pre-warmed slot.
func (p *WarmPool) Acquire(ctx context.Context, workspaceID, workDir string, spec SandboxSpec) (*SandboxInstance, AcquireMeta, error) {
	start := time.Now()
	var inst *SandboxInstance
	fromWarm := false

	p.mu.Lock()
	if len(p.warm) > 0 {
		inst = p.warm[0]
		p.warm = p.warm[1:]
		fromWarm = true
		p.warmHits++
	} else {
		p.coldStarts++
	}
	p.mu.Unlock()

	if inst == nil {
		var err error
		inst, err = p.provider.Create(ctx, spec)
		if err != nil {
			return nil, AcquireMeta{}, err
		}
	}

	if err := p.provider.AttachWorkspace(ctx, inst.ID, workspaceID, workDir); err != nil {
		_ = p.provider.Destroy(ctx, inst.ID)
		return nil, AcquireMeta{}, err
	}

	p.mu.Lock()
	inst.WorkspaceID = workspaceID
	inst.WorkDir = workDir
	inst.LastUsedAt = time.Now()
	p.active[inst.ID] = inst
	p.mu.Unlock()

	// Replenish warm pool asynchronously without blocking caller.
	if fromWarm && p.cfg.TargetWarm > 0 {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = p.Warmup(bgCtx)
		}()
	}

	return inst, AcquireMeta{
		FromWarmPool:    fromWarm,
		AcquireDuration: time.Since(start),
	}, nil
}

func (p *WarmPool) GetActive(sandboxID string) (*SandboxInstance, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.active[sandboxID]
	if !ok {
		return nil, false
	}
	cp := *inst
	return &cp, true
}

func (p *WarmPool) Exec(ctx context.Context, sandboxID string, cmd ExecCommand) (*ExecResult, error) {
	return p.provider.Exec(ctx, sandboxID, cmd)
}

// Hibernate destroys the compute sandbox while leaving the mounted workspace storage intact.
func (p *WarmPool) Hibernate(ctx context.Context, sandboxID string) error {
	p.mu.Lock()
	delete(p.active, sandboxID)
	p.hibernations++
	p.mu.Unlock()
	return p.provider.Destroy(ctx, sandboxID)
}

func (p *WarmPool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PoolStats{
		WarmReady:    len(p.warm),
		ActiveCount:  len(p.active),
		WarmHits:     p.warmHits,
		ColdStarts:   p.coldStarts,
		Hibernations: p.hibernations,
	}
}

func (p *WarmPool) Close(ctx context.Context) {
	p.mu.Lock()
	p.closed = true
	toDestroy := make([]*SandboxInstance, 0, len(p.warm)+len(p.active))
	toDestroy = append(toDestroy, p.warm...)
	for _, inst := range p.active {
		toDestroy = append(toDestroy, inst)
	}
	p.warm = nil
	p.active = make(map[string]*SandboxInstance)
	p.mu.Unlock()

	for _, inst := range toDestroy {
		_ = p.provider.Destroy(ctx, inst.ID)
	}
}
