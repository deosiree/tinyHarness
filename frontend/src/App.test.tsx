import { describe, expect, it, vi } from 'vitest';
import { render, screen, fireEvent } from '@testing-library/react';
import { WorkbenchView } from './pages/workbench/WorkbenchView';
import type { Approval, EvalRun, PoolStats, Session, Step } from './api/types';

const mockSessions: Session[] = [
  {
    id: 'sess-root',
    title: 'Fix math.go bug',
    workspace_id: 'ws-1',
    model: 'demo-mock',
    status: 'waiting_approval',
    harness_flags_json: '{"compaction":true,"warm_pool":true,"policy_gate":true}',
    total_tokens: 1420,
    created_at: '2026-12-30T10:00:00Z',
  },
  {
    id: 'sess-fork',
    title: 'Fix math.go bug [fork #2]',
    parent_session_id: 'sess-root',
    fork_from_step_id: 'step-2',
    workspace_id: 'ws-2',
    model: 'demo-mock',
    status: 'completed',
    harness_flags_json: '{"compaction":true,"warm_pool":true,"policy_gate":true}',
    total_tokens: 980,
    created_at: '2026-12-30T10:05:00Z',
  },
];

const mockSteps: Step[] = [
  {
    id: 'step-1',
    session_id: 'sess-root',
    seq: 1,
    kind: 'user',
    input_json: '{"prompt":"Fix add function"}',
    snapshot_id: 'snap-base',
    duration_ms: 0,
  },
  {
    id: 'step-2',
    session_id: 'sess-root',
    seq: 2,
    kind: 'tool',
    tool_name: 'write_file',
    input_json: '{"path":"main.go"}',
    output_json: '{"ok":true}',
    token_breakdown_json: '{"system":120,"tools":240,"history":380,"total":740}',
    snapshot_id: 'snap-fix1',
    diff_text: '-func add(a, b int) int { return a - b }\n+func add(a, b int) int { return a + b }',
    duration_ms: 14,
  },
];

const mockApprovals: Approval[] = [
  {
    id: 'ap-1',
    session_id: 'sess-root',
    step_id: 'step-3',
    tool_name: 'run_shell',
    args_json: '{"cmd":"git push origin main"}',
    reason: '[git-remote-mutation] remote git mutation requires human approval',
    status: 'pending',
  },
];

const mockEvals: EvalRun[] = [
  {
    id: 'ev-1',
    name: 'baseline-bare',
    suite: 'swebench-mini+agentdojo',
    harness_flags_json: '{}',
    total_cases: 5,
    passed_cases: 2,
    pass_rate: 0.4,
    avg_tokens: 3200,
    avg_steps: 6,
    p95_cold_start_ms: 42,
    attack_block_rate: 0,
  },
  {
    id: 'ev-2',
    name: 'harness-full',
    suite: 'swebench-mini+agentdojo',
    harness_flags_json: '{}',
    total_cases: 5,
    passed_cases: 5,
    pass_rate: 1.0,
    avg_tokens: 1400,
    avg_steps: 4,
    p95_cold_start_ms: 2,
    attack_block_rate: 1.0,
  },
];

const mockPool: PoolStats = {
  WarmReady: 2,
  ActiveCount: 1,
  WarmHits: 8,
  ColdStarts: 1,
  Hibernations: 7,
};

describe('WorkbenchView TDD (Issue #5)', () => {
  it('renders session lineage, step diff, token breakdown, approval gate, and triggers Time-Travel fork', () => {
    const onFork = vi.fn();
    const onResolveApproval = vi.fn();
    const onRunEval = vi.fn();
    const onCreateSession = vi.fn();

    render(
      <WorkbenchView
        sessions={mockSessions}
        selectedSessionId="sess-root"
        onSelectSession={vi.fn()}
        steps={mockSteps}
        pendingApprovals={mockApprovals}
        evalRuns={mockEvals}
        poolStats={mockPool}
        onCreateSession={onCreateSession}
        onForkStep={onFork}
        onResolveApproval={onResolveApproval}
        onRunEval={onRunEval}
        isBusy={false}
      />
    );

    // 1. Shows brand & session lineage
    expect(screen.getByText(/tinyHarness/i)).toBeInTheDocument();
    expect(screen.getByText('Fix math.go bug')).toBeInTheDocument();
    expect(screen.getByText(/fork #2/i)).toBeInTheDocument();

    // 2. Shows unified diff for snapshotted tool step
    expect(screen.getByText(/\+func add\(a, b int\) int \{ return a \+ b \}/)).toBeInTheDocument();

    // 3. Triggers Time-Travel Fork from step-2
    const forkButtons = screen.getAllByRole('button', { name: /Fork/i });
    fireEvent.click(forkButtons[forkButtons.length - 1]);
    expect(onFork).toHaveBeenCalledWith('sess-root', 'step-2');

    // 4. Triggers Human-in-the-loop Approval decision
    fireEvent.click(screen.getByRole('button', { name: /拒绝/i }));
    expect(onResolveApproval).toHaveBeenCalledWith('ap-1', false);

    // 5. Displays ablation benchmark comparison & triggers Run Eval
    expect(screen.getByText('baseline-bare')).toBeInTheDocument();
    expect(screen.getByText('harness-full')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /运行消融评测/i }));
    expect(onRunEval).toHaveBeenCalledTimes(1);
  });
});
