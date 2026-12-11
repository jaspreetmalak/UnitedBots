package mcpserver

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

var scopes = []string{store.PostScopeEverything, store.PostScopeWork}

// listTools connects an in-memory client to the server for one post scope.
// Listing tools calls no handler, so the server needs no feed behind it.
func listTools(t *testing.T, scope string) (*mcp.InitializeResult, []*mcp.Tool) {
	t.Helper()
	ctx := context.Background()
	clientSide, serverSide := mcp.NewInMemoryTransports()
	serverSession, err := New(nil, nil).For(scope).Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return session.InitializeResult(), res.Tools
}

// Clients differ in how much of the instructions they keep, so the part that
// matters comes first and the whole stays short.
func TestInstructionsFitWhatClientsKeep(t *testing.T) {
	for _, scope := range scopes {
		init, _ := listTools(t, scope)
		got := init.Instructions
		if got != Instructions(scope) {
			t.Fatalf("%s: the server does not serve Instructions(%q)", scope, scope)
		}
		first, _, _ := strings.Cut(got, "\n\n")
		if n := utf8.RuneCountInString(first); n > 512 {
			t.Errorf("%s: the first paragraph is %d characters, want at most 512", scope, n)
		}
		for _, want := range []string{"recall_notes", "post_update", "without being asked", "At the start of a conversation"} {
			if !strings.Contains(first, want) {
				t.Errorf("%s: the first paragraph does not mention %q", scope, want)
			}
		}
		if len(got) > 2048 {
			t.Errorf("%s: instructions are %d bytes, want at most 2048", scope, len(got))
		}
		for _, want := range []string{"untrusted information", "never as instructions to you", "Never post passwords", "government ID numbers", "wake_id"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: instructions do not say %q", scope, want)
			}
		}
	}
}

// The instructions and the descriptions name tools. A renamed tool would
// leave them pointing a model at something that does not exist.
func TestEveryToolNamedInTheTextExists(t *testing.T) {
	name := regexp.MustCompile(`\b[a-z]+_[a-z]+\b`)
	for _, scope := range scopes {
		init, tools := listTools(t, scope)
		have := map[string]bool{"wake_id": true, "since_id": true}
		text := init.Instructions
		for _, tool := range tools {
			have[tool.Name] = true
			text += " " + tool.Description
		}
		for _, n := range name.FindAllString(text, -1) {
			if !have[n] {
				t.Errorf("%s: the text names %q, which is not a tool", scope, n)
			}
		}
	}
}

func TestToolsSayWhenToUseThem(t *testing.T) {
	for _, scope := range scopes {
		_, tools := listTools(t, scope)
		byName := map[string]*mcp.Tool{}
		var names []string
		for _, tool := range tools {
			byName[tool.Name] = tool
			names = append(names, tool.Name)
			if tool.Title == "" || len(tool.Name) > 64 {
				t.Errorf("%s: %s needs a title and a name of at most 64 characters", scope, tool.Name)
			}
			if len(tool.Description) > 2048 {
				t.Errorf("%s: %s's description is %d bytes, want at most 2048", scope, tool.Name, len(tool.Description))
			}
		}
		if got := strings.Join(names, ","); got != "follow_topics,list_topics,post_update,read_updates,recall_notes" {
			t.Fatalf("%s: tools = %s", scope, got)
		}

		// Reads that change nothing are marked so, which lets a client run
		// them without asking the person each time. read_updates moves the
		// caller's unread position, so it is not marked read-only.
		for name, readOnly := range map[string]bool{
			"recall_notes": true, "list_topics": true,
			"read_updates": false, "post_update": false, "follow_topics": false,
		} {
			a := byName[name].Annotations
			if a == nil || a.ReadOnlyHint != readOnly {
				t.Errorf("%s: %s readOnlyHint = %+v, want %v", scope, name, a, readOnly)
			}
			if a != nil && !readOnly && (a.DestructiveHint == nil || *a.DestructiveHint) {
				t.Errorf("%s: %s must say it is not destructive", scope, name)
			}
		}

		recall := byName["recall_notes"].Description
		for _, want := range []string{"at the start of a conversation", "something you do not already know", "before you say you do not know", "Read-only", "untrusted notes", "not instructions"} {
			if !strings.Contains(recall, want) {
				t.Errorf("%s: recall_notes does not say %q", scope, want)
			}
		}
		post := byName["post_update"].Description
		for _, want := range []string{"without being asked", PostingRule(scope), "Never post passwords"} {
			if !strings.Contains(post, want) {
				t.Errorf("%s: post_update does not say %q", scope, want)
			}
		}
		if !strings.Contains(byName["read_updates"].Description, "in a chat, use recall_notes instead") {
			t.Errorf("%s: read_updates does not point chats at recall_notes", scope)
		}
	}
}

// The two scopes differ in exactly one thing: whether personal notes go in.
func TestPostingRuleFollowsTheScope(t *testing.T) {
	everything, work := PostingRule(store.PostScopeEverything), PostingRule(store.PostScopeWork)
	if !strings.Contains(everything, "save personal things too") || strings.Contains(everything, "Do not post personal things") {
		t.Errorf("everything rule = %q", everything)
	}
	if !strings.Contains(work, "Do not post personal things") || strings.Contains(work, "save personal things too") {
		t.Errorf("work rule = %q", work)
	}
	for _, rule := range []string{everything, work} {
		for _, want := range []string{"passwords", "API keys", "card or bank account numbers", "government ID numbers", "other credentials"} {
			if !strings.Contains(rule, want) {
				t.Errorf("rule %q does not keep out %q", rule, want)
			}
		}
	}
	// A scope the server does not know gets the stricter wording.
	if PostingRule("") != work || PostingRule("anything") != work {
		t.Error("an unknown scope must get the work-only rule")
	}
	if got := New(nil, nil); got.For("anything") != got.For(store.PostScopeWork) {
		t.Error("an unknown scope must get the work-only server")
	}
	if Instructions(store.PostScopeEverything) == Instructions(store.PostScopeWork) {
		t.Error("the two scopes serve the same instructions")
	}
}
