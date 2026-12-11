package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// WakeState is the dispatcher's durable position for one agent.
type WakeState struct {
	AgentID       string
	Cursor        int64
	Attempts      int
	NextAttemptAt *time.Time
}

// WakeOutcome is how one wake attempt ended.
type WakeOutcome string

const (
	WakeDelivered WakeOutcome = "delivered"
	WakeRetry     WakeOutcome = "retry"
	WakeDropped   WakeOutcome = "dropped"
)

// WakeRecord is one row of the wake audit log.
type WakeRecord struct {
	WakeID      string
	Agent       AgentRef
	Adapter     string
	FromID      int64
	ToID        int64
	UpdateCount int
	Outcome     WakeOutcome
	HTTPStatus  int
	Detail      string
	CreatedAt   time.Time
}

// PendingWake summarizes the updates that would go into an agent's next wake.
type PendingWake struct {
	Count          int
	MaxID          int64
	FirstCreatedAt time.Time
	// Updates holds the first few pending updates, for the wake summary.
	Updates []Update
}

// EnsureWakeState creates the dispatcher row for an agent if it is missing.
// A new row starts at the current end of the workspace's feed, so that
// configuring a wake target never fires a wake for history.
func (s *Store) EnsureWakeState(ctx context.Context, who AgentRef) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO wake_state (workspace_id, agent_id, cursor)
		 SELECT $1, $2, COALESCE((SELECT last_update_id FROM workspaces WHERE id = $1), 0)
		 ON CONFLICT (workspace_id, agent_id) DO NOTHING`, who.Workspace, who.ID)
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	return err
}

// ClaimWake takes a short lease on an agent's dispatcher row. It returns false
// when another dispatcher holds the lease, the row is backing off, or the
// agent or its workspace is disabled.
func (s *Store) ClaimWake(ctx context.Context, who AgentRef, now time.Time, lease time.Duration) (WakeState, bool, error) {
	var st WakeState
	err := s.pool.QueryRow(ctx,
		`UPDATE wake_state w
		    SET lease_until = $4
		   FROM agents a JOIN workspaces ws ON ws.id = a.workspace_id
		  WHERE w.workspace_id = $1
		    AND w.agent_id = $2
		    AND a.workspace_id = w.workspace_id
		    AND a.id = w.agent_id
		    AND a.disabled_at IS NULL
		    AND ws.disabled_at IS NULL
		    AND (w.lease_until IS NULL OR w.lease_until <= $3)
		    AND (w.next_attempt_at IS NULL OR w.next_attempt_at <= $3)
		RETURNING w.agent_id, w.cursor, w.attempts, w.next_attempt_at`,
		who.Workspace, who.ID, now, now.Add(lease)).Scan(&st.AgentID, &st.Cursor, &st.Attempts, &st.NextAttemptAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return WakeState{}, false, nil
	}
	if err != nil {
		return WakeState{}, false, err
	}
	return st, true, nil
}

// ReleaseWake drops the lease without changing the dispatcher position.
func (s *Store) ReleaseWake(ctx context.Context, who AgentRef) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE wake_state SET lease_until = NULL WHERE workspace_id = $1 AND agent_id = $2`, who.Workspace, who.ID)
	return err
}

