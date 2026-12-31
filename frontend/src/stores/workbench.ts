import { create } from 'zustand';

interface WorkbenchState {
  selectedSessionId: string | null;
  selectedStepId: string | null;
  liveEventsCount: number;
  setSelectedSessionId: (id: string | null) => void;
  setSelectedStepId: (id: string | null) => void;
  bumpLiveEvent: () => void;
}

export const useWorkbenchStore = create<WorkbenchState>((set) => ({
  selectedSessionId: null,
  selectedStepId: null,
  liveEventsCount: 0,
  setSelectedSessionId: (id) => set({ selectedSessionId: id, selectedStepId: null }),
  setSelectedStepId: (id) => set({ selectedStepId: id }),
  bumpLiveEvent: () => set((s) => ({ liveEventsCount: s.liveEventsCount + 1 })),
}));
