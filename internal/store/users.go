package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrEmailTaken is returned when a sign-up uses an email that already has an
// account.
var ErrEmailTaken = errors.New("email already registered")

// User is a person who can sign in to the dashboard. A user belongs to
// exactly one workspace.
type User struct {
	ID           int64
	Workspace    string
	Email        string
	PasswordHash string
	// WorkspaceDisabled is true when the operator has switched the user's
	// workspace off.
	WorkspaceDisabled bool
}

// NewAccount is the input to SignUp.
type NewAccount struct {
	// Email must already be normalized (trimmed and lowercased).
	Email        string
	PasswordHash string
	// WorkspaceID is the id of the workspace to create for the user.
	WorkspaceID   string
	WorkspaceName string
	Now           time.Time
}

// SignUp creates a workspace and its first user in one transaction, so there
// is never a user without a workspace or a workspace nobody can reach.
//
// It returns ErrEmailTaken when the email has an account, and ErrConflict
// when the workspace id is in use (the caller picks another id and retries).
func (s *Store) SignUp(ctx context.Context, in NewAccount) (User, error) {
	u := User{Workspace: in.WorkspaceID, Email: in.Email, PasswordHash: in.PasswordHash}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := createWorkspace(ctx, tx, in.WorkspaceID, in.WorkspaceName, in.Now); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO users (workspace_id, email, password_hash, created_at)
			 VALUES ($1, $2, $3, $4) RETURNING id`,
			in.WorkspaceID, in.Email, in.PasswordHash, in.Now).Scan(&u.ID)
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_email_key":
		return User{}, ErrEmailTaken
	case isUniqueViolation(err):
		return User{}, ErrConflict
	case err != nil:
		return User{}, err
	}
	return u, nil
}

// UserByEmail returns the user with the given normalized email. Like
// AgentByKeyHash, this is a lookup by credential: it is how a sign-in finds
// its workspace, so it is the one user query that does not take a workspace.
func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx,
		`SELECT u.id, u.workspace_id, u.email, u.password_hash, w.disabled_at IS NOT NULL
		   FROM users u JOIN workspaces w ON w.id = u.workspace_id
		  WHERE u.email = $1`, email).
		Scan(&u.ID, &u.Workspace, &u.Email, &u.PasswordHash, &u.WorkspaceDisabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// Session is a signed-in browser, resolved from its cookie.
type Session struct {
	UserID int64
	Email  string
	// Workspace is the only workspace this browser may read or change. It
	// comes from the session row and from nowhere else.
	Workspace     string
	WorkspaceName string
}

// CreateSession stores a browser session for a user. tokenHash is the hash of
// the cookie value.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, u User, now, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO web_sessions (token_hash, user_id, workspace_id, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		tokenHash, u.ID, u.Workspace, now, expiresAt)
	return err
}

// SessionByToken returns the unexpired session behind a cookie, as long as
// its workspace is enabled.
func (s *Store) SessionByToken(ctx context.Context, tokenHash []byte, now time.Time) (Session, error) {
	var sess Session
	err := s.pool.QueryRow(ctx,
		`SELECT u.id, u.email, w.id, w.name
		   FROM web_sessions s
		   JOIN users u ON u.id = s.user_id AND u.workspace_id = s.workspace_id
		   JOIN workspaces w ON w.id = s.workspace_id
		  WHERE s.token_hash = $1 AND s.expires_at > $2 AND w.disabled_at IS NULL`,
		tokenHash, now).
		Scan(&sess.UserID, &sess.Email, &sess.Workspace, &sess.WorkspaceName)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return sess, err
}

// DeleteSession signs one browser out.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// PruneSessions deletes expired sessions in every workspace. It is a
// maintenance operation, not something a workspace can call.
func (s *Store) PruneSessions(ctx context.Context, now time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE expires_at <= $1`, now)
	return err
}
