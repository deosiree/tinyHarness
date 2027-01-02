import { useEffect } from 'react';
import { QueryClient, QueryClientProvider, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from './api/client';
import { useWorkbenchStore } from './stores/workbench';
import { WorkbenchView } from './pages/workbench/WorkbenchView';

const queryClient = new QueryClient();

function WorkbenchContainer() {
  const qc = useQueryClient();
  const { selectedSessionId, setSelectedSessionId, bumpLiveEvent } = useWorkbenchStore();

  const statusQ = useQuery({ queryKey: ['system-status'], queryFn: api.getSystemStatus, refetchInterval: 5000 });
  const sessionsQ = useQuery({ queryKey: ['sessions'], queryFn: api.listSessions });
  const activeSessionId = selectedSessionId ?? sessionsQ.data?.[0]?.id ?? null;

  const stepsQ = useQuery({
    queryKey: ['steps', activeSessionId],
    queryFn: () => api.listSteps(activeSessionId!),
    enabled: Boolean(activeSessionId),
  });
  const approvalsQ = useQuery({ queryKey: ['approvals'], queryFn: api.listPendingApprovals });
  const poolQ = useQuery({ queryKey: ['pool'], queryFn: api.getPoolStats, refetchInterval: 5000 });
  const evalsQ = useQuery({ queryKey: ['evals'], queryFn: api.listEvals });

  useEffect(() => {
    if (!activeSessionId || typeof EventSource === 'undefined') return;
    const es = new EventSource(`/api/sessions/${activeSessionId}/events`);
    const refresh = () => {
      bumpLiveEvent();
      void qc.invalidateQueries({ queryKey: ['steps', activeSessionId] });
      void qc.invalidateQueries({ queryKey: ['sessions'] });
      void qc.invalidateQueries({ queryKey: ['approvals'] });
      void qc.invalidateQueries({ queryKey: ['pool'] });
      void qc.invalidateQueries({ queryKey: ['system-status'] });
    };
    es.addEventListener('step_recorded', refresh);
    es.addEventListener('approval_required', refresh);
    es.addEventListener('approval_resolved', refresh);
    es.addEventListener('run_cancelled', refresh);
    es.addEventListener('run_finished', refresh);
    return () => es.close();
  }, [activeSessionId, bumpLiveEvent, qc]);

  const createMut = useMutation({
    mutationFn: ({ title, prompt }: { title: string; prompt: string }) =>
      api.createSession({
        title,
        prompt,
        initial_files: {
          'main.go': 'package main\n\nfunc Add(a, b int) int { return a - b }\n',
        },
      }),
    onSuccess: (sess) => {
      setSelectedSessionId(sess.id);
      void qc.invalidateQueries({ queryKey: ['sessions'] });
      void qc.invalidateQueries({ queryKey: ['steps', sess.id] });
      void qc.invalidateQueries({ queryKey: ['approvals'] });
      void qc.invalidateQueries({ queryKey: ['pool'] });
    },
  });

  const cancelMut = useMutation({
    mutationFn: (sessionId: string) => api.cancelSession(sessionId),
    onSuccess: (sess) => {
      void qc.invalidateQueries({ queryKey: ['sessions'] });
      void qc.invalidateQueries({ queryKey: ['steps', sess.id] });
      void qc.invalidateQueries({ queryKey: ['approvals'] });
    },
  });

  const forkMut = useMutation({
    mutationFn: ({ sessionId, stepId }: { sessionId: string; stepId: string }) =>
      api.forkSession(sessionId, stepId, 'Try an alternative fix on this Time-Travel branch'),
    onSuccess: (forked) => {
      setSelectedSessionId(forked.id);
      void qc.invalidateQueries({ queryKey: ['sessions'] });
      void qc.invalidateQueries({ queryKey: ['steps', forked.id] });
    },
  });

  const approveMut = useMutation({
    mutationFn: ({
      approvalId,
      approve,
      rememberRule,
    }: {
      approvalId: string;
      approve: boolean;
      rememberRule?: boolean;
    }) =>
      api.resolveApproval(
        approvalId,
        approve,
        approve ? 'approved in workbench' : 'rejected in workbench',
        Boolean(rememberRule),
      ),
    onSuccess: (sess) => {
      void qc.invalidateQueries({ queryKey: ['sessions'] });
      void qc.invalidateQueries({ queryKey: ['steps', sess.id] });
      void qc.invalidateQueries({ queryKey: ['approvals'] });
    },
  });

  const evalMut = useMutation({
    mutationFn: api.runAblationEval,
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['evals'] });
    },
  });

  return (
    <WorkbenchView
      sessions={sessionsQ.data ?? []}
      selectedSessionId={activeSessionId}
      onSelectSession={setSelectedSessionId}
      steps={stepsQ.data ?? []}
      pendingApprovals={approvalsQ.data ?? []}
      evalRuns={evalsQ.data ?? []}
      poolStats={poolQ.data ?? statusQ.data?.pool_stats ?? null}
      systemStatus={statusQ.data ?? null}
      onCreateSession={(title, prompt) => createMut.mutate({ title, prompt })}
      onCancelSession={(sessionId) => cancelMut.mutate(sessionId)}
      onForkStep={(sessionId, stepId) => forkMut.mutate({ sessionId, stepId })}
      onResolveApproval={(approvalId, approve, rememberRule) =>
        approveMut.mutate({ approvalId, approve, rememberRule })
      }
      onRunEval={() => evalMut.mutate()}
      isBusy={
        createMut.isPending ||
        cancelMut.isPending ||
        forkMut.isPending ||
        approveMut.isPending ||
        evalMut.isPending
      }
    />
  );
}

export function App() {
  return (
    <QueryClientProvider client={queryClient}>
      <WorkbenchContainer />
    </QueryClientProvider>
  );
}
