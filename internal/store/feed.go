package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Update is one feed item. Its ID is unique within its workspace only.
type Update struct {
	ID          int64
	AgentID     string
	Topic       string
	Summary     string
	Body        string
	WakeInduced bool
	WakeID      string
	CreatedAt   time.Time
}

// Topic is a feed topic with the caller's follow state.
type Topic struct {
	Name         string
	Description  string
	Following    bool
	LastUpdateID int64
}

// NewUpdate is the input to InsertUpdate.
type NewUpdate struct {
	Author  AgentRef
	Topic   string
	Summary string
	Body    string
	// WakeID is the wake the posting run says it is answering, if any.
	WakeID string
	// ShadowWindow marks the post as wake-induced when the agent was woken
	// less than this long before Now. Zero disables the check.
	ShadowWindow time.Duration
	Now          time.Time
}

// InsertUpdate appends an update to the author's workspace feed.
//
// The update's id comes from the workspace's own counter, and taking it locks
// the workspace row until commit. That serializes posts within a workspace:
// without it, two concurrent posts could commit out of id order and a reader
// paging by "id > cursor" could skip the lower id forever. Workspaces do not
// block each other, and a workspace's write rate is a handful of posts a
// minute, so the lock costs nothing that matters.
func (s *Store) InsertUpdate(ctx context.Context, in NewUpdate) (Update, error) {
	var u Update
	ws := in.Author.Workspace
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`UPDATE workspaces SET last_update_id = last_update_id + 1
			  WHERE id = $1 AND disabled_at IS NULL
			RETURNING last_update_id`, ws).Scan(&u.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		induced := in.WakeID != ""
		if !induced && in.ShadowWindow > 0 {
			err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM wake_log
				  WHERE workspace_id = $1 AND agent_id = $2 AND outcome = 'delivered' AND created_at > $3)`,
				ws, in.Author.ID, in.Now.Add(-in.ShadowWindow)).Scan(&induced)
			if err != nil {
				return err
			}
		}
		var wakeID *string
		if in.WakeID != "" {
			wakeID = &in.WakeID
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO updates (workspace_id, id, agent_id, topic, summary, body, wake_induced, wake_id, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			ws, u.ID, in.Author.ID, in.Topic, in.Summary, in.Body, induced, wakeID, in.Now)
		if isForeignKeyViolation(err) {
			// The topic (or the author) does not exist in this workspace.
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		u.AgentID, u.Topic, u.Summary, u.Body = in.Author.ID, in.Topic, in.Summary, in.Body
		u.WakeInduced, u.WakeID, u.CreatedAt = induced, in.WakeID, in.Now
		return nil
	})
	if err != nil {
		return Update{}, err
	}
	return u, nil
}

// UpdateQuery selects feed items of one workspace.
type UpdateQuery struct {
	// Workspace is required. A query never spans workspaces.
	Workspace string
	// AfterID returns only updates with a greater id.
	AfterID int64
	// Since, when set, returns only updates created at or after it.
	Since *time.Time
	// Topics restricts the result. Empty means every topic.
	Topics []string
	// ExcludeAgent leaves out one agent's own posts when non-empty.
	ExcludeAgent string
	// ExcludeWakeInduced leaves out posts made by woken runs.
	ExcludeWakeInduced bool
	Limit              int
}

// ListUpdates returns matching updates in id order, plus whether more exist
// beyond Limit.
func (s *Store) ListUpdates(ctx context.Context, q UpdateQuery) ([]Update, bool, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, topic, summary, body, wake_induced, COALESCE(wake_id, ''), created_at
		   FROM updates
		  WHERE workspace_id = $1
		    AND id > $2
		    AND ($3::timestamptz IS NULL OR created_at >= $3)
		    AND (cardinality($4::text[]) = 0 OR topic = ANY ($4))
		    AND ($5 = '' OR agent_id <> $5)
		    AND (NOT $6 OR NOT wake_induced)
		  ORDER BY id
		  LIMIT $7`,
		q.Workspace, q.AfterID, q.Since, emptyIfNil(q.Topics), q.ExcludeAgent, q.ExcludeWakeInduced, q.Limit+1)
	if err != nil {
		return nil, false, err
	}
	updates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Update, error) {
		var u Update
		err := row.Scan(&u.ID, &u.AgentID, &u.Topic, &u.Summary, &u.Body, &u.WakeInduced, &u.WakeID, &u.CreatedAt)
		return u, err
	})
	if err != nil {
		return nil, false, err
	}
	if len(updates) > q.Limit {
		return updates[:q.Limit], true, nil
	}
	return updates, false, nil
}

