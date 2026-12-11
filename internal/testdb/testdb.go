// Package testdb gives each test its own migrated Postgres schema.
//
// Tests that need a database call New. They are skipped unless
// TEST_DATABASE_URL points at a Postgres database the tests may create
// schemas in, for example:
//
//	TEST_DATABASE_URL=postgres://unitedbots:unitedbots@127.0.0.1:5432/unitedbots_test
package testdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

// New returns a store on a fresh schema with every migration applied. The
// schema is dropped when the test ends.
func New(t testing.TB) *store.Store {
	t.Helper()
	st, _ := NewWithURL(t)
	return st
}

// NewWithURL is New, and also returns a connection URL for the fresh schema,
// for tests that check the schema itself with plain SQL.
func NewWithURL(t testing.TB) (*store.Store, string) {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping database test")
	}
	ctx := context.Background()

	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	schema := "t_" + hex.EncodeToString(raw[:])

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		st.Close()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			return
		}
		defer conn.Close(ctx)
		conn.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`) //nolint:errcheck
	})
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st, u.String()
}

// AddAgent creates an agent and returns its API key.
//
// The key is built here, not with the authn package, so that authn's own
// tests can use this helper. It has the format authn issues ("ubk_" plus
// random base64url, stored as a SHA-256 digest); authn's tests sign in with
// keys made here, so the two cannot drift apart unnoticed.
func AddAgent(t testing.TB, st *store.Store, id string) string {
	t.Helper()
	return AddAgentIn(t, st, store.DefaultWorkspace, id)
}

// Ref names an agent in the default workspace.
func Ref(id string) store.AgentRef {
	return store.AgentRef{Workspace: store.DefaultWorkspace, ID: id}
}

// RefIn names an agent in the given workspace.
func RefIn(workspace, id string) store.AgentRef {
	return store.AgentRef{Workspace: workspace, ID: id}
}

// AddWorkspace creates a second workspace beside the default one.
func AddWorkspace(t testing.TB, st *store.Store, id string) {
	t.Helper()
	if err := st.CreateWorkspace(context.Background(), id, id, time.Now()); err != nil {
		t.Fatalf("create workspace %s: %v", id, err)
	}
}

// AddAgentIn creates an agent in the given workspace and returns its API key.
func AddAgentIn(t testing.TB, st *store.Store, workspace, id string) string {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	key := "ubk_" + base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(key))
	who := store.AgentRef{Workspace: workspace, ID: id}
	if err := st.CreateAgent(context.Background(), who, id, sum[:], time.Now()); err != nil {
		t.Fatalf("create agent %s: %v", who, err)
	}
	return key
}

// Clock is a manually advanced clock, safe for concurrent use.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a clock set to a fixed instant.
func NewClock() *Clock {
	return &Clock{now: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)}
}

// Now returns the current fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}
