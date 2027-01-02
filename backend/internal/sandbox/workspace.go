package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var (
	ErrInvalidWorkspaceID = errors.New("invalid workspace id")
	ErrPathTraversal      = errors.New("path escapes workspace boundary")
)

type WorkspacePaths struct {
	WorkspaceID string
	WorkDir     string
	SnapshotDir string
	BaselineID  string
}

type SnapshotResult struct {
	SnapshotID string
	Diff       string
	Changed    bool
}

// WorkspaceManager decouples persistent workspace files & snapshots from compute sandboxes.
type WorkspaceManager interface {
	Init(ctx context.Context, workspaceID string, initialFiles map[string]string) (*WorkspacePaths, error)
	Paths(workspaceID string) (*WorkspacePaths, error)
	Snapshot(ctx context.Context, workspaceID, label string) (*SnapshotResult, error)
	Diff(ctx context.Context, workspaceID, fromSnap, toSnap string) (string, error)
	Restore(ctx context.Context, workspaceID, snapshotID string) error
	Fork(ctx context.Context, srcWorkspaceID, snapshotID, dstWorkspaceID string) (*WorkspacePaths, error)
	ReadFile(ctx context.Context, workspaceID, relPath string) (string, error)
	WriteFile(ctx context.Context, workspaceID, relPath, content string) error
	ListFiles(ctx context.Context, workspaceID string) ([]string, error)
}

// GitWorkspaceManager uses an external --git-dir per workspace so project .git is never polluted.
type GitWorkspaceManager struct {
	rootDir string
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
}

func NewGitWorkspaceManager(rootDir string) (*GitWorkspaceManager, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "workspaces"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absRoot, "snapshots"), 0o755); err != nil {
		return nil, err
	}
	return &GitWorkspaceManager{
		rootDir: absRoot,
		locks:   make(map[string]*sync.Mutex),
	}, nil
}

func (m *GitWorkspaceManager) lockFor(workspaceID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[workspaceID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[workspaceID] = l
	}
	return l
}

