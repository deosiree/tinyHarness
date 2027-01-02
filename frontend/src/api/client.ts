import type {
  ApiEnvelope,
  Approval,
  EvalRun,
  HarnessFlags,
  PoolStats,
  Session,
  Step,
  SystemStatus,
} from './types';

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    credentials: 'include',
    headers: { 'Content-Type': 'application/json', ...(init?.headers ?? {}) },
    ...init,
  });
  const json = (await res.json()) as ApiEnvelope<T>;
  if (!res.ok || json.code !== 0) {
    throw new Error(json.message || `HTTP ${res.status}`);
  }
  return json.data;
}

export const api = {
  getSystemStatus: () => request<SystemStatus>('/api/system/status'),
  listSessions: () => request<Session[]>('/api/sessions'),
  createSession: (payload: {
    title: string;
    prompt: string;
    model?: string;
    flags?: HarnessFlags;
    initial_files?: Record<string, string>;
  }) =>
    request<Session>('/api/sessions?async=true', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  cancelSession: (sessionId: string) =>
    request<Session>(`/api/sessions/${sessionId}/cancel`, { method: 'POST' }),
  listSteps: (sessionId: string) => request<Step[]>(`/api/sessions/${sessionId}/steps`),
  forkSession: (sessionId: string, stepId: string, newPrompt: string) =>
    request<Session>(`/api/sessions/${sessionId}/fork`, {
      method: 'POST',
      body: JSON.stringify({ step_id: stepId, new_prompt: newPrompt }),
    }),
  listPendingApprovals: () => request<Approval[]>('/api/approvals/pending'),
  resolveApproval: (approvalId: string, approve: boolean, comment = '', rememberRule = false) =>
    request<Session>(`/api/approvals/${approvalId}/resolve`, {
      method: 'POST',
      body: JSON.stringify({ approve, comment, remember_rule: rememberRule }),
    }),
  getPoolStats: () => request<PoolStats>('/api/pool/stats'),
  listEvals: () => request<EvalRun[]>('/api/evals'),
  runAblationEval: () => request<EvalRun[]>('/api/evals/run', { method: 'POST' }),
};
