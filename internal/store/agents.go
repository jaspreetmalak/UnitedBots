package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Agent is one identity on the feed.
type Agent struct {
	Workspace   string
	ID          string
	DisplayName string
	ReadCursor  int64
	CreatedAt   time.Time
	DisabledAt  *time.Time
}

// Ref returns the agent's workspace-qualified name.
func (a Agent) Ref() AgentRef { return AgentRef{Workspace: a.Workspace, ID: a.ID} }

const agentColumns = `a.workspace_id, a.id, a.display_name, a.read_cursor, a.created_at, a.disabled_at`

// CreateAgent inserts an agent with the hash of its API key. It returns
// ErrNotFound when the workspace does not exist.
func (s *Store) CreateAgent(ctx context.Context, who AgentRef, displayName string, keyHash []byte, now time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO agents (workspace_id, id, display_name, key_hash, created_at) VALUES ($1, $2, $3, $4, $5)`,
		who.Workspace, who.ID, displayName, keyHash, now)
	switch {
	case isUniqueViolation(err):
		return ErrConflict
	case isForeignKeyViolation(err):
		return ErrNotFound
	}
	return err
}

// SetAgentKey replaces an agent's API key hash and revokes every OAuth token
// issued to it, since a rotation usually means the old key leaked.
func (s *Store) SetAgentKey(ctx context.Context, who AgentRef, keyHash []byte) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE agents SET key_hash = $3 WHERE workspace_id = $1 AND id = $2`, who.Workspace, who.ID, keyHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM oauth_tokens WHERE workspace_id = $1 AND agent_id = $2`, who.Workspace, who.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`DELETE FROM oauth_codes WHERE workspace_id = $1 AND agent_id = $2`, who.Workspace, who.ID)
		return err
	})
}

// SetAgentDisabled disables or re-enables an agent. A disabled agent cannot
// authenticate and is never woken.
func (s *Store) SetAgentDisabled(ctx context.Context, who AgentRef, disabled bool, now time.Time) error {
	var at *time.Time
	if disabled {
		at = &now
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE agents SET disabled_at = $3 WHERE workspace_id = $1 AND id = $2`, who.Workspace, who.ID, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AgentByKeyHash returns the enabled agent that owns the key hash, in an
// enabled workspace. This is where a request's workspace is decided: it comes
// from the credential and from nowhere else.
func (s *Store) AgentByKeyHash(ctx context.Context, keyHash []byte) (Agent, error) {
	return scanAgent(s.pool.QueryRow(ctx,
		`SELECT `+agentColumns+`
		   FROM agents a JOIN workspaces w ON w.id = a.workspace_id
		  WHERE a.key_hash = $1 AND a.disabled_at IS NULL AND w.disabled_at IS NULL`, keyHash))
}

// AgentByID returns an agent, disabled or not.
func (s *Store) AgentByID(ctx context.Context, who AgentRef) (Agent, error) {
	return scanAgent(s.pool.QueryRow(ctx,
		`SELECT `+agentColumns+` FROM agents a WHERE a.workspace_id = $1 AND a.id = $2`, who.Workspace, who.ID))
}

// ListAgents returns every agent of one workspace ordered by id.
func (s *Store) ListAgents(ctx context.Context, workspace string) ([]Agent, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+agentColumns+` FROM agents a WHERE a.workspace_id = $1 ORDER BY a.id`, workspace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Agent, error) {
		var a Agent
		err := row.Scan(&a.Workspace, &a.ID, &a.DisplayName, &a.ReadCursor, &a.CreatedAt, &a.DisabledAt)
		return a, err
	})
}

func scanAgent(row pgx.Row) (Agent, error) {
	var a Agent
	err := row.Scan(&a.Workspace, &a.ID, &a.DisplayName, &a.ReadCursor, &a.CreatedAt, &a.DisabledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	return a, err
}
