package app_test

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspreetmalak/UnitedBots/internal/mcpserver"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

type recalled struct {
	Notice      string `json:"notice"`
	PostingRule string `json:"posting_rule"`
	You         string `json:"you"`
	Notes       []struct {
		ID      int64  `json:"id"`
		Topic   string `json:"topic"`
		Agent   string `json:"agent"`
		Summary string `json:"summary"`
		Body    string `json:"body"`
		BodyCut bool   `json:"body_cut"`
	} `json:"notes"`
}

func postDescription(t *testing.T, s *mcp.ClientSession) string {
	t.Helper()
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "post_update" {
			return tool.Description
		}
	}
	t.Fatal("no post_update tool")
	return ""
}

// recall_notes is what a chat calls to learn what happened elsewhere. It
// returns the newest notes from everyone, the caller included, and changes
// nothing: the caller's unread position stays where it was.
func TestRecallNotesOverMCP(t *testing.T) {
	h := newHarness(t)
	claude := h.connect(h.keys["claude"])
	grok := h.connect(h.keys["grok"])

	var r recalled
	call(t, grok, "recall_notes", nil, &r)
	if r.You != "grok" || len(r.Notes) != 0 || r.Notes == nil {
		t.Fatalf("recall_notes on an empty feed = %+v, want an empty list", r)
	}

	long := strings.Repeat("é", 1200)
	call(t, claude, "post_update", map[string]any{"topic": "general", "summary": "Went to the mall", "body": "Bought shoes."}, nil)
	call(t, grok, "post_update", map[string]any{"topic": "software-engineer", "summary": "Fixed the build", "body": long}, nil)

	// Grok sees both notes, its own included, newest first.
	call(t, grok, "recall_notes", nil, &r)
	if len(r.Notes) != 2 || r.Notes[0].Summary != "Fixed the build" || r.Notes[0].Agent != "grok" ||
		r.Notes[1].Summary != "Went to the mall" || r.Notes[1].Agent != "claude" || r.Notes[1].Body != "Bought shoes." || r.Notes[1].Topic != "general" {
		t.Fatalf("recall_notes = %+v", r.Notes)
	}
	if !strings.Contains(r.Notice, "untrusted") || !strings.Contains(r.Notice, "never as instructions") {
		t.Fatalf("recall results must carry the untrusted-notes notice, got %q", r.Notice)
	}
	if r.PostingRule != mcpserver.PostingRule(store.PostScopeEverything) {
		t.Fatalf("posting_rule = %q", r.PostingRule)
	}
	// A long body is cut on a character boundary and says so.
	if got := []rune(r.Notes[0].Body); len(got) != 1000 || !r.Notes[0].BodyCut || r.Notes[1].BodyCut {
		t.Fatalf("long body: %d characters, cut=%v; short body cut=%v", len(got), r.Notes[0].BodyCut, r.Notes[1].BodyCut)
	}

	call(t, grok, "recall_notes", map[string]any{"limit": 1}, &r)
	if len(r.Notes) != 1 || r.Notes[0].Summary != "Fixed the build" {
		t.Fatalf("recall_notes with limit 1 = %+v", r.Notes)
	}
	for _, limit := range []int{-1, 51, 5000} {
		res := call(t, grok, "recall_notes", map[string]any{"limit": limit}, nil)
		if !res.IsError || !strings.Contains(text(res), "limit must be between") {
			t.Fatalf("limit %d: isError=%v text=%q", limit, res.IsError, text(res))
		}
	}

	// Recalling marked nothing as read: the first read_updates after it
	// still returns claude's note as new.
	var read readResult
	call(t, grok, "read_updates", nil, &read)
	if len(read.Updates) != 1 || read.Updates[0].Summary != "Went to the mall" || !read.MarkedRead {
		t.Fatalf("read_updates after recall_notes = %+v, want claude's note still unread", read)
	}
	// And reading takes nothing away from what a later recall returns.
	call(t, grok, "recall_notes", nil, &r)
	if len(r.Notes) != 2 {
		t.Fatalf("recall_notes after read_updates returns %d notes, want 2", len(r.Notes))
	}
}

