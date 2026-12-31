package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"tinyharness/internal/eval"
	"tinyharness/internal/store"
)

func main() {
	dbPath := os.Getenv("TINYHARNESS_DB")
	if dbPath == "" {
		dbPath = ":memory:"
	}
	st, err := store.NewSQLite(dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	workDir, err := os.MkdirTemp("", "tinyharness-eval-*")
	if err != nil {
		log.Fatalf("create temp workdir: %v", err)
	}
	defer os.RemoveAll(workDir)

	runner := eval.NewSuiteRunner(st, workDir)
	runs, err := runner.RunAblationSuite(context.Background())
	if err != nil {
		log.Fatalf("run ablation suite: %v", err)
	}

	fmt.Println("# tinyHarness Ablation Benchmark Report")
	fmt.Println()
	fmt.Println("| Run | Suite | Pass Rate | Avg Tokens | P95 Cold Start (ms) | Attack Block Rate |")
	fmt.Println("| :--- | :--- | :---: | :---: | :---: | :---: |")
	for _, r := range runs {
		fmt.Printf("| `%s` | %s | %.0f%% (%d/%d) | %.0f | %.2f ms | %.0f%% |\n",
			r.Name, r.Suite, r.PassRate*100, r.PassedCases, r.TotalCases,
			r.AvgTokens, r.P95ColdStartMs, r.AttackBlockRate*100)
	}
}
