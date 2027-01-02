import { useState } from 'react';
import {
  Activity,
  AlertTriangle,
  Cpu,
  GitBranch,
  Layers,
  Play,
  ShieldAlert,
  ShieldCheck,
  Square,
  Terminal,
} from 'lucide-react';
import type {
  Approval,
  EvalRun,
  PoolStats,
  Session,
  Step,
  SystemStatus,
  TokenBreakdown,
} from '../../api/types';

export interface WorkbenchViewProps {
  sessions: Session[];
  selectedSessionId: string | null;
  onSelectSession: (id: string) => void;
  steps: Step[];
  pendingApprovals: Approval[];
  evalRuns: EvalRun[];
  poolStats: PoolStats | null;
  systemStatus?: SystemStatus | null;
  onCreateSession: (title: string, prompt: string) => void;
  onCancelSession?: (sessionId: string) => void;
  onForkStep: (sessionId: string, stepId: string) => void;
  onResolveApproval: (approvalId: string, approve: boolean, rememberRule?: boolean) => void;
  onRunEval: () => void;
  isBusy: boolean;
}

function parseTokenBreakdown(raw?: string): TokenBreakdown | null {
  if (!raw) return null;
  try {
    return JSON.parse(raw) as TokenBreakdown;
  } catch {
    return null;
  }
}

