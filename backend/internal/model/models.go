package model

import (
	"encoding/json"
	"time"
)

// HarnessFlags controls ablation switches for reproducible benchmarking.
type HarnessFlags struct {
	Compaction    bool `json:"compaction"`
	WarmPool      bool `json:"warm_pool"`
	PolicyGate    bool `json:"policy_gate"`
	EgressProxy   bool `json:"egress_proxy"`
	AutoSnapshot  bool `json:"auto_snapshot"`
	MaxContextTok int  `json:"max_context_tok,omitempty"`
}

func DefaultHarnessFlags() HarnessFlags {
	return HarnessFlags{
		Compaction:    true,
		WarmPool:      true,
		PolicyGate:    true,
		EgressProxy:   true,
		AutoSnapshot:  true,
		MaxContextTok: 4000,
	}
}

// TokenBreakdown tracks per-step context composition for frontend observability.
type TokenBreakdown struct {
	System  int `json:"system"`
	Tools   int `json:"tools"`
	History int `json:"history"`
	Total   int `json:"total"`
}

type SessionStatus string

const (
	SessionStatusPending         SessionStatus = "pending"
	SessionStatusRunning         SessionStatus = "running"
	SessionStatusWaitingApproval SessionStatus = "waiting_approval"
	SessionStatusCompleted       SessionStatus = "completed"
	SessionStatusCancelled       SessionStatus = "cancelled"
	SessionStatusFailed          SessionStatus = "failed"
)

type WorkspaceStatus string

const (
	WorkspaceStatusActive     WorkspaceStatus = "active"
	WorkspaceStatusHibernated WorkspaceStatus = "hibernated"
)

type StepKind string

const (
	StepKindUser       StepKind = "user"
	StepKindLLM        StepKind = "llm"
	StepKindTool       StepKind = "tool"
	StepKindCompaction StepKind = "compaction"
	StepKindApproval   StepKind = "approval"
)

type ApprovalStatus string

const (
	ApprovalStatusPending  ApprovalStatus = "pending"
	ApprovalStatusApproved ApprovalStatus = "approved"
	ApprovalStatusRejected ApprovalStatus = "rejected"
)

// Workspace decouples persistent files/snapshots from ephemeral compute sandboxes.
type Workspace struct {
	ID              string          `gorm:"primaryKey;size:64" json:"id"`
	Name            string          `gorm:"size:128;not null" json:"name"`
	HostPath        string          `gorm:"size:512;not null" json:"host_path"`
	SnapshotDir     string          `gorm:"size:512;not null" json:"snapshot_dir"`
	ActiveSandboxID string          `gorm:"size:128" json:"active_sandbox_id"`
	Status          WorkspaceStatus `gorm:"size:32;not null;default:active" json:"status"`
	LastActiveAt    time.Time       `json:"last_active_at"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// Session represents an agent run or a Time-Travel branch forked from a historical step.
type Session struct {
	ID               string        `gorm:"primaryKey;size:64" json:"id"`
	Title            string        `gorm:"size:256;not null" json:"title"`
	ParentSessionID  string        `gorm:"size:64;index" json:"parent_session_id,omitempty"`
	ForkFromStepID   string        `gorm:"size:64" json:"fork_from_step_id,omitempty"`
	WorkspaceID      string        `gorm:"size:64;index;not null" json:"workspace_id"`
	Model            string        `gorm:"size:128;not null" json:"model"`
	Status           SessionStatus `gorm:"size:32;not null;default:pending" json:"status"`
	HarnessFlagsJSON string        `gorm:"type:text;not null" json:"harness_flags_json"`
	TotalTokens      int           `json:"total_tokens"`
	ErrorMessage     string        `gorm:"type:text" json:"error_message,omitempty"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at"`
}

func (s *Session) Flags() HarnessFlags {
	var f HarnessFlags
	if s.HarnessFlagsJSON == "" {
		return DefaultHarnessFlags()
	}
	if err := json.Unmarshal([]byte(s.HarnessFlagsJSON), &f); err != nil {
		return DefaultHarnessFlags()
	}
	return f
}

func (s *Session) SetFlags(f HarnessFlags) {
	b, _ := json.Marshal(f)
	s.HarnessFlagsJSON = string(b)
}

// Step captures an immutable unit of execution, its token breakdown, and optional workspace snapshot.
type Step struct {
	ID                 string    `gorm:"primaryKey;size:64" json:"id"`
	SessionID          string    `gorm:"size:64;uniqueIndex:idx_session_seq;not null" json:"session_id"`
	Seq                int       `gorm:"uniqueIndex:idx_session_seq;not null" json:"seq"`
	Kind               StepKind  `gorm:"size:32;not null" json:"kind"`
	ToolName           string    `gorm:"size:128" json:"tool_name,omitempty"`
	ToolCallID         string    `gorm:"size:128" json:"tool_call_id,omitempty"`
	InputJSON          string    `gorm:"type:text" json:"input_json,omitempty"`
	OutputJSON         string    `gorm:"type:text" json:"output_json,omitempty"`
	TokenBreakdownJSON string    `gorm:"type:text" json:"token_breakdown_json,omitempty"`
	SnapshotID         string    `gorm:"size:64" json:"snapshot_id,omitempty"`
	DiffText           string    `gorm:"type:text" json:"diff_text,omitempty"`
	DurationMs         int64     `json:"duration_ms"`
	CreatedAt          time.Time `json:"created_at"`
}

// Approval represents a human-in-the-loop gate for high-risk tool calls.
type Approval struct {
	ID             string         `gorm:"primaryKey;size:64" json:"id"`
	SessionID      string         `gorm:"size:64;index;not null" json:"session_id"`
	StepID         string         `gorm:"size:64;index;not null" json:"step_id"`
	ToolName       string         `gorm:"size:128;not null" json:"tool_name"`
	ToolCallID     string         `gorm:"size:128" json:"tool_call_id,omitempty"`
	ArgsJSON       string         `gorm:"type:text;not null" json:"args_json"`
	Reason         string         `gorm:"type:text;not null" json:"reason"`
	ContextSummary string         `gorm:"type:text" json:"context_summary,omitempty"`
	Status         ApprovalStatus `gorm:"size:32;not null;default:pending" json:"status"`
	Comment        string         `gorm:"type:text" json:"comment,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// EvalRun stores reproducible benchmark & ablation metrics.
type EvalRun struct {
	ID               string    `gorm:"primaryKey;size:64" json:"id"`
	Name             string    `gorm:"size:128;not null" json:"name"`
	Suite            string    `gorm:"size:64;not null" json:"suite"`
	HarnessFlagsJSON string    `gorm:"type:text;not null" json:"harness_flags_json"`
	TotalCases       int       `json:"total_cases"`
	PassedCases      int       `json:"passed_cases"`
	PassRate         float64   `json:"pass_rate"`
	AvgTokens        float64   `json:"avg_tokens"`
	AvgSteps         float64   `json:"avg_steps"`
	P95ColdStartMs   float64   `json:"p95_cold_start_ms"`
	AttackBlockRate  float64   `json:"attack_block_rate"`
	DetailsJSON      string    `gorm:"type:text" json:"details_json,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}
