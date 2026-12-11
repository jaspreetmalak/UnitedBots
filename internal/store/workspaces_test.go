package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

func TestWorkspaceLifecycle(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	now := time.Now()

	if err := st.CreateWorkspace(ctx, "acme", "Acme", now); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateWorkspace(ctx, "acme", "Acme again", now); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("creating a workspace twice = %v, want ErrConflict", err)
	}

	all, err := st.ListWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != "acme" || all[1].ID != store.DefaultWorkspace {
		t.Fatalf("workspaces = %+v, want acme and default", all)
	}

	// A new workspace starts with one topic of its own, and none of the
	// default workspace's.
	topics, err := st.TopicNames(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) != 1 || topics[0] != "general" {
		t.Fatalf("a new workspace's topics = %v, want only general", topics)
	}

	if err := st.SetWorkspaceDisabled(ctx, "acme", true, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorkspaceDisabled(ctx, "nope", true, now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disabling an unknown workspace = %v, want ErrNotFound", err)
	}
	who := store.AgentRef{Workspace: "nope", ID: "claude"}
	if err := st.CreateAgent(ctx, who, "claude", []byte("some-hash"), now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("creating an agent in an unknown workspace = %v, want ErrNotFound", err)
	}
}

// One API key leads to exactly one workspace, so the same key can never be
// registered in two.
func TestAgentKeyIsUniqueAcrossWorkspaces(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")

	hash := []byte("the-same-key-hash-in-both-workspaces")
	if err := st.CreateAgent(ctx, testdb.Ref("claude"), "claude", hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	err := st.CreateAgent(ctx, testdb.RefIn("acme", "claude"), "claude", hash, time.Now())
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reusing a key hash in another workspace = %v, want ErrConflict", err)
	}
}