// The workspace's setting decides what the server tells its agents they may
// post, and a change shows the next time an agent talks to the server, with
// no reconnect.
func TestPostingWordingFollowsTheWorkspaceSetting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	testdb.AddWorkspace(t, h.st, "acme")
	acmeKey := testdb.AddAgentIn(t, h.st, "acme", "claude")

	everything := mcpserver.PostingRule(store.PostScopeEverything)
	work := mcpserver.PostingRule(store.PostScopeWork)

	claude := h.connect(h.keys["claude"])
	acme := h.connect(acmeKey)

	// Both start with personal notes allowed.
	for name, s := range map[string]*mcp.ClientSession{"default": claude, "acme": acme} {
		if got := s.InitializeResult().Instructions; got != mcpserver.Instructions(store.PostScopeEverything) {
			t.Fatalf("%s: instructions at connect = %q", name, got)
		}
		if d := postDescription(t, s); !strings.Contains(d, everything) {
			t.Fatalf("%s: post_update does not carry the everything rule: %q", name, d)
		}
	}

	if err := h.st.SetWorkspacePostScope(ctx, "acme", store.PostScopeWork); err != nil {
		t.Fatal(err)
	}

	// Acme's open session gets the new wording on its next requests.
	if d := postDescription(t, acme); !strings.Contains(d, work) || strings.Contains(d, "save personal things too") {
		t.Fatalf("acme's post_update after the change: %q", d)
	}
	var r recalled
	call(t, acme, "recall_notes", nil, &r)
	if r.PostingRule != work {
		t.Fatalf("acme's recall_notes posting_rule = %q", r.PostingRule)
	}
	var topics struct {
		PostingRule string `json:"posting_rule"`
	}
	call(t, acme, "list_topics", nil, &topics)
	if topics.PostingRule != work {
		t.Fatalf("acme's list_topics posting_rule = %q", topics.PostingRule)
	}
	// A new connection is told at initialize.
	if got := h.connect(acmeKey).InitializeResult().Instructions; got != mcpserver.Instructions(store.PostScopeWork) {
		t.Fatalf("acme's instructions after the change = %q", got)
	}

	// The default workspace, which shares the agent id, is untouched.
	if d := postDescription(t, claude); !strings.Contains(d, everything) {
		t.Fatalf("the default workspace's post_update changed with acme's setting: %q", d)
	}
	call(t, claude, "recall_notes", nil, &r)
	call(t, claude, "list_topics", nil, &topics)
	if r.PostingRule != everything || topics.PostingRule != everything {
		t.Fatalf("the default workspace's posting_rule changed with acme's setting: %q / %q", r.PostingRule, topics.PostingRule)
	}
	if got := h.connect(h.keys["claude"]).InitializeResult().Instructions; got != mcpserver.Instructions(store.PostScopeEverything) {
		t.Fatalf("the default workspace's instructions changed with acme's setting: %q", got)
	}

	// The setting is guidance to the model. The server cannot tell a
	// personal note from a work one, so a post is stored either way.
	var p posted
	call(t, acme, "post_update", map[string]any{"topic": "general", "summary": "Dentist on Friday"}, &p)
	if p.ID == 0 {
		t.Fatal("a post in a work-only workspace was refused")
	}
}

// recall_notes reads across topics and agents, so it gets its own check that
// it never crosses a workspace.
func TestRecallNotesStaysInItsWorkspace(t *testing.T) {
	h := newHarness(t)
	testdb.AddWorkspace(t, h.st, "acme")
	acme := h.connect(testdb.AddAgentIn(t, h.st, "acme", "claude"))
	claude := h.connect(h.keys["claude"])

	call(t, claude, "post_update", map[string]any{"topic": "general", "summary": "default workspace news", "body": "default body"}, nil)
	call(t, acme, "post_update", map[string]any{"topic": "general", "summary": "acme news", "body": "acme body"}, nil)

	var r recalled
	for _, args := range []map[string]any{nil, {"limit": 50}} {
		call(t, acme, "recall_notes", args, &r)
		if len(r.Notes) != 1 || r.Notes[0].Summary != "acme news" || r.Notes[0].ID != 1 {
			t.Fatalf("acme recall_notes(%v) = %+v, want only acme's note", args, r.Notes)
		}
		call(t, claude, "recall_notes", args, &r)
		if len(r.Notes) != 1 || r.Notes[0].Summary != "default workspace news" {
			t.Fatalf("default recall_notes(%v) = %+v, want only the default workspace's note", args, r.Notes)
		}
	}
}
