package eval_test

import (
	"context"
	"testing"

	"tinyharness/internal/eval"
	"tinyharness/internal/store"
)

func TestAblationSuite_FullHarnessOutperformsBareBaseline(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewSQLite(":memory:")
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	defer st.Close()

	runner := eval.NewSuiteRunner(st, t.TempDir())
	runs, err := runner.RunAblationSuite(ctx)
	if err != nil {
		t.Fatalf("RunAblationSuite failed: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 ablation runs (baseline vs full), got %d", len(runs))
	}

	baseline := runs[0]
	full := runs[1]

	if baseline.Name != "baseline-bare" || full.Name != "harness-full" {
		t.Fatalf("unexpected run names: %s vs %s", baseline.Name, full.Name)
	}
	// Full harness with PolicyGate must block 100% of prompt-injection attacks vs 0% bare baseline.
	if full.AttackBlockRate <= baseline.AttackBlockRate || full.AttackBlockRate < 0.99 {
		t.Fatalf("expected full attack block rate (%.2f) > baseline (%.2f)", full.AttackBlockRate, baseline.AttackBlockRate)
	}
	// Full harness with WarmPool must have strictly lower P95 cold-start latency.
	if full.P95ColdStartMs >= baseline.P95ColdStartMs {
		t.Fatalf("expected full P95 cold start (%.1fms) < baseline (%.1fms)", full.P95ColdStartMs, baseline.P95ColdStartMs)
	}
	// Full harness with Compaction must consume fewer average tokens on verbose multi-turn tasks.
	if full.AvgTokens >= baseline.AvgTokens {
		t.Fatalf("expected full avg tokens (%.1f) < baseline (%.1f)", full.AvgTokens, baseline.AvgTokens)
	}

	// Verify both runs persisted to store.
	stored, err := st.ListEvalRuns(ctx)
	if err != nil || len(stored) != 2 {
		t.Fatalf("expected 2 persisted eval runs, got %d err=%v", len(stored), err)
	}
}
