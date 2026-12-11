package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// WakeTarget is a wake trigger saved from the dashboard. Sealed is the
// encrypted trigger; the store never sees it in the clear.
type WakeTarget struct {
	Agent     AgentRef
	Adapter   string
	Sealed    []byte
	UpdatedAt time.Time
}

// WakeTargetInfo is what the dashboard may show about a saved trigger: which
// vendor it is for and when it was saved. It deliberately has no field for
// the trigger itself.
type WakeTargetInfo struct {
	AgentID   string
	Adapter   string
	UpdatedAt time.Time
}

// SaveWakeTarget stores or replaces an agent's wake trigger. It returns
// ErrNotFound when the agent does not exist in that workspace.
//
// Saving also moves the agent's wake position to the end of the feed, so that
// switching wake-ups on (or pointing them somewhere new) never fires a wake
// for history.
func (s *Store) SaveWakeTarget(ctx context.Context, t WakeTarget) error {
	ws, agent := t.Agent.Workspace, t.Agent.ID
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO wake_targets (workspace_id, agent_id, adapter, sealed, updated_at)
			 VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (workspace_id, agent_id)
			 DO UPDATE SET adapter = EXCLUDED.adapter, sealed = EXCLUDED.sealed, updated_at = EXCLUDED.updated_at`,
			ws, agent, t.Adapter, t.Sealed, t.UpdatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO wake_state (workspace_id, agent_id, cursor)
			 SELECT $1, $2, last_update_id FROM workspaces WHERE id = $1
			 ON CONFLICT (workspace_id, agent_id)
			 DO UPDATE SET cursor = EXCLUDED.cursor, attempts = 0, next_attempt_at = NULL`,
			ws, agent)
		return err
	})
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	return err
}

// DeleteWakeTarget removes an agent's saved wake trigger, if it has one.
func (s *Store) DeleteWakeTarget(ctx context.Context, who AgentRef) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM wake_targets WHERE workspace_id = $1 AND agent_id = $2`, who.Workspace, who.ID)
	return err
}

// WakeTargetInfos returns what may be shown about the saved triggers of one
// workspace, ordered by agent.
func (s *Store) WakeTargetInfos(ctx context.Context, workspace string) ([]WakeTargetInfo, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT agent_id, adapter, updated_at FROM wake_targets WHERE workspace_id = $1 ORDER BY agent_id`, workspace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[WakeTargetInfo])
}

// AllWakeTargets returns every saved trigger whose agent and workspace are
// enabled, across all workspaces. It exists for the wake dispatcher, which
// then works each target strictly inside its own workspace; nothing that
// serves a request may call it.
func (s *Store) AllWakeTargets(ctx context.Context) ([]WakeTarget, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT t.workspace_id, t.agent_id, t.adapter, t.sealed, t.updated_at
		   FROM wake_targets t
		   JOIN agents a ON a.workspace_id = t.workspace_id AND a.id = t.agent_id
		   JOIN workspaces w ON w.id = t.workspace_id
		  WHERE a.disabled_at IS NULL AND w.disabled_at IS NULL
		  ORDER BY t.workspace_id, t.agent_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WakeTarget, error) {
		var t WakeTarget
		err := row.Scan(&t.Agent.Workspace, &t.Agent.ID, &t.Adapter, &t.Sealed, &t.UpdatedAt)
		return t, err
	})
}
