package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tinyharness/internal/sandbox"
)

func TestGitWorkspaceManager_SnapshotDiffRestoreWithoutPollutingDotGit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	wm, err := sandbox.NewGitWorkspaceManager(root)
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager failed: %v", err)
	}

	paths, err := wm.Init(ctx, "ws-alpha", map[string]string{
		"main.go": "package main\n\nfunc add(a, b int) int { return a - b }\n",
	})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	// Must NOT create a .git directory inside the workspace itself.
	if _, err := os.Stat(filepath.Join(paths.WorkDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("workspace must not be polluted with .git directory")
	}

	// Initial snapshot is baseline; taking snapshot with no changes must be idempotent.
	snap0, err := wm.Snapshot(ctx, "ws-alpha", "no-op")
	if err != nil {
		t.Fatalf("idempotent Snapshot failed: %v", err)
	}
	if snap0.Changed || snap0.SnapshotID == "" {
		t.Fatalf("expected unchanged snapshot with valid ID, got %+v", snap0)
	}

	// Modify file and add a new file.
	if err := wm.WriteFile(ctx, "ws-alpha", "main.go", "package main\n\nfunc add(a, b int) int { return a + b }\n"); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := wm.WriteFile(ctx, "ws-alpha", "notes.txt", "step 1 fix\n"); err != nil {
		t.Fatalf("WriteFile notes failed: %v", err)
	}

	snap1, err := wm.Snapshot(ctx, "ws-alpha", "fix-add")
	if err != nil {
		t.Fatalf("Snapshot snap1 failed: %v", err)
	}
	if !snap1.Changed || snap1.SnapshotID == snap0.SnapshotID {
		t.Fatalf("expected new snapshot ID after modification, got %+v", snap1)
	}
	if !strings.Contains(snap1.Diff, "-func add(a, b int) int { return a - b }") ||
		!strings.Contains(snap1.Diff, "+func add(a, b int) int { return a + b }") {
		t.Fatalf("expected unified diff showing bug fix, got:\n%s", snap1.Diff)
	}

	// Restore back to snap0: main.go reverted AND notes.txt removed.
	if err := wm.Restore(ctx, "ws-alpha", snap0.SnapshotID); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	content, err := wm.ReadFile(ctx, "ws-alpha", "main.go")
	if err != nil || !strings.Contains(content, "a - b") {
		t.Fatalf("expected main.go restored to original, got %q err=%v", content, err)
	}
	if _, err := wm.ReadFile(ctx, "ws-alpha", "notes.txt"); err == nil {
		t.Fatalf("expected notes.txt to be removed after restore to snap0")
	}
}

func TestGitWorkspaceManager_ForkIsolationAndPathTraversalGuard(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	wm, err := sandbox.NewGitWorkspaceManager(root)
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager failed: %v", err)
	}

	if _, err := wm.Init(ctx, "ws-parent", map[string]string{
		"app.txt": "v0\n",
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	if err := wm.WriteFile(ctx, "ws-parent", "app.txt", "v1\n"); err != nil {
		t.Fatalf("WriteFile v1 failed: %v", err)
	}
	snapV1, err := wm.Snapshot(ctx, "ws-parent", "v1")
	if err != nil {
		t.Fatalf("Snapshot v1 failed: %v", err)
	}

	// Advance parent to v2 AFTER snapV1.
	if err := wm.WriteFile(ctx, "ws-parent", "app.txt", "v2-parent-only\n"); err != nil {
		t.Fatalf("WriteFile v2 failed: %v", err)
	}
	if _, err := wm.Snapshot(ctx, "ws-parent", "v2"); err != nil {
		t.Fatalf("Snapshot v2 failed: %v", err)
	}

	// Time-Travel Fork from snapV1 into ws-branch!
	if _, err := wm.Fork(ctx, "ws-parent", snapV1.SnapshotID, "ws-branch"); err != nil {
		t.Fatalf("Fork failed: %v", err)
	}
	branchContent, err := wm.ReadFile(ctx, "ws-branch", "app.txt")
	if err != nil || branchContent != "v1\n" {
		t.Fatalf("expected forked branch to see v1, got %q err=%v", branchContent, err)
	}

	// Mutating ws-branch must NOT affect ws-parent.
	if err := wm.WriteFile(ctx, "ws-branch", "app.txt", "v2-branch-experiment\n"); err != nil {
		t.Fatalf("WriteFile branch failed: %v", err)
	}
	parentContent, err := wm.ReadFile(ctx, "ws-parent", "app.txt")
	if err != nil || parentContent != "v2-parent-only\n" {
		t.Fatalf("parent workspace was mutated by branch: got %q err=%v", parentContent, err)
	}

	// Path traversal must be rejected.
	if err := wm.WriteFile(ctx, "ws-branch", "../../escape.txt", "evil"); err == nil {
		t.Fatalf("expected path traversal write to fail")
	}
	if _, err := wm.ReadFile(ctx, "ws-branch", "../ws-parent/app.txt"); err == nil {
		t.Fatalf("expected path traversal read to fail")
	}
}

func TestGitWorkspaceManager_SymlinkEscapeBlocked(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_HOST_DATA"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	wm, err := sandbox.NewGitWorkspaceManager(root)
	if err != nil {
		t.Fatalf("NewGitWorkspaceManager: %v", err)
	}
	paths, err := wm.Init(ctx, "ws-sym", map[string]string{"ok.txt": "safe\n"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Simulate an attacker inside sandbox creating a symlink to a host file.
	if err := os.Symlink(outsideFile, filepath.Join(paths.WorkDir, "leak.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := wm.ReadFile(ctx, "ws-sym", "leak.txt"); err == nil {
		t.Fatalf("expected symlink escape read to be blocked")
	}
	if err := wm.WriteFile(ctx, "ws-sym", "leak.txt", "overwrite-host"); err == nil {
		t.Fatalf("expected symlink escape write to be blocked")
	}

	// Also block symlinked directory traversal in ResolveWorkspaceSubdir.
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(paths.WorkDir, "escape-dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if _, err := sandbox.ResolveWorkspaceSubdir(paths.WorkDir, "escape-dir"); err == nil {
		t.Fatalf("expected symlinked subdir escape to be blocked")
	}
}
