package harness

import (
	"encoding/json"
	"fmt"
	"strings"

	"tinyharness/internal/llm"
	"tinyharness/internal/model"
)

type CompactionResult struct {
	BeforeTokens    int           `json:"before_tokens"`
	AfterTokens     int           `json:"after_tokens"`
	DroppedMessages int           `json:"dropped_messages"`
	Summary         string        `json:"summary"`
	KeptMessages    []llm.Message `json:"kept_messages,omitempty"`
}

type ContextManager interface {
	Estimate(systemPrompt string, tools []llm.ToolDefinition, messages []llm.Message) model.TokenBreakdown
	ShouldCompact(breakdown model.TokenBreakdown, maxTokens int) bool
	Compact(messages []llm.Message, keepRecent int) ([]llm.Message, CompactionResult)
}

type DefaultContextManager struct{}

func NewDefaultContextManager() *DefaultContextManager {
	return &DefaultContextManager{}
}

func (c *DefaultContextManager) Estimate(systemPrompt string, tools []llm.ToolDefinition, messages []llm.Message) model.TokenBreakdown {
	sysTok := llm.EstimateStringTokens(systemPrompt)
	toolTok := 0
	for _, t := range tools {
		b, _ := json.Marshal(t)
		toolTok += llm.EstimateStringTokens(string(b))
	}
	histTok := 0
	for _, m := range messages {
		histTok += llm.EstimateStringTokens(m.Content) + 4
		for _, tc := range m.ToolCalls {
			b, _ := json.Marshal(tc)
			histTok += llm.EstimateStringTokens(string(b))
		}
	}
	return model.TokenBreakdown{
		System:  sysTok,
		Tools:   toolTok,
		History: histTok,
		Total:   sysTok + toolTok + histTok,
	}
}

func (c *DefaultContextManager) ShouldCompact(breakdown model.TokenBreakdown, maxTokens int) bool {
	if maxTokens <= 0 {
		return false
	}
	return breakdown.Total > maxTokens
}

func (c *DefaultContextManager) Compact(messages []llm.Message, keepRecent int) ([]llm.Message, CompactionResult) {
	if keepRecent < 2 {
		keepRecent = 2
	}
	if len(messages) <= keepRecent+1 {
		return messages, CompactionResult{}
	}

	before := c.Estimate("", nil, messages).History
	dropCount := len(messages) - keepRecent

	// Never split in the middle of an assistant(tool_calls) -> tool group;
	// advance past leading tool messages so kept recent history never starts with an orphaned tool reply.
	for dropCount < len(messages) && messages[dropCount].Role == "tool" {
		dropCount++
	}
	if dropCount <= 0 {
		return messages, CompactionResult{}
	}

	toSummarize := messages[:dropCount]
	recent := make([]llm.Message, len(messages[dropCount:]))
	copy(recent, messages[dropCount:])

	var highlights []string
	for i, m := range toSummarize {
		snippet := strings.TrimSpace(m.Content)
		if len(snippet) > 96 {
			snippet = snippet[:96] + "..."
		}
		if snippet == "" && len(m.ToolCalls) > 0 {
			names := make([]string, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Name)
			}
			snippet = "tool_calls=" + strings.Join(names, ",")
		}
		highlights = append(highlights, fmt.Sprintf("- [%d:%s] %s", i+1, m.Role, snippet))
	}
	// Cap highlights length so compacted summary stays tight and bounded.
	if len(highlights) > 6 {
		highlights = append(highlights[:3], append([]string{"- ..."}, highlights[len(highlights)-3:]...)...)
	}

	summaryText := fmt.Sprintf("Compacted summary of %d earlier messages:\n%s", dropCount, strings.Join(highlights, "\n"))
	compacted := make([]llm.Message, 0, len(recent)+1)
	compacted = append(compacted, llm.Message{
		Role:    "user",
		Content: summaryText,
	})
	compacted = append(compacted, recent...)

	after := c.Estimate("", nil, compacted).History
	return compacted, CompactionResult{
		BeforeTokens:    before,
		AfterTokens:     after,
		DroppedMessages: dropCount,
		Summary:         summaryText,
		KeptMessages:    recent,
	}
}
