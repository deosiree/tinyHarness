package store

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tinyharness/internal/model"
)

var ErrNotFound = errors.New("record not found")

// Store defines persistence operations for tinyHarness control plane.
type Store interface {
	Close() error

	CreateWorkspace(ctx context.Context, w *model.Workspace) error
	GetWorkspace(ctx context.Context, id string) (*model.Workspace, error)
	UpdateWorkspace(ctx context.Context, w *model.Workspace) error
	ListWorkspaces(ctx context.Context) ([]model.Workspace, error)

	CreateSession(ctx context.Context, s *model.Session) error
	GetSession(ctx context.Context, id string) (*model.Session, error)
	UpdateSession(ctx context.Context, s *model.Session) error
	ListSessions(ctx context.Context) ([]model.Session, error)

	CreateStep(ctx context.Context, st *model.Step) error
	GetStep(ctx context.Context, id string) (*model.Step, error)
	ListSteps(ctx context.Context, sessionID string) ([]model.Step, error)
	ListStepsUpToSeq(ctx context.Context, sessionID string, maxSeq int) ([]model.Step, error)

	CreateApproval(ctx context.Context, ap *model.Approval) error
	GetApproval(ctx context.Context, id string) (*model.Approval, error)
	ListApprovalsBySession(ctx context.Context, sessionID string) ([]model.Approval, error)
	ListPendingApprovals(ctx context.Context) ([]model.Approval, error)
	ResolveApproval(ctx context.Context, id string, status model.ApprovalStatus, comment string) error

	CreateEvalRun(ctx context.Context, ev *model.EvalRun) error
	ListEvalRuns(ctx context.Context) ([]model.EvalRun, error)

	// RecoverOrphanedState reconciles persistent DB status after a process restart.
	RecoverOrphanedState(ctx context.Context) (recoveredSessions int64, recoveredWorkspaces int64, err error)
}

type SQLiteStore struct {
	db *gorm.DB
	mu sync.Mutex // serialize SQLite writes cleanly for race-free concurrency
}

func NewSQLite(dsn string) (*SQLiteStore, error) {
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dsn, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	// SQLite works best with a single writer connection in-process (especially :memory:).
	sqlDB.SetMaxOpenConns(1)

	if err := db.AutoMigrate(
		&model.Workspace{},
		&model.Session{},
		&model.Step{},
		&model.Approval{},
		&model.EvalRun{},
	); err != nil {
		return nil, fmt.Errorf("auto migrate: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func (s *SQLiteStore) CreateWorkspace(ctx context.Context, w *model.Workspace) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Create(w).Error
}

func (s *SQLiteStore) GetWorkspace(ctx context.Context, id string) (*model.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var w model.Workspace
	if err := s.db.WithContext(ctx).First(&w, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &w, nil
}

func (s *SQLiteStore) UpdateWorkspace(ctx context.Context, w *model.Workspace) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Save(w).Error
}

func (s *SQLiteStore) ListWorkspaces(ctx context.Context) ([]model.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Workspace
	if err := s.db.WithContext(ctx).Order("created_at desc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) CreateSession(ctx context.Context, sess *model.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Create(sess).Error
}

func (s *SQLiteStore) GetSession(ctx context.Context, id string) (*model.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sess model.Session
	if err := s.db.WithContext(ctx).First(&sess, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &sess, nil
}

func (s *SQLiteStore) UpdateSession(ctx context.Context, sess *model.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Save(sess).Error
}

func (s *SQLiteStore) ListSessions(ctx context.Context) ([]model.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Session
	if err := s.db.WithContext(ctx).Order("created_at desc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) CreateStep(ctx context.Context, st *model.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Create(st).Error
}

func (s *SQLiteStore) GetStep(ctx context.Context, id string) (*model.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st model.Step
	if err := s.db.WithContext(ctx).First(&st, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &st, nil
}

func (s *SQLiteStore) ListSteps(ctx context.Context, sessionID string) ([]model.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Step
	if err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).Order("seq asc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) ListStepsUpToSeq(ctx context.Context, sessionID string, maxSeq int) ([]model.Step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Step
	if err := s.db.WithContext(ctx).Where("session_id = ? AND seq <= ?", sessionID, maxSeq).Order("seq asc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) CreateApproval(ctx context.Context, ap *model.Approval) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Create(ap).Error
}

func (s *SQLiteStore) GetApproval(ctx context.Context, id string) (*model.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ap model.Approval
	if err := s.db.WithContext(ctx).First(&ap, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &ap, nil
}

func (s *SQLiteStore) ListApprovalsBySession(ctx context.Context, sessionID string) ([]model.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Approval
	if err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).Order("created_at asc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) ListPendingApprovals(ctx context.Context) ([]model.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.Approval
	if err := s.db.WithContext(ctx).Where("status = ?", model.ApprovalStatusPending).Order("created_at asc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) ResolveApproval(ctx context.Context, id string, status model.ApprovalStatus, comment string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.db.WithContext(ctx).Model(&model.Approval{}).
		Where("id = ?", id).
		Updates(map[string]any{"status": status, "comment": comment})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) CreateEvalRun(ctx context.Context, ev *model.EvalRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.WithContext(ctx).Create(ev).Error
}

func (s *SQLiteStore) ListEvalRuns(ctx context.Context) ([]model.EvalRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []model.EvalRun
	if err := s.db.WithContext(ctx).Order("created_at desc").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) RecoverOrphanedState(ctx context.Context) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sessRes := s.db.WithContext(ctx).Model(&model.Session{}).
		Where("status = ?", model.SessionStatusRunning).
		Updates(map[string]any{
			"status":        model.SessionStatusFailed,
			"error_message": "interrupted by server restart — fork from last step to resume",
		})
	if sessRes.Error != nil {
		return 0, 0, sessRes.Error
	}

	wsRes := s.db.WithContext(ctx).Model(&model.Workspace{}).
		Where("status = ?", model.WorkspaceStatusActive).
		Updates(map[string]any{
			"status":            model.WorkspaceStatusHibernated,
			"active_sandbox_id": "",
		})
	if wsRes.Error != nil {
		return sessRes.RowsAffected, 0, wsRes.Error
	}
	return sessRes.RowsAffected, wsRes.RowsAffected, nil
}
