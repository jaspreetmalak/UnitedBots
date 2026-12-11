package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// OAuthClient is a dynamically registered public client.
type OAuthClient struct {
	ID string
	// Workspace is the workspace the client is bound to, or "" while nobody
	// has signed in through it yet.
	Workspace    string
	Name         string
	RedirectURIs []string
	CreatedAt    time.Time
}

// OAuthCode is a pending authorization code.
type OAuthCode struct {
	ClientID      string
	Agent         AgentRef
	RedirectURI   string
	CodeChallenge string
}

// OAuthTokens holds the hashes and lifetimes of one issued token pair.
type OAuthTokens struct {
	ClientID         string
	Agent            AgentRef
	AccessHash       []byte
	RefreshHash      []byte
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
	CreatedAt        time.Time
}

// CreateOAuthClient stores a registered client.
func (s *Store) CreateOAuthClient(ctx context.Context, c OAuthClient) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES ($1, $2, $3, $4)`,
		c.ID, c.Name, c.RedirectURIs, c.CreatedAt)
	return err
}

// OAuthClientByID returns a registered client.
func (s *Store) OAuthClientByID(ctx context.Context, id string) (OAuthClient, error) {
	var c OAuthClient
	err := s.pool.QueryRow(ctx,
		`SELECT id, COALESCE(workspace_id, ''), name, redirect_uris, created_at FROM oauth_clients WHERE id = $1`, id).
		Scan(&c.ID, &c.Workspace, &c.Name, &c.RedirectURIs, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OAuthClient{}, ErrNotFound
	}
	return c, err
}

// CreateOAuthCode stores an authorization code by its hash.
//
// It also binds the client to the agent's workspace if this is the client's
// first sign-in. A client already bound to another workspace gets
// ErrWorkspaceMismatch and no code: one registered client can never hold
// tokens for two workspaces.
func (s *Store) CreateOAuthCode(ctx context.Context, codeHash []byte, c OAuthCode, expiresAt time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE oauth_clients SET workspace_id = $2
			  WHERE id = $1 AND (workspace_id IS NULL OR workspace_id = $2)`,
			c.ClientID, c.Agent.Workspace)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM oauth_clients WHERE id = $1)`, c.ClientID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrNotFound
			}
			return ErrWorkspaceMismatch
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO oauth_codes (code_hash, workspace_id, client_id, agent_id, redirect_uri, code_challenge, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			codeHash, c.Agent.Workspace, c.ClientID, c.Agent.ID, c.RedirectURI, c.CodeChallenge, expiresAt)
		return err
	})
}

// ConsumeOAuthCode deletes and returns an unexpired authorization code, so a
// code can be redeemed at most once.
func (s *Store) ConsumeOAuthCode(ctx context.Context, codeHash []byte, now time.Time) (OAuthCode, error) {
	var c OAuthCode
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx,
		`DELETE FROM oauth_codes WHERE code_hash = $1
		 RETURNING client_id, workspace_id, agent_id, redirect_uri, code_challenge, expires_at`, codeHash).
		Scan(&c.ClientID, &c.Agent.Workspace, &c.Agent.ID, &c.RedirectURI, &c.CodeChallenge, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OAuthCode{}, ErrNotFound
	}
	if err != nil {
		return OAuthCode{}, err
	}
	if !expiresAt.After(now) {
		return OAuthCode{}, ErrNotFound
	}
	return c, nil
}

// CreateOAuthTokens stores a freshly issued token pair.
func (s *Store) CreateOAuthTokens(ctx context.Context, t OAuthTokens) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_tokens (workspace_id, client_id, agent_id, access_hash, refresh_hash, access_expires_at, refresh_expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		t.Agent.Workspace, t.ClientID, t.Agent.ID, t.AccessHash, t.RefreshHash, t.AccessExpiresAt, t.RefreshExpiresAt, t.CreatedAt)
	return err
}

// AgentByAccessToken returns the enabled agent behind an unexpired access
// token, with the token's expiry. Like AgentByKeyHash, it decides the
// request's workspace from the credential alone.
func (s *Store) AgentByAccessToken(ctx context.Context, accessHash []byte, now time.Time) (Agent, time.Time, error) {
	var a Agent
	var expiresAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT `+agentColumns+`, t.access_expires_at
		   FROM oauth_tokens t
		   JOIN agents a ON a.workspace_id = t.workspace_id AND a.id = t.agent_id
		   JOIN workspaces w ON w.id = a.workspace_id
		  WHERE t.access_hash = $1 AND t.access_expires_at > $2
		    AND a.disabled_at IS NULL AND w.disabled_at IS NULL`,
		accessHash, now).
		Scan(&a.Workspace, &a.ID, &a.DisplayName, &a.ReadCursor, &a.CreatedAt, &a.DisabledAt, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, time.Time{}, ErrNotFound
	}
	return a, expiresAt, err
}

// RotateOAuthTokens exchanges a refresh token for a new pair.
//
// The old refresh token stays valid for grace after its first use, so a client
// that lost the response to a refresh can retry instead of being locked out.
// After the grace period it is dead. The old access token runs to its own
// expiry.
func (s *Store) RotateOAuthTokens(ctx context.Context, oldRefreshHash []byte, clientID string, next OAuthTokens, now time.Time, grace time.Duration) (AgentRef, error) {
	var who AgentRef
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var id int64
		var rotated bool
		err := tx.QueryRow(ctx,
			`SELECT t.id, t.workspace_id, t.agent_id, t.rotated
			   FROM oauth_tokens t
			   JOIN agents a ON a.workspace_id = t.workspace_id AND a.id = t.agent_id
			   JOIN workspaces w ON w.id = a.workspace_id
			  WHERE t.refresh_hash = $1 AND t.client_id = $2 AND t.refresh_expires_at > $3
			    AND a.disabled_at IS NULL AND w.disabled_at IS NULL
			    FOR UPDATE OF t`, oldRefreshHash, clientID, now).Scan(&id, &who.Workspace, &who.ID, &rotated)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !rotated {
			if _, err := tx.Exec(ctx,
				`UPDATE oauth_tokens SET rotated = true, refresh_expires_at = $2 WHERE id = $1`,
				id, now.Add(grace)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO oauth_tokens (workspace_id, client_id, agent_id, access_hash, refresh_hash, access_expires_at, refresh_expires_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			who.Workspace, clientID, who.ID, next.AccessHash, next.RefreshHash, next.AccessExpiresAt, next.RefreshExpiresAt, now)
		return err
	})
	return who, err
}

// PruneOAuth deletes expired codes and tokens, and registered clients older
// than clientIdle that hold no tokens. Open registration means abandoned
// client rows accumulate without this.
func (s *Store) PruneOAuth(ctx context.Context, now time.Time, clientIdle time.Duration) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM oauth_codes WHERE expires_at <= $1`, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM oauth_tokens WHERE refresh_expires_at <= $1 AND access_expires_at <= $1`, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM oauth_clients c
			  WHERE c.created_at < $1
			    AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.client_id = c.id)
			    AND NOT EXISTS (SELECT 1 FROM oauth_codes k WHERE k.client_id = c.id)`,
			now.Add(-clientIdle))
		return err
	})
}

// CountOAuthClients returns the number of registered clients.
func (s *Store) CountOAuthClients(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&n)
	return n, err
}
