package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type Request struct {
	Model        string
	SystemPrompt string
	Messages     []Message
	Tools        []ToolDefinition
}

type Response struct {
	Thought          string     `json:"thought,omitempty"`
	FinalText        string     `json:"final_text,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	PromptTokens     int        `json:"prompt_tokens,omitempty"`
	CompletionTokens int        `json:"completion_tokens,omitempty"`
}

type Provider interface {
	Complete(ctx context.Context, req Request) (*Response, error)
}

// ScriptedProvider replays deterministic responses for fast, reproducible TDD and demos.
type ScriptedProvider struct {
	mu        sync.Mutex
	responses []Response
	idx       int
}

func NewScriptedProvider(responses []Response) *ScriptedProvider {
	cp := make([]Response, len(responses))
	copy(cp, responses)
	return &ScriptedProvider{responses: cp}
}

func (p *ScriptedProvider) Complete(_ context.Context, req Request) (*Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idx >= len(p.responses) {
		return &Response{
			FinalText: "All scripted steps completed.",
		}, nil
	}
	r := p.responses[p.idx]
	p.idx++
	if r.PromptTokens == 0 {
		r.PromptTokens = EstimateRequestTokens(req)
	}
	if r.CompletionTokens == 0 {
		r.CompletionTokens = EstimateStringTokens(r.Thought+r.FinalText) + len(r.ToolCalls)*25
	}
	return &r, nil
}

// DemoProvider generates realistic multi-step coding/approval sequences when no live API key is configured.
type DemoProvider struct{}

func NewDemoProvider() *DemoProvider { return &DemoProvider{} }

func (d *DemoProvider) Complete(_ context.Context, req Request) (*Response, error) {
	toolCount := 0
	var lastPrompt string
	for _, m := range req.Messages {
		if m.Role == "tool" {
			toolCount++
		}
		if m.Role == "user" {
			lastPrompt = m.Content
		}
	}
	lower := strings.ToLower(lastPrompt)

	if strings.Contains(lower, "push") || strings.Contains(lower, "deploy") {
		if toolCount == 0 {
			return &Response{
				Thought: "Checking git status before pushing.",
				ToolCalls: []ToolCall{
					{ID: "demo-push", Name: "run_shell", Args: map[string]any{"cmd": "git push origin main"}},
				},
				PromptTokens:     EstimateRequestTokens(req),
				CompletionTokens: 48,
			}, nil
		}
		return &Response{
			FinalText:        "Approval decision handled and workflow finalized.",
			PromptTokens:     EstimateRequestTokens(req),
			CompletionTokens: 32,
		}, nil
	}

	switch toolCount {
	case 0:
		return &Response{
			Thought: "Inspecting workspace files first to locate the bug.",
			ToolCalls: []ToolCall{
				{ID: "demo-1", Name: "list_files", Args: map[string]any{}},
			},
			PromptTokens:     EstimateRequestTokens(req),
			CompletionTokens: 40,
		}, nil
	case 1:
		return &Response{
			Thought: "Applying targeted fix to main.go and creating a workspace snapshot.",
			ToolCalls: []ToolCall{
				{ID: "demo-2", Name: "write_file", Args: map[string]any{
					"path":    "main.go",
					"content": "package main\n\nimport \"fmt\"\n\nfunc Add(a, b int) int { return a + b }\n\nfunc main() { fmt.Println(Add(2, 3)) }\n",
				}},
			},
			PromptTokens:     EstimateRequestTokens(req),
			CompletionTokens: 64,
		}, nil
	case 2:
		return &Response{
			Thought: "Running verification inside the isolated sandbox.",
			ToolCalls: []ToolCall{
				{ID: "demo-3", Name: "run_shell", Args: map[string]any{"cmd": "cat main.go"}},
			},
			PromptTokens:     EstimateRequestTokens(req),
			CompletionTokens: 36,
		}, nil
	default:
		return &Response{
			FinalText:        "Task completed in isolated sandbox with auto-snapshot verification.",
			PromptTokens:     EstimateRequestTokens(req),
			CompletionTokens: 28,
		}, nil
	}
}

// OpenAICompatibleProvider calls any OpenAI-compatible /v1/chat/completions endpoint.
type OpenAICompatibleProvider struct {
	BaseURL string
	APIKey  string
	Client  *http.Client
}

func NewOpenAICompatibleProvider(baseURL, apiKey string) *OpenAICompatibleProvider {
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAICompatibleProvider{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Client:  &http.Client{},
	}
}

func (o *OpenAICompatibleProvider) Complete(ctx context.Context, req Request) (*Response, error) {
	msgs := make([]map[string]any, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.SystemPrompt})
	}
	for _, m := range req.Messages {
		entry := map[string]any{"role": m.Role, "content": m.Content}
		if m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				argBytes, _ := json.Marshal(tc.Args)
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": string(argBytes),
					},
				})
			}
			entry["tool_calls"] = tcs
		}
		msgs = append(msgs, entry)
	}

	tools := make([]map[string]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	raw, _ := json.Marshal(payload)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if o.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)
	}

	resp, err := o.Client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("llm api error (%d): %s", resp.StatusCode, string(body))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("llm returned empty choices")
	}

	msg := parsed.Choices[0].Message
	out := &Response{
		PromptTokens:     parsed.Usage.PromptTokens,
		CompletionTokens: parsed.Usage.CompletionTokens,
	}
	if len(msg.ToolCalls) > 0 {
		out.Thought = msg.Content
		for _, tc := range msg.ToolCalls {
			args := map[string]any{}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:   tc.ID,
				Name: tc.Function.Name,
				Args: args,
			})
		}
	} else {
		out.FinalText = msg.Content
	}
	return out, nil
}

func EstimateStringTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	// ~4 chars per token heuristic for fast offline budget estimation.
	return (len(s) + 3) / 4
}

func EstimateRequestTokens(req Request) int {
	total := EstimateStringTokens(req.SystemPrompt)
	for _, t := range req.Tools {
		b, _ := json.Marshal(t)
		total += EstimateStringTokens(string(b))
	}
	for _, m := range req.Messages {
		total += EstimateStringTokens(m.Content) + 4
	}
	return total
}