// RecentUpdates returns a workspace's newest updates, newest first. It is for
// people looking at the dashboard, and moves no read cursor.
func (s *Store) RecentUpdates(ctx context.Context, workspace string, limit int) ([]Update, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, topic, summary, body, wake_induced, COALESCE(wake_id, ''), created_at
		   FROM updates
		  WHERE workspace_id = $1
		  ORDER BY id DESC
		  LIMIT $2`, workspace, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Update, error) {
		var u Update
		err := row.Scan(&u.ID, &u.AgentID, &u.Topic, &u.Summary, &u.Body, &u.WakeInduced, &u.WakeID, &u.CreatedAt)
		return u, err
	})
}

// AdvanceReadCursor moves an agent's read cursor forward. It never moves back.
func (s *Store) AdvanceReadCursor(ctx context.Context, who AgentRef, to int64) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE agents SET read_cursor = GREATEST(read_cursor, $3) WHERE workspace_id = $1 AND id = $2`,
		who.Workspace, who.ID, to)
	return err
}

// ListTopics returns every topic of the agent's workspace with the agent's
// follow state.
func (s *Store) ListTopics(ctx context.Context, who AgentRef) ([]Topic, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT t.name, t.description,
		        EXISTS (SELECT 1 FROM follows f
		                 WHERE f.workspace_id = t.workspace_id AND f.agent_id = $2 AND f.topic = t.name),
		        COALESCE((SELECT max(u.id) FROM updates u
		                   WHERE u.workspace_id = t.workspace_id AND u.topic = t.name), 0)
		   FROM topics t
		  WHERE t.workspace_id = $1
		  ORDER BY t.name`, who.Workspace, who.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Topic, error) {
		var t Topic
		err := row.Scan(&t.Name, &t.Description, &t.Following, &t.LastUpdateID)
		return t, err
	})
}

// TopicNames returns every topic name of a workspace in order.
func (s *Store) TopicNames(ctx context.Context, workspace string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT name FROM topics WHERE workspace_id = $1 ORDER BY name`, workspace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// CreateTopic adds a topic to a workspace. It returns ErrNotFound when the
// workspace does not exist.
func (s *Store) CreateTopic(ctx context.Context, workspace, name, description string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO topics (workspace_id, name, description) VALUES ($1, $2, $3)`, workspace, name, description)
	switch {
	case isUniqueViolation(err):
		return ErrConflict
	case isForeignKeyViolation(err):
		return ErrNotFound
	}
	return err
}

// FollowedTopics returns the topics an agent follows, in order.
func (s *Store) FollowedTopics(ctx context.Context, who AgentRef) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT topic FROM follows WHERE workspace_id = $1 AND agent_id = $2 ORDER BY topic`, who.Workspace, who.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SetFollows adds and removes follows in one transaction and returns the
// resulting list. Topics that do not exist in the agent's workspace return
// ErrNotFound.
func (s *Store) SetFollows(ctx context.Context, who AgentRef, follow, unfollow []string, now time.Time) ([]string, error) {
	var following []string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if len(follow) > 0 {
			_, err := tx.Exec(ctx,
				`INSERT INTO follows (workspace_id, agent_id, topic, created_at)
				 SELECT $1, $2, t, $4 FROM unnest($3::text[]) AS t
				 ON CONFLICT DO NOTHING`, who.Workspace, who.ID, follow, now)
			if isForeignKeyViolation(err) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		if len(unfollow) > 0 {
			if _, err := tx.Exec(ctx,
				`DELETE FROM follows WHERE workspace_id = $1 AND agent_id = $2 AND topic = ANY ($3)`,
				who.Workspace, who.ID, unfollow); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx,
			`SELECT topic FROM follows WHERE workspace_id = $1 AND agent_id = $2 ORDER BY topic`, who.Workspace, who.ID)
		if err != nil {
			return err
		}
		following, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return following, err
}

func emptyIfNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
