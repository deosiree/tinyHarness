export interface TokenBreakdown {
  system: number;
  tools: number;
  history: number;
  total: number;
}

export interface HarnessFlags {
  compaction: boolean;
  warm_pool: boolean;
  policy_gate: boolean;
  egress_proxy: boolean;
  auto_snapshot: boolean;
  max_context_tok?: number;
}

export interface Session {
  id: string;
  title: string;
  parent_session_id?: string;
  fork_from_step_id?: string;
  workspace_id: string;
  model: string;
  status: 'pending' | 'running' | 'waiting_approval' | 'completed' | 'cancelled' | 'failed';
  harness_flags_json: string;
  total_tokens: number;
  error_message?: string;
  created_at?: string;
}

export interface Step {
  id: string;
  session_id: string;
  seq: number;
  kind: 'user' | 'llm' | 'tool' | 'compaction' | 'approval';
  tool_name?: string;
  input_json?: string;
  output_json?: string;
  token_breakdown_json?: string;
  snapshot_id?: string;
  diff_text?: string;
  duration_ms: number;
}

export interface Approval {
  id: string;
  session_id: string;
  step_id: string;
  tool_name: string;
  args_json: string;
  reason: string;
  context_summary?: string;
  status: 'pending' | 'approved' | 'rejected';
  comment?: string;
}

export interface EvalRun {
  id: string;
  name: string;
  suite: string;
  harness_flags_json: string;
  total_cases: number;
  passed_cases: number;
  pass_rate: number;
  avg_tokens: number;
  avg_steps: number;
  p95_cold_start_ms: number;
  attack_block_rate: number;
}

export interface PoolStats {
  WarmReady: number;
  ActiveCount: number;
  WarmHits: number;
  ColdStarts: number;
  Hibernations: number;
}

export interface SystemStatus {
  sandbox_driver: string;
  security_warning?: string;
  llm_mode: string;
  allowed_hosts: string[];
  idle_ttl_sec: number;
  auth_enabled: boolean;
  egress_metrics: {
    allowed: number;
    blocked: number;
    injected: number;
  };
  pool_stats: PoolStats;
}

export interface ApiEnvelope<T> {
  code: number;
  message: string;
  data: T;
}