// SkipWake moves the dispatcher position forward without a wake and releases
// the lease. It is used when nothing after the cursor concerns the agent.
func (s *Store) SkipWake(ctx context.Context, who AgentRef, to int64) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE wake_state SET cursor = GREATEST(cursor, $3), lease_until = NULL
		  WHERE workspace_id = $1 AND agent_id = $2`,
		who.Workspace, who.ID, to)
	return err
}

// MaxUpdateID returns the id of a workspace's newest update, or 0 for an
// empty feed. Inserts within a workspace are serialized, so every update with
// an id up to this value is already committed and visible.
func (s *Store) MaxUpdateID(ctx context.Context, workspace string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, `SELECT last_update_id FROM workspaces WHERE id = $1`, workspace).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// PendingWake returns the updates after cursor that should wake the agent:
// posts in its own workspace, in topics it follows, written by someone else
// and, unless allowChain is set, not written by a woken run.
func (s *Store) PendingWake(ctx context.Context, who AgentRef, cursor int64, allowChain bool, sample int) (PendingWake, error) {
	const filter = `
		  FROM updates u
		  JOIN follows f ON f.workspace_id = u.workspace_id AND f.topic = u.topic AND f.agent_id = $2
		 WHERE u.workspace_id = $1
		   AND u.id > $3
		   AND u.agent_id <> $2
		   AND ($4 OR NOT u.wake_induced)`

	var p PendingWake
	var maxID *int64
	var first *time.Time
	err := s.pool.QueryRow(ctx, `SELECT count(*), max(u.id), min(u.created_at)`+filter,
		who.Workspace, who.ID, cursor, allowChain).Scan(&p.Count, &maxID, &first)
	if err != nil || p.Count == 0 {
		return PendingWake{}, err
	}
	p.MaxID, p.FirstCreatedAt = *maxID, *first

	rows, err := s.pool.Query(ctx,
		`SELECT u.id, u.agent_id, u.topic, u.summary, u.created_at`+filter+`
		   AND u.id <= $5
		 ORDER BY u.id
		 LIMIT $6`, who.Workspace, who.ID, cursor, allowChain, p.MaxID, sample)
	if err != nil {
		return PendingWake{}, err
	}
	p.Updates, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Update, error) {
		var u Update
		err := row.Scan(&u.ID, &u.AgentID, &u.Topic, &u.Summary, &u.CreatedAt)
		return u, err
	})
	return p, err
}

// DeliveredWakesSince counts wakes delivered to an agent after since.
func (s *Store) DeliveredWakesSince(ctx context.Context, who AgentRef, since time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM wake_log
		  WHERE workspace_id = $1 AND agent_id = $2 AND outcome = 'delivered' AND created_at > $3`,
		who.Workspace, who.ID, since).Scan(&n)
	return n, err
}

// FinishWake logs one attempt, moves the dispatcher position and releases the
// lease, all in one transaction.
//
//   - delivered or dropped: the cursor advances to rec.ToID and the retry
//     counter resets.
//   - retry: the cursor stays and the row backs off until nextAttempt.
func (s *Store) FinishWake(ctx context.Context, rec WakeRecord, nextAttempt time.Time) error {
	ws, agent := rec.Agent.Workspace, rec.Agent.ID
	return s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO wake_log (workspace_id, wake_id, agent_id, adapter, from_id, to_id, update_count, outcome, http_status, detail, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			ws, rec.WakeID, agent, rec.Adapter, rec.FromID, rec.ToID, rec.UpdateCount,
			string(rec.Outcome), rec.HTTPStatus, rec.Detail, rec.CreatedAt)
		if err != nil {
			return err
		}
		if rec.Outcome == WakeRetry {
			_, err = tx.Exec(ctx,
				`UPDATE wake_state SET attempts = attempts + 1, next_attempt_at = $3, lease_until = NULL
				  WHERE workspace_id = $1 AND agent_id = $2`, ws, agent, nextAttempt)
			return err
		}
		_, err = tx.Exec(ctx,
			`UPDATE wake_state
			    SET cursor = GREATEST(cursor, $3), attempts = 0, next_attempt_at = NULL, lease_until = NULL
			  WHERE workspace_id = $1 AND agent_id = $2`, ws, agent, rec.ToID)
		return err
	})
}

// WakeLog returns a workspace's most recent wake attempts, newest first.
func (s *Store) WakeLog(ctx context.Context, workspace string, limit int) ([]WakeRecord, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT workspace_id, wake_id, agent_id, adapter, from_id, to_id, update_count, outcome, http_status, detail, created_at
		   FROM wake_log WHERE workspace_id = $1 ORDER BY id DESC LIMIT $2`, workspace, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WakeRecord, error) {
		var r WakeRecord
		var outcome string
		err := row.Scan(&r.Agent.Workspace, &r.WakeID, &r.Agent.ID, &r.Adapter, &r.FromID, &r.ToID, &r.UpdateCount,
			&outcome, &r.HTTPStatus, &r.Detail, &r.CreatedAt)
		r.Outcome = WakeOutcome(outcome)
		return r, err
	})
}

// WakeStates returns the dispatcher position of every agent of a workspace
// that has one.
func (s *Store) WakeStates(ctx context.Context, workspace string) ([]WakeState, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT agent_id, cursor, attempts, next_attempt_at FROM wake_state
		  WHERE workspace_id = $1 ORDER BY agent_id`, workspace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WakeState, error) {
		var st WakeState
		err := row.Scan(&st.AgentID, &st.Cursor, &st.Attempts, &st.NextAttemptAt)
		return st, err
	})
}

// PruneWakeLog deletes audit rows older than before, in every workspace. It
// is a maintenance operation, not something a workspace can call.
func (s *Store) PruneWakeLog(ctx context.Context, before time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM wake_log WHERE created_at < $1`, before)
	return err
}
