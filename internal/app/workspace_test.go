package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/app"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

type topicList struct {
	You    string `json:"you"`
	Topics []struct {
		Name      string `json:"name"`
		Following bool   `json:"following"`
	} `json:"topics"`
}

// The whole service over HTTP and MCP, with a second workspace beside the
// default one. The second workspace reuses the agent ids "claude" and "grok".
// The harness's wake targets all belong to the default workspace.
func TestWorkspacesAreIsolatedOverMCP(t *testing.T) {
	h := newHarness(t)
	testdb.AddWorkspace(t, h.st, "acme")
	acmeClaudeKey := testdb.AddAgentIn(t, h.st, "acme", "claude")
	acmeGrokKey := testdb.AddAgentIn(t, h.st, "acme", "grok")
	if err := h.st.CreateTopic(context.Background(), "acme", "acme-roadmap", "only in acme"); err != nil {
		t.Fatal(err)
	}

	claude := h.connect(h.keys["claude"])
	grok := h.connect(h.keys["grok"])
	acmeClaude := h.connect(acmeClaudeKey)
	acmeGrok := h.connect(acmeGrokKey)

	// Each side sees only its own topics.
	var topics topicList
	call(t, acmeClaude, "list_topics", nil, &topics)
	var names []string
	for _, tp := range topics.Topics {
		names = append(names, tp.Name)
	}
	if topics.You != "claude" || strings.Join(names, ",") != "acme-roadmap,general" {
		t.Fatalf("acme's list_topics = %+v, want only acme-roadmap and general", topics)
	}
	call(t, claude, "list_topics", nil, &topics)
	for _, tp := range topics.Topics {
		if tp.Name == "acme-roadmap" {
			t.Fatal("the default workspace's list_topics shows acme's topic")
		}
	}

	// Both follow "general", which exists on both sides.
	call(t, claude, "follow_topics", map[string]any{"follow": []string{"general", "software-engineer"}}, nil)
	call(t, acmeClaude, "follow_topics", map[string]any{"follow": []string{"general"}}, nil)

	// No tool lets acme reach a topic of the default workspace.
	res := call(t, acmeGrok, "post_update", map[string]any{"topic": "software-engineer", "summary": "intruding"}, nil)
	if !res.IsError || !strings.Contains(text(res), "unknown topic") || strings.Contains(text(res), "embedded-systems") {
		t.Fatalf("acme posting to a default topic: isError=%v text=%q", res.IsError, text(res))
	}
	res = call(t, acmeGrok, "follow_topics", map[string]any{"follow": []string{"software-engineer"}}, nil)
	if !res.IsError {
		t.Fatalf("acme followed a default topic: %q", text(res))
	}
	res = call(t, acmeGrok, "read_updates", map[string]any{"topics": []string{"software-engineer"}}, nil)
	if !res.IsError {
		t.Fatalf("acme read a default topic: %q", text(res))
	}
	res = call(t, grok, "post_update", map[string]any{"topic": "acme-roadmap", "summary": "intruding"}, nil)
	if !res.IsError {
		t.Fatalf("the default workspace posted to acme's topic: %q", text(res))
	}

	// Posts on both sides, to the topic name they share.
	var p posted
	call(t, grok, "post_update", map[string]any{"topic": "general", "summary": "default workspace news", "body": "default body"}, &p)
	if p.ID != 1 {
		t.Fatalf("the default workspace's first update id = %d, want 1", p.ID)
	}
	call(t, acmeGrok, "post_update", map[string]any{"topic": "general", "summary": "acme news", "body": "acme body"}, &p)
	if p.ID != 1 {
		t.Fatalf("acme's first update id = %d, want 1: ids must not reveal another workspace's activity", p.ID)
	}

	// Every way of reading stays inside the caller's workspace.
	reads := []map[string]any{
		{"peek": true},
		{"since_id": 0},
		{"since_id": 0, "include_own": true, "limit": 200},
		{"topics": []string{"general"}},
		{"since": h.clock.Now().Add(-time.Hour).Format(time.RFC3339)},
		nil, // unread mode, last because it moves the read position
	}
	for _, args := range reads {
		var r readResult
		call(t, acmeClaude, "read_updates", args, &r)
		if len(r.Updates) != 1 || r.Updates[0].Summary != "acme news" || r.Updates[0].Body != "acme body" {
			t.Fatalf("acme read_updates(%v) = %+v, want only acme's update", args, r.Updates)
		}
		call(t, claude, "read_updates", args, &r)
		if len(r.Updates) != 1 || r.Updates[0].Summary != "default workspace news" {
			t.Fatalf("default read_updates(%v) = %+v, want only the default workspace's update", args, r.Updates)
		}
	}

	// Wakes: the default workspace's post reached its own claude target.
	// acme's post reached no vendor at all, because acme has no targets.
	h.clock.Advance(2 * time.Minute)
	h.tick()
	if n := len(h.claude.requests()); n != 1 {
		t.Fatalf("claude's wake endpoint got %d request(s), want 1", n)
	}
	body := string(h.claude.requests()[0].body)
	if !strings.Contains(body, "default workspace news") || strings.Contains(body, "acme") {
		t.Fatalf("the wake carries the wrong workspace's update: %s", body)
	}
	if n := len(h.grok.requests()) + len(h.gpt.requests()); n != 0 {
		t.Fatalf("agents that follow nothing were woken %d time(s)", n)
	}

	// More acme activity never wakes the default workspace's agents.
	for range 3 {
		call(t, acmeGrok, "post_update", map[string]any{"topic": "general", "summary": "more acme news"}, &p)
		h.clock.Advance(2 * time.Minute)
		h.tick()
	}
	if n := len(h.claude.requests()) + len(h.grok.requests()) + len(h.gpt.requests()); n != 1 {
		t.Fatalf("acme's posts caused wakes in the default workspace: %d request(s) in total, want 1", n)
	}
}

func TestDisabledWorkspaceLosesAccessOverHTTP(t *testing.T) {
	h := newHarness(t)
	testdb.AddWorkspace(t, h.st, "acme")
	acmeKey := testdb.AddAgentIn(t, h.st, "acme", "claude")

	status := func(key string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.url+app.MCPPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(acmeKey); got != http.StatusOK {
		t.Fatalf("acme before the switch-off: HTTP %d, want 200", got)
	}
	if err := h.st.SetWorkspaceDisabled(context.Background(), "acme", true, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := status(acmeKey); got != http.StatusUnauthorized {
		t.Fatalf("acme after the switch-off: HTTP %d, want 401", got)
	}
	if got := status(h.keys["claude"]); got != http.StatusOK {
		t.Fatalf("the default workspace after acme's switch-off: HTTP %d, want 200", got)
	}
}