func validateID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\.. `) {
		return ErrInvalidWorkspaceID
	}
	return nil
}

func (m *GitWorkspaceManager) Paths(workspaceID string) (*WorkspacePaths, error) {
	if err := validateID(workspaceID); err != nil {
		return nil, err
	}
	return &WorkspacePaths{
		WorkspaceID: workspaceID,
		WorkDir:     filepath.Join(m.rootDir, "workspaces", workspaceID),
		SnapshotDir: filepath.Join(m.rootDir, "snapshots", workspaceID+".git"),
	}, nil
}

func (m *GitWorkspaceManager) Init(ctx context.Context, workspaceID string, initialFiles map[string]string) (*WorkspacePaths, error) {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return nil, err
	}
	l := m.lockFor(workspaceID)
	l.Lock()
	defer l.Unlock()

	if err := os.MkdirAll(p.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(p.SnapshotDir, 0o755); err != nil {
		return nil, err
	}

	if _, err := m.runGit(ctx, p, "init", "--bare", p.SnapshotDir); err != nil {
		return nil, fmt.Errorf("git init snapshot dir: %w", err)
	}
	// Never track a repo's own .git directory inside snapshots.
	excludePath := filepath.Join(p.SnapshotDir, "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(excludePath), 0o755)
	_ = os.WriteFile(excludePath, []byte(".git/\n.git\n"), 0o644)

	_, _ = m.runGit(ctx, p, "config", "user.name", "tinyHarness")
	_, _ = m.runGit(ctx, p, "config", "user.email", "harness@tiny.local")
	_, _ = m.runGit(ctx, p, "config", "core.bare", "false")

	for rel, content := range initialFiles {
		abs, err := safeResolve(p.WorkDir, rel)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			return nil, err
		}
	}

	if _, err := m.runGit(ctx, p, "add", "-A"); err != nil {
		return nil, err
	}
	if _, err := m.runGit(ctx, p, "commit", "--allow-empty", "-m", "baseline"); err != nil {
		return nil, fmt.Errorf("baseline commit: %w", err)
	}
	head, err := m.headSHA(ctx, p)
	if err != nil {
		return nil, err
	}
	p.BaselineID = head
	return p, nil
}

func (m *GitWorkspaceManager) Snapshot(ctx context.Context, workspaceID, label string) (*SnapshotResult, error) {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return nil, err
	}
	l := m.lockFor(workspaceID)
	l.Lock()
	defer l.Unlock()

	if _, err := m.runGit(ctx, p, "add", "-A"); err != nil {
		return nil, err
	}
	status, err := m.runGit(ctx, p, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(status) == "" {
		head, err := m.headSHA(ctx, p)
		if err != nil {
			return nil, err
		}
		return &SnapshotResult{SnapshotID: head, Changed: false}, nil
	}

	diffOut, err := m.runGit(ctx, p, "diff", "--cached")
	if err != nil {
		return nil, err
	}
	if label == "" {
		label = "snapshot"
	}
	if _, err := m.runGit(ctx, p, "commit", "-m", label); err != nil {
		return nil, err
	}
	head, err := m.headSHA(ctx, p)
	if err != nil {
		return nil, err
	}
	return &SnapshotResult{
		SnapshotID: head,
		Diff:       diffOut,
		Changed:    true,
	}, nil
}

func (m *GitWorkspaceManager) Diff(ctx context.Context, workspaceID, fromSnap, toSnap string) (string, error) {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return "", err
	}
	l := m.lockFor(workspaceID)
	l.Lock()
	defer l.Unlock()
	return m.runGit(ctx, p, "diff", fromSnap, toSnap)
}

func (m *GitWorkspaceManager) Restore(ctx context.Context, workspaceID, snapshotID string) error {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return err
	}
	l := m.lockFor(workspaceID)
	l.Lock()
	defer l.Unlock()

	if _, err := m.runGit(ctx, p, "reset", "--hard", snapshotID); err != nil {
		return fmt.Errorf("reset to %s: %w", snapshotID, err)
	}
	if _, err := m.runGit(ctx, p, "clean", "-fd"); err != nil {
		return fmt.Errorf("clean untracked files: %w", err)
	}
	return nil
}

func (m *GitWorkspaceManager) Fork(ctx context.Context, srcWorkspaceID, snapshotID, dstWorkspaceID string) (*WorkspacePaths, error) {
	srcPaths, err := m.Paths(srcWorkspaceID)
	if err != nil {
		return nil, err
	}
	dstPaths, err := m.Paths(dstWorkspaceID)
	if err != nil {
		return nil, err
	}

	// Lock source to archive exact tree at snapshotID.
	srcLock := m.lockFor(srcWorkspaceID)
	srcLock.Lock()
	tarBytes, err := m.runGitBytes(ctx, srcPaths, "archive", "--format=tar", snapshotID)
	srcLock.Unlock()
	if err != nil {
		return nil, fmt.Errorf("archive source snapshot %s: %w", snapshotID, err)
	}

	// Initialize empty destination workspace and unpack archived files cleanly.
	dstLock := m.lockFor(dstWorkspaceID)
	dstLock.Lock()
	defer dstLock.Unlock()

	if err := os.MkdirAll(dstPaths.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if err := unpackTar(tarBytes, dstPaths.WorkDir); err != nil {
		return nil, fmt.Errorf("unpack fork archive: %w", err)
	}

	if err := os.MkdirAll(dstPaths.SnapshotDir, 0o755); err != nil {
		return nil, err
	}
	if _, err := m.runGit(ctx, dstPaths, "init", "--bare", dstPaths.SnapshotDir); err != nil {
		return nil, err
	}
	excludePath := filepath.Join(dstPaths.SnapshotDir, "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(excludePath), 0o755)
	_ = os.WriteFile(excludePath, []byte(".git/\n.git\n"), 0o644)
	_, _ = m.runGit(ctx, dstPaths, "config", "user.name", "tinyHarness")
	_, _ = m.runGit(ctx, dstPaths, "config", "user.email", "harness@tiny.local")
	_, _ = m.runGit(ctx, dstPaths, "config", "core.bare", "false")

	if _, err := m.runGit(ctx, dstPaths, "add", "-A"); err != nil {
		return nil, err
	}
	if _, err := m.runGit(ctx, dstPaths, "commit", "--allow-empty", "-m", "fork-from-"+snapshotID); err != nil {
		return nil, err
	}
	head, err := m.headSHA(ctx, dstPaths)
	if err != nil {
		return nil, err
	}
	dstPaths.BaselineID = head
	return dstPaths, nil
}

func (m *GitWorkspaceManager) ReadFile(_ context.Context, workspaceID, relPath string) (string, error) {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return "", err
	}
	abs, err := safeResolve(p.WorkDir, relPath)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (m *GitWorkspaceManager) WriteFile(_ context.Context, workspaceID, relPath, content string) error {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return err
	}
	abs, err := safeResolve(p.WorkDir, relPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, []byte(content), 0o644)
}

func (m *GitWorkspaceManager) ListFiles(_ context.Context, workspaceID string) ([]string, error) {
	p, err := m.Paths(workspaceID)
	if err != nil {
		return nil, err
	}
	var files []string
	err = filepath.WalkDir(p.WorkDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(p.WorkDir, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	return files, err
}

func (m *GitWorkspaceManager) headSHA(ctx context.Context, p *WorkspacePaths) (string, error) {
	out, err := m.runGit(ctx, p, "rev-parse", "--short=12", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (m *GitWorkspaceManager) runGit(ctx context.Context, p *WorkspacePaths, args ...string) (string, error) {
	b, err := m.runGitBytes(ctx, p, args...)
	return string(b), err
}

func (m *GitWorkspaceManager) runGitBytes(ctx context.Context, p *WorkspacePaths, args ...string) ([]byte, error) {
	var fullArgs []string
	if len(args) > 0 && args[0] == "init" {
		fullArgs = args
	} else {
		fullArgs = append([]string{"--git-dir=" + p.SnapshotDir, "--work-tree=" + p.WorkDir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = p.WorkDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// ResolveWorkspaceSubdir resolves a relative subdirectory inside workDir and rejects traversal.
func ResolveWorkspaceSubdir(workDir, relPath string) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || trimmed == "." {
		return filepath.Abs(workDir)
	}
	return safeResolve(workDir, trimmed)
}

func safeResolve(workDir, relPath string) (string, error) {
	if relPath == "" {
		return "", ErrPathTraversal
	}
	cleaned := filepath.Clean(relPath)
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", ErrPathTraversal
	}
	target := filepath.Join(workDir, cleaned)
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if absTarget != absWork && !strings.HasPrefix(absTarget, absWork+string(filepath.Separator)) {
		return "", ErrPathTraversal
	}

	// Resolve real symlinks for workDir and the nearest existing ancestor of absTarget
	// so `ln -s /etc/passwd leak.txt` or `ln -s /outside dir` cannot escape the workspace.
	realWork, err := filepath.EvalSymlinks(absWork)
	if err != nil {
		if os.IsNotExist(err) {
			return absTarget, nil
		}
		return "", err
	}
	realTarget, err := evalSymlinksWithMissingTail(absTarget)
	if err != nil {
		return "", err
	}
	if realTarget != realWork && !strings.HasPrefix(realTarget, realWork+string(filepath.Separator)) {
		return "", ErrPathTraversal
	}
	return realTarget, nil
}

func evalSymlinksWithMissingTail(absPath string) (string, error) {
	cur := absPath
	var tail []string
	for {
		realPath, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				realPath = filepath.Join(realPath, tail[i])
			}
			return realPath, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func unpackTar(data []byte, dstDir string) error {
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name == "" || hdr.Name == "." || hdr.Name == "pax_global_header" {
			continue
		}
		target, err := safeResolve(dstDir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}