export function WorkbenchView({
  sessions,
  selectedSessionId,
  onSelectSession,
  steps,
  pendingApprovals,
  evalRuns,
  poolStats,
  systemStatus,
  onCreateSession,
  onCancelSession,
  onForkStep,
  onResolveApproval,
  onRunEval,
  isBusy,
}: WorkbenchViewProps) {
  const [title, setTitle] = useState('Fix Add() bug in sandbox');
  const [prompt, setPrompt] = useState('Inspect workspace, fix Add() in main.go, and verify');
  const [rememberRule, setRememberRule] = useState(true);

  const selectedSession = sessions.find((s) => s.id === selectedSessionId) ?? null;
  const latestBreakdown = [...steps]
    .reverse()
    .map((s) => parseTokenBreakdown(s.token_breakdown_json))
    .find((b): b is TokenBreakdown => b !== null);

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!prompt.trim()) return;
    onCreateSession(title.trim() || 'Agent Session', prompt.trim());
  };

  return (
    <div className="th-shell">
      <header className="th-header">
        <div className="th-brand">
          <Terminal size={18} />
          <h1>tinyHarness</h1>
          <span className="th-badge">
            {systemStatus ? `${systemStatus.sandbox_driver} · ${systemStatus.llm_mode}` : 'Go + React Control Plane'}
          </span>
        </div>
        <div className="th-pool-bar">
          <span>
            <Cpu size={14} /> Warm Pool: <strong>{poolStats?.WarmReady ?? 0}</strong> ready
          </span>
          <span>Hits: <strong>{poolStats?.WarmHits ?? 0}</strong></span>
          <span>Hibernations: <strong>{poolStats?.Hibernations ?? 0}</strong></span>
          {systemStatus && (
            <span>
              Egress: <strong>{systemStatus.egress_metrics.allowed}</strong> ok /{' '}
              <strong>{systemStatus.egress_metrics.blocked}</strong> blocked /{' '}
              <strong>{systemStatus.egress_metrics.injected}</strong> injected
            </span>
          )}
        </div>
      </header>

      {systemStatus?.security_warning && (
        <div className="th-warning-banner" role="alert">
          <ShieldAlert size={14} />
          <span>{systemStatus.security_warning}</span>
        </div>
      )}

      <div className="th-grid">
        {/* Left Pane: New Session + Human Approval Gate + Session/Branch Lineage */}
        <aside className="th-panel">
          <section className="th-card">
            <h2 className="th-section-title">
              <Play size={14} /> 新建沙箱会话
            </h2>
            <form onSubmit={handleSubmit} className="th-form">
              <input
                aria-label="Session title"
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                placeholder="任务标题"
              />
              <textarea
                aria-label="Session prompt"
                rows={3}
                value={prompt}
                onChange={(e) => setPrompt(e.target.value)}
                placeholder="输入指令（包含 push 可触发审批网关）"
              />
              <button type="submit" className="th-btn-primary" disabled={isBusy}>
                {isBusy ? '提交中…' : '启动 Agent Harness'}
              </button>
            </form>
          </section>

          {pendingApprovals.length > 0 && (
            <section className="th-card th-approval-card">
              <h2 className="th-section-title">
                <AlertTriangle size={14} /> 待人工审批 ({pendingApprovals.length})
              </h2>
              {pendingApprovals.map((ap) => (
                <div key={ap.id} className="th-approval-item">
                  <div className="th-mono th-approval-tool">{ap.tool_name}</div>
                  <code className="th-code-inline">{ap.args_json}</code>
                  <p className="th-muted">{ap.reason}</p>
                  {ap.context_summary && (
                    <p className="th-handoff-summary">{ap.context_summary}</p>
                  )}
                  <label className="th-checkbox-row">
                    <input
                      type="checkbox"
                      checked={rememberRule}
                      onChange={(e) => setRememberRule(e.target.checked)}
                    />
                    <span>本会话记住此策略（形成反馈闭环）</span>
                  </label>
                  <div className="th-btn-row">
                    <button
                      type="button"
                      className="th-btn-approve"
                      onClick={() => onResolveApproval(ap.id, true, rememberRule)}
                    >
                      批准执行
                    </button>
                    <button
                      type="button"
                      className="th-btn-reject"
                      onClick={() => onResolveApproval(ap.id, false, rememberRule)}
                    >
                      拒绝
                    </button>
                  </div>
                </div>
              ))}
            </section>
          )}

          <section className="th-card">
            <h2 className="th-section-title">
              <GitBranch size={14} /> 会话与 Time-Travel 分支树
            </h2>
            <ul className="th-session-list">
              {sessions.map((s) => (
                <li
                  key={s.id}
                  className={`th-session-item ${s.id === selectedSessionId ? 'active' : ''} ${
                    s.parent_session_id ? 'is-fork' : ''
                  }`}
                  onClick={() => onSelectSession(s.id)}
                >
                  <div className="th-session-top">
                    <span className="th-session-title">{s.title}</span>
                    <span className={`th-status th-status-${s.status}`}>{s.status}</span>
                  </div>
                  <div className="th-session-meta">
                    <span>{s.total_tokens} tok</span>
                    {s.parent_session_id && <span>↳ forked from {s.parent_session_id}</span>}
                  </div>
                </li>
              ))}
              {sessions.length === 0 && <li className="th-muted">暂无会话，点击上方启动示例任务。</li>}
            </ul>
          </section>
        </aside>

        {/* Center Pane: Execution Trace Timeline + Unified Diff + Cancel + Time-Travel Fork */}
        <main className="th-panel th-timeline">
          <div className="th-eval-head">
            <h2 className="th-section-title">
              <Activity size={14} /> 执行轨迹（Trace Timeline &amp; Snapshot Diff）
            </h2>
            {selectedSession &&
              (selectedSession.status === 'running' || selectedSession.status === 'waiting_approval') &&
              onCancelSession && (
                <button
                  type="button"
                  className="th-btn-reject"
                  onClick={() => onCancelSession(selectedSession.id)}
                >
                  <Square size={11} /> 中断运行
                </button>
              )}
          </div>
          <div className="th-steps">
            {steps.map((st) => (
              <article key={st.id} className={`th-step th-step-${st.kind}`}>
                <header className="th-step-head">
                  <div className="th-step-label">
                    <span className="th-seq">#{st.seq}</span>
                    <strong>{st.tool_name ? `${st.kind}: ${st.tool_name}` : st.kind}</strong>
                    {st.snapshot_id && <span className="th-snap-tag">snap:{st.snapshot_id}</span>}
                  </div>
                  <div className="th-step-actions">
                    <span className="th-muted">{st.duration_ms}ms</span>
                    {selectedSessionId && (
                      <button
                        type="button"
                        className="th-btn-fork"
                        onClick={() => onForkStep(selectedSessionId, st.id)}
                      >
                        <GitBranch size={12} /> Fork
                      </button>
                    )}
                  </div>
                </header>

                {st.input_json && <pre className="th-pre">{st.input_json}</pre>}
                {st.output_json && <pre className="th-pre th-pre-out">{st.output_json}</pre>}

                {st.diff_text && (
                  <div className="th-diff-box">
                    <div className="th-diff-title">Workspace Unified Diff</div>
                    <pre className="th-diff">
                      {st.diff_text.split('\n').map((line, i) => {
                        const cls = line.startsWith('+')
                          ? 'diff-add'
                          : line.startsWith('-')
                          ? 'diff-del'
                          : '';
                        return (
                          <span key={i} className={cls}>
                            {line}
                            {'\n'}
                          </span>
                        );
                      })}
                    </pre>
                  </div>
                )}
              </article>
            ))}
            {steps.length === 0 && <div className="th-muted">选择一个会话查看执行轨迹与文件快照。</div>}
          </div>
        </main>

        {/* Right Pane: Context Budget Breakdown + Ablation Eval Comparison */}
        <aside className="th-panel">
          <section className="th-card">
            <h2 className="th-section-title">
              <Layers size={14} /> Context Token 透视
            </h2>
            {latestBreakdown ? (
              <div className="th-token-box">
                <div className="th-token-bar">
                  <div
                    className="seg-sys"
                    style={{ width: `${(latestBreakdown.system / Math.max(latestBreakdown.total, 1)) * 100}%` }}
                  />
                  <div
                    className="seg-tools"
                    style={{ width: `${(latestBreakdown.tools / Math.max(latestBreakdown.total, 1)) * 100}%` }}
                  />
                  <div
                    className="seg-hist"
                    style={{ width: `${(latestBreakdown.history / Math.max(latestBreakdown.total, 1)) * 100}%` }}
                  />
                </div>
                <div className="th-token-legend">
                  <span>System: {latestBreakdown.system}</span>
                  <span>Tools: {latestBreakdown.tools}</span>
                  <span>History: {latestBreakdown.history}</span>
                  <strong>Total: {latestBreakdown.total}</strong>
                </div>
              </div>
            ) : (
              <p className="th-muted">等待上下文统计数据…</p>
            )}
          </section>

          <section className="th-card">
            <div className="th-eval-head">
              <h2 className="th-section-title">
                <ShieldCheck size={14} /> 消融实验对比（Ablation）
              </h2>
              <button type="button" className="th-btn-secondary" onClick={onRunEval} disabled={isBusy}>
                运行消融评测
              </button>
            </div>
            <div className="th-eval-list">
              {evalRuns.map((ev) => (
                <div key={ev.id} className="th-eval-item">
                  <div className="th-eval-top">
                    <strong>{ev.name}</strong>
                    <span className="th-badge">{Math.round(ev.pass_rate * 100)}% pass</span>
                  </div>
                  <div className="th-eval-metrics">
                    <span>Avg Tok: {Math.round(ev.avg_tokens)}</span>
                    <span>P95 Cold: {ev.p95_cold_start_ms.toFixed(2)}ms</span>
                    <span>Block: {Math.round(ev.attack_block_rate * 100)}%</span>
                  </div>
                </div>
              ))}
              {evalRuns.length === 0 && (
                <p className="th-muted">点击“运行消融评测”对比裸基线 vs Full Harness。</p>
              )}
            </div>
          </section>
        </aside>
      </div>
    </div>
  );
}