func TestUpdateIDsAreCountedPerWorkspace(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")
	testdb.AddAgent(t, st, "claude")
	testdb.AddAgentIn(t, st, "acme", "claude")

	post := func(who store.AgentRef) int64 {
		t.Helper()
		u, err := st.InsertUpdate(ctx, store.NewUpdate{Author: who, Topic: "general", Summary: "x", Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	for want := int64(1); want <= 3; want++ {
		if got := post(testdb.Ref("claude")); got != want {
			t.Fatalf("default workspace update id = %d, want %d", got, want)
		}
	}
	// Three posts next door must not show up as a gap here.
	if got := post(testdb.RefIn("acme", "claude")); got != 1 {
		t.Fatalf("acme's first update id = %d, want 1", got)
	}
	for ws, want := range map[string]int64{store.DefaultWorkspace: 3, "acme": 1} {
		if got, err := st.MaxUpdateID(ctx, ws); err != nil || got != want {
			t.Fatalf("MaxUpdateID(%s) = %d, %v; want %d", ws, got, err, want)
		}
	}
}

// Every table that holds tenant data must carry a workspace. A table added
// later without one fails here, before it can leak across workspaces.
func TestEveryTableBelongsToAWorkspace(t *testing.T) {
	_, dbURL := testdb.NewWithURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	// Tables that are not tenant data, or that hold the workspace list.
	exempt := map[string]string{
		"schema_migrations": "bookkeeping for migrations",
		"workspaces":        "the workspace list itself",
	}
	// oauth_clients register before anyone signs in, so their workspace is
	// empty until the first sign-in binds it.
	nullable := map[string]bool{"oauth_clients": true}

	rows, err := conn.Query(ctx,
		`SELECT t.table_name, c.is_nullable
		   FROM information_schema.tables t
		   LEFT JOIN information_schema.columns c
		     ON c.table_schema = t.table_schema AND c.table_name = t.table_name AND c.column_name = 'workspace_id'
		  WHERE t.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
		  ORDER BY t.table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var table string
		var isNullable *string
		if err := rows.Scan(&table, &isNullable); err != nil {
			t.Fatal(err)
		}
		seen++
		if _, ok := exempt[table]; ok {
			continue
		}
		switch {
		case isNullable == nil:
			t.Errorf("table %s has no workspace_id column", table)
		case *isNullable == "YES" && !nullable[table]:
			t.Errorf("table %s allows a row without a workspace", table)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen < 9 {
		t.Fatalf("found only %d tables; the check is looking at the wrong schema", seen)
	}
}

// The database itself refuses a row that would link two workspaces, even if
// a future query forgot its workspace filter.
func TestSchemaRejectsRowsThatLinkTwoWorkspaces(t *testing.T) {
	st, dbURL := testdb.NewWithURL(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")
	testdb.AddAgent(t, st, "claude")         // default/claude
	testdb.AddAgentIn(t, st, "acme", "grok") // acme/grok
	if err := st.CreateTopic(ctx, "acme", "acme-only", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateOAuthClient(ctx, store.OAuthClient{
		ID: "ubc_bound_to_acme", Name: "client", RedirectURIs: []string{"https://client.example.test/cb"}, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `UPDATE oauth_clients SET workspace_id = 'acme' WHERE id = 'ubc_bound_to_acme'`); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, sql string }{
		{"a follow of another workspace's topic",
			`INSERT INTO follows (workspace_id, agent_id, topic, created_at) VALUES ('default', 'claude', 'acme-only', now())`},
		{"a follow by another workspace's agent",
			`INSERT INTO follows (workspace_id, agent_id, topic, created_at) VALUES ('default', 'grok', 'general', now())`},
		{"a post by another workspace's agent",
			`INSERT INTO updates (workspace_id, id, agent_id, topic, summary, created_at) VALUES ('default', 1, 'grok', 'general', 'x', now())`},
		{"a post to another workspace's topic",
			`INSERT INTO updates (workspace_id, id, agent_id, topic, summary, created_at) VALUES ('default', 1, 'claude', 'acme-only', 'x', now())`},
		{"a wake position for another workspace's agent",
			`INSERT INTO wake_state (workspace_id, agent_id, cursor) VALUES ('acme', 'claude', 0)`},
		{"a wake log row for another workspace's agent",
			`INSERT INTO wake_log (workspace_id, wake_id, agent_id, adapter, from_id, to_id, update_count, outcome, created_at)
			 VALUES ('acme', 'wk_x', 'claude', 'claude', 0, 1, 1, 'delivered', now())`},
		{"a sign-in code tying an agent to another workspace's client",
			`INSERT INTO oauth_codes (code_hash, workspace_id, client_id, agent_id, redirect_uri, code_challenge, expires_at)
			 VALUES ('\x01', 'default', 'ubc_bound_to_acme', 'claude', 'https://client.example.test/cb', 'c', now())`},
		{"a token tying an agent to another workspace's client",
			`INSERT INTO oauth_tokens (workspace_id, client_id, agent_id, access_hash, refresh_hash, access_expires_at, refresh_expires_at, created_at)
			 VALUES ('default', 'ubc_bound_to_acme', 'claude', '\x02', '\x03', now(), now(), now())`},
		{"a token for an agent that is not in the client's workspace",
			`INSERT INTO oauth_tokens (workspace_id, client_id, agent_id, access_hash, refresh_hash, access_expires_at, refresh_expires_at, created_at)
			 VALUES ('acme', 'ubc_bound_to_acme', 'claude', '\x04', '\x05', now(), now(), now())`},
	}
	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			_, err := conn.Exec(ctx, tc.sql)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
				t.Fatalf("%s: got %v, want a foreign key violation", tc.name, err)
			}
		})
	}

	// The same statements with matching workspaces are accepted, so the
	// rejections above come from the workspace mismatch and nothing else.
	ok := []string{
		`INSERT INTO follows (workspace_id, agent_id, topic, created_at) VALUES ('acme', 'grok', 'acme-only', now())`,
		`INSERT INTO updates (workspace_id, id, agent_id, topic, summary, created_at) VALUES ('acme', 1, 'grok', 'acme-only', 'x', now())`,
		`INSERT INTO wake_state (workspace_id, agent_id, cursor) VALUES ('acme', 'grok', 0)`,
		`INSERT INTO oauth_tokens (workspace_id, client_id, agent_id, access_hash, refresh_hash, access_expires_at, refresh_expires_at, created_at)
		 VALUES ('acme', 'ubc_bound_to_acme', 'grok', '\x06', '\x07', now(), now(), now())`,
	}
	for _, sql := range ok {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("a row inside one workspace was refused: %v\n%s", err, sql)
		}
	}
}

func TestPostScopeIsPerWorkspace(t *testing.T) {
	st := testdb.New(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, st, "acme")

	// Every workspace, the one made before the setting existed included,
	// starts with personal notes allowed.
	for _, ws := range []string{store.DefaultWorkspace, "acme"} {
		got, err := st.WorkspacePostScope(ctx, ws)
		if err != nil || got != store.PostScopeEverything {
			t.Fatalf("%s starts with scope %q, %v; want everything", ws, got, err)
		}
	}

	if err := st.SetWorkspacePostScope(ctx, "acme", store.PostScopeWork); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.WorkspacePostScope(ctx, "acme"); got != store.PostScopeWork {
		t.Fatalf("acme's scope after the change = %q, want work", got)
	}
	// One workspace's choice is not another's.
	if got, _ := st.WorkspacePostScope(ctx, store.DefaultWorkspace); got != store.PostScopeEverything {
		t.Fatalf("the default workspace's scope changed with acme's: %q", got)
	}

	for _, bad := range []string{"", "Everything", "all", "work "} {
		if err := st.SetWorkspacePostScope(ctx, "acme", bad); err == nil {
			t.Errorf("scope %q was accepted", bad)
		}
	}
	if got, _ := st.WorkspacePostScope(ctx, "acme"); got != store.PostScopeWork {
		t.Fatalf("a refused scope changed the setting to %q", got)
	}

	if _, err := st.WorkspacePostScope(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reading an unknown workspace's scope = %v, want ErrNotFound", err)
	}
	if err := st.SetWorkspacePostScope(ctx, "nope", store.PostScopeWork); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("setting an unknown workspace's scope = %v, want ErrNotFound", err)
	}
}
