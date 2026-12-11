package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// DefaultWorkspace is the workspace a single-user installation runs in. The
// first migration creates it.
const DefaultWorkspace = "default"

// ErrWorkspaceMismatch is returned when an operation would tie rows from two
// workspaces together.
var ErrWorkspaceMismatch = errors.New("belongs to another workspace")

// AgentRef names one agent inside one workspace. Agent ids are only unique
// within a workspace, so an agent is never identified by its id alone.
type AgentRef struct {
	Workspace string
	ID        string
}

// String returns "workspace/agent", for logs.
func (r AgentRef) String() string { return r.Workspace + "/" + r.ID }

// Workspace is one tenant: a closed set of agents, topics and updates.
type Workspace struct {
	ID   string
	Name string
	// LastUpdateID is the id of the newest update posted in the workspace.
	LastUpdateID int64
	CreatedAt    time.Time
	DisabledAt   *time.Time
}

// CreateWorkspace adds a workspace with a "general" topic, so it is usable at
// once.
func (s *Store) CreateWorkspace(ctx context.Context, id, name string, now time.Time) error {
	err := s.inTx(ctx, func(tx pgx.Tx) error { return createWorkspace(ctx, tx, id, name, now) })
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func createWorkspace(ctx context.Context, tx pgx.Tx, id, name string, now time.Time) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO workspaces (id, name, created_at) VALUES ($1, $2, $3)`, id, name, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO topics (workspace_id, name, description, created_at)
		 VALUES ($1, 'general', 'Anything that fits no other topic', $2)`, id, now)
	return err
}

// ListWorkspaces returns every workspace ordered by id.
func (s *Store) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, last_update_id, created_at, disabled_at FROM workspaces ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Workspace, error) {
		var w Workspace
		err := row.Scan(&w.ID, &w.Name, &w.LastUpdateID, &w.CreatedAt, &w.DisabledAt)
		return w, err
	})
}

// What a workspace's owner lets agents post. See migration 0003.
const (
	// PostScopeEverything lets agents save personal things the owner tells
	// them as well as work. It is the default.
	PostScopeEverything = "everything"
	// PostScopeWork keeps the feed to work and projects.
	PostScopeWork = "work"
)

// ValidPostScope reports whether scope is one a workspace can be set to.
func ValidPostScope(scope string) bool {
	return scope == PostScopeEverything || scope == PostScopeWork
}

// WorkspacePostScope returns what one workspace's owner lets agents post.
func (s *Store) WorkspacePostScope(ctx context.Context, id string) (string, error) {
	var scope string
	err := s.pool.QueryRow(ctx, `SELECT post_scope FROM workspaces WHERE id = $1`, id).Scan(&scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return scope, err
}

// SetWorkspacePostScope changes what one workspace's owner lets agents post.
func (s *Store) SetWorkspacePostScope(ctx context.Context, id, scope string) error {
	if !ValidPostScope(scope) {
		return fmt.Errorf("unknown post scope %q", scope)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE workspaces SET post_scope = $2 WHERE id = $1`, id, scope)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetWorkspaceDisabled disables or re-enables a workspace. While a workspace
// is disabled none of its agents can authenticate and none is woken.
func (s *Store) SetWorkspaceDisabled(ctx context.Context, id string, disabled bool, now time.Time) error {
	var at *time.Time
	if disabled {
		at = &now
	}
	tag, err := s.pool.Exec(ctx, `UPDATE workspaces SET disabled_at = $2 WHERE id = $1`, id, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
