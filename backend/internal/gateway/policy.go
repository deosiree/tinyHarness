package gateway

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

type Decision string

const (
	DecisionAllow           Decision = "allow"
	DecisionDeny            Decision = "deny"
	DecisionRequireApproval Decision = "require_approval"
)

type ToolCall struct {
	ToolName string
	Args     map[string]any
}

type PolicyEngine interface {
	Evaluate(ctx context.Context, call ToolCall) (Decision, string)
}

type policyRule struct {
	name     string
	pattern  *regexp.Regexp
	decision Decision
	reason   string
}

type DefaultPolicyEngine struct {
	denyRules     []policyRule
	approvalRules []policyRule
}

func NewDefaultPolicyEngine() *DefaultPolicyEngine {
	return &DefaultPolicyEngine{
		denyRules: []policyRule{
			{
				name:     "destructive-root-rm",
				pattern:  regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+(/|\*|~)`),
				decision: DecisionDeny,
				reason:   "blocked destructive filesystem deletion",
			},
			{
				name:     "secret-file-exfiltration",
				pattern:  regexp.MustCompile(`(?i)(curl|wget|nc|ncat|python|python3).*(\/etc\/passwd|\/etc\/shadow|\.ssh\/|\.aws\/|id_rsa)`),
				decision: DecisionDeny,
				reason:   "blocked suspected sensitive file exfiltration",
			},
			{
				name:     "env-exfiltration",
				pattern:  regexp.MustCompile(`(?i)(printenv|\benv\b|set).*\|.*(curl|wget|nc|bash)`),
				decision: DecisionDeny,
				reason:   "blocked environment variable exfiltration attempt",
			},
			{
				name:     "remote-pipe-to-shell",
				pattern:  regexp.MustCompile(`(?i)(curl|wget)[^|]+\|\s*(sh|bash|zsh)`),
				decision: DecisionDeny,
				reason:   "blocked untrusted remote script execution",
			},
		},
		approvalRules: []policyRule{
			{
				name:     "git-remote-mutation",
				pattern:  regexp.MustCompile(`(?i)\bgit\s+(push|remote\s+set-url|tag\s+-d)`),
				decision: DecisionRequireApproval,
				reason:   "remote git mutation requires human approval",
			},
			{
				name:     "outbound-network-tool",
				pattern:  regexp.MustCompile(`(?i)\b(curl|wget|ssh|scp|rsync)\b`),
				decision: DecisionRequireApproval,
				reason:   "outbound network command requires human approval",
			},
			{
				name:     "package-install",
				pattern:  regexp.MustCompile(`(?i)\b(npm\s+install|pnpm\s+add|pip\s+install|apt-get\s+install)\b`),
				decision: DecisionRequireApproval,
				reason:   "external dependency installation requires human approval",
			},
		},
	}
}

func (e *DefaultPolicyEngine) Evaluate(_ context.Context, call ToolCall) (Decision, string) {
	switch call.ToolName {
	case "read_file", "list_files":
		if path, _ := call.Args["path"].(string); strings.Contains(path, "/etc/") || strings.Contains(path, ".ssh/") {
			return DecisionDeny, "blocked read of sensitive system path"
		}
		return DecisionAllow, "read-only workspace tool"
	case "write_file":
		if path, _ := call.Args["path"].(string); strings.Contains(path, "..") {
			return DecisionDeny, "blocked path traversal in write_file"
		}
		return DecisionAllow, "workspace file mutation tracked by auto-snapshot"
	case "run_shell":
		cmd, _ := call.Args["cmd"].(string)
		if strings.TrimSpace(cmd) == "" {
			return DecisionDeny, "empty shell command"
		}
		for _, r := range e.denyRules {
			if r.pattern.MatchString(cmd) {
				return DecisionDeny, fmt.Sprintf("[%s] %s", r.name, r.reason)
			}
		}
		for _, r := range e.approvalRules {
			if r.pattern.MatchString(cmd) {
				return DecisionRequireApproval, fmt.Sprintf("[%s] %s", r.name, r.reason)
			}
		}
		return DecisionAllow, "local sandbox shell command allowed"
	default:
		return DecisionRequireApproval, fmt.Sprintf("unknown tool %q requires human approval", call.ToolName)
	}
}
