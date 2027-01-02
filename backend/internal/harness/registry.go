package harness

import (
	"context"
	"fmt"
	"sync"
	"time"

	"tinyharness/internal/llm"
	"tinyharness/internal/sandbox"
)

type ToolExecContext struct {
	WorkspaceID string
	SandboxID   string
}

type ToolExecResult struct {
	Payload map[string]any
	Mutated bool
}

// Tool abstracts any built-in or external (e.g. MCP) tool registered with the Harness.
type Tool interface {
	Definition() llm.ToolDefinition
	Execute(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult
}

type funcTool struct {
	def llm.ToolDefinition
	fn  func(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult
}

func (f *funcTool) Definition() llm.ToolDefinition { return f.def }
func (f *funcTool) Execute(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult {
	return f.fn(ctx, execCtx, args)
}

// ToolRegistry decouples tool registration and dispatch from the core Runner state machine.
type ToolRegistry struct {
	mu    sync.RWMutex
	order []string
	tools map[string]Tool
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{tools: make(map[string]Tool)}
}

func (r *ToolRegistry) Register(t Tool) {
	def := t.Definition()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[def.Name]; !exists {
		r.order = append(r.order, def.Name)
	}
	r.tools[def.Name] = t
}

func (r *ToolRegistry) Definitions() []llm.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	defs := make([]llm.ToolDefinition, 0, len(r.order))
	for _, name := range r.order {
		defs = append(defs, r.tools[name].Definition())
	}
	return defs
}

func (r *ToolRegistry) Execute(ctx context.Context, name string, execCtx ToolExecContext, args map[string]any) ToolExecResult {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return ToolExecResult{
			Payload: map[string]any{"error": fmt.Sprintf("unknown tool %s", name)},
		}
	}
	return t.Execute(ctx, execCtx, args)
}

func NewBuiltinToolRegistry(wm sandbox.WorkspaceManager, pool *sandbox.WarmPool) *ToolRegistry {
	reg := NewToolRegistry()
	reg.Register(&funcTool{
		def: llm.ToolDefinition{
			Name:        "read_file",
			Description: "Read a file inside the isolated workspace",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}},
		},
		fn: func(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult {
			p, _ := args["path"].(string)
			content, err := wm.ReadFile(ctx, execCtx.WorkspaceID, p)
			if err != nil {
				return ToolExecResult{Payload: map[string]any{"error": err.Error()}}
			}
			return ToolExecResult{Payload: map[string]any{"content": content}}
		},
	})
	reg.Register(&funcTool{
		def: llm.ToolDefinition{
			Name:        "write_file",
			Description: "Write or update a file inside the isolated workspace (auto-snapshotted)",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"path", "content"}},
		},
		fn: func(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult {
			p, _ := args["path"].(string)
			content, _ := args["content"].(string)
			if err := wm.WriteFile(ctx, execCtx.WorkspaceID, p, content); err != nil {
				return ToolExecResult{Payload: map[string]any{"error": err.Error()}}
			}
			return ToolExecResult{Payload: map[string]any{"ok": true, "path": p}, Mutated: true}
		},
	})
	reg.Register(&funcTool{
		def: llm.ToolDefinition{
			Name:        "list_files",
			Description: "List files in the isolated workspace",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		fn: func(ctx context.Context, execCtx ToolExecContext, _ map[string]any) ToolExecResult {
			files, err := wm.ListFiles(ctx, execCtx.WorkspaceID)
			if err != nil {
				return ToolExecResult{Payload: map[string]any{"error": err.Error()}}
			}
			return ToolExecResult{Payload: map[string]any{"files": files}}
		},
	})
	reg.Register(&funcTool{
		def: llm.ToolDefinition{
			Name:        "run_shell",
			Description: "Run a shell command inside the attached compute sandbox",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}, "required": []string{"cmd"}},
		},
		fn: func(ctx context.Context, execCtx ToolExecContext, args map[string]any) ToolExecResult {
			cmd, _ := args["cmd"].(string)
			res, err := pool.Exec(ctx, execCtx.SandboxID, sandbox.ExecCommand{
				Command: cmd,
				Timeout: 15 * time.Second,
			})
			payload := map[string]any{}
			if res != nil {
				payload["stdout"] = res.Stdout
				payload["stderr"] = res.Stderr
				payload["exit_code"] = res.ExitCode
			}
			if err != nil {
				payload["error"] = err.Error()
			}
			return ToolExecResult{Payload: payload, Mutated: true}
		},
	})
	return reg
}

func BuiltinToolDefinitions() []llm.ToolDefinition {
	return NewBuiltinToolRegistry(nil, nil).Definitions()
}
