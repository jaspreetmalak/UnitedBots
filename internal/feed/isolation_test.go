package feed_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// twoWorkspaces builds the default workspace and a second one, "acme", that
// deliberately reuses the same agent ids and the topic name "general". Every
// test below would pass trivially if the names differed; they must hold when
// only the workspace tells the two sides apart.
func twoWorkspaces(t *testing.T) (fixture, store.AgentRef, store.AgentRef) {
	t.Helper()
	f := newFixture(t) // default: claude, grok, chatgpt
	testdb.AddWorkspace(t, f.st, "acme")
	for _, id := range []string{"claude", "grok"} {
		testdb.AddAgentIn(t, f.st, "acme", id)
	}
	return f, testdb.Ref("claude"), testdb.RefIn("acme", "claude")
}

func (f fixture) postAs(t *testing.T, who store.AgentRef, topic, summary string) store.Update {
	t.Helper()
	u, err := f.svc.Post(context.Background(), who, feed.PostInput{Topic: topic, Summary: summary, Body: "body of " + summary})
	if err != nil {
		t.Fatalf("post as %s: %v", who, err)
	}
	f.clock.Advance(time.Second)
	return u
}

func TestWorkspaceCannotReadAnothersUpdates(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()
	start := f.clock.Now()

	f.postAs(t, testdb.Ref("grok"), "general", "default secret one")
	f.postAs(t, testdb.Ref("grok"), "software-engineer", "default secret two")
	f.postAs(t, testdb.RefIn("acme", "grok"), "general", "acme note")

	zero := int64(0)
	// Unread mode comes last, because it moves the reader's position.
	reads := []struct {
		name string
		in   feed.ReadInput
	}{
		{"peek", feed.ReadInput{Peek: true}},
		{"since id 0", feed.ReadInput{SinceID: &zero}},
		{"since a time", feed.ReadInput{Since: &start}},
		{"by topic", feed.ReadInput{Topics: []string{"general"}}},
		{"including own", feed.ReadInput{SinceID: &zero, IncludeOwn: true}},
		{"largest page", feed.ReadInput{SinceID: &zero, Limit: feed.MaxLimit}},
		{"topic and since 0", feed.ReadInput{SinceID: &zero, Topics: []string{"general"}, IncludeOwn: true}},
		{"unread", feed.ReadInput{}},
	}
	for _, tc := range reads {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			in := tc.in
			res, err := f.svc.Read(ctx, theirs, in)
			if err != nil {
				t.Fatal(err)
			}
			if got := summaries(res.Updates); got != "acme note" {
				t.Fatalf("acme read %q, want only its own workspace's note", got)
			}
			res, err = f.svc.Read(ctx, mine, in)
			if err != nil {
				t.Fatal(err)
			}
			if got := summaries(res.Updates); strings.Contains(got, "acme") {
				t.Fatalf("the default workspace read acme's note: %q", got)
			}
		})
	}

	// Asking for a topic that exists only next door is an error that names
	// only the caller's own topics.
	_, err := f.svc.Read(ctx, theirs, feed.ReadInput{Topics: []string{"software-engineer"}})
	if err == nil || !strings.Contains(err.Error(), "unknown topic") {
		t.Fatalf("reading another workspace's topic = %v, want unknown topic", err)
	}
	if strings.Contains(err.Error(), "embedded-systems") || strings.Contains(err.Error(), "senior-engineer") {
		t.Fatalf("the error lists another workspace's topics: %v", err)
	}
}

func TestWorkspaceCannotPostToOrFollowAnothersTopics(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()
	if err := f.st.CreateTopic(ctx, "acme", "acme-roadmap", "only in acme"); err != nil {
		t.Fatal(err)
	}

	// acme cannot post to a topic that exists only in the default workspace.
	_, err := f.svc.Post(ctx, theirs, feed.PostInput{Topic: "software-engineer", Summary: "intruding"})
	if err == nil || !strings.Contains(err.Error(), `unknown topic "software-engineer"`) {
		t.Fatalf("post to another workspace's topic = %v, want unknown topic", err)
	}
	if !strings.Contains(err.Error(), "acme-roadmap, general") || strings.Contains(err.Error(), "uiux-designer") {
		t.Fatalf("the error should list acme's topics and no others: %v", err)
	}
	// And the other way round.
	if _, err := f.svc.Post(ctx, mine, feed.PostInput{Topic: "acme-roadmap", Summary: "intruding"}); err == nil {
		t.Fatal("the default workspace posted to an acme-only topic")
	}
	if _, err := f.svc.Follow(ctx, theirs, []string{"software-engineer"}, nil); err == nil {
		t.Fatal("acme followed a topic of the default workspace")
	}
	if _, err := f.svc.Follow(ctx, mine, []string{"acme-roadmap"}, nil); err == nil {
		t.Fatal("the default workspace followed an acme-only topic")
	}

	// Nothing was written by the refused calls.
	for _, ws := range []string{store.DefaultWorkspace, "acme"} {
		if n, err := f.st.MaxUpdateID(ctx, ws); err != nil || n != 0 {
			t.Fatalf("workspace %s has %d update(s) after only refused posts (%v)", ws, n, err)
		}
	}

	// A post to "general", which exists in both, lands only in the
	// poster's own workspace.
	f.postAs(t, theirs, "general", "acme general")
	res, err := f.svc.Read(ctx, testdb.Ref("grok"), feed.ReadInput{Topics: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updates) != 0 {
		t.Fatalf("a post to acme's general showed up in the default workspace: %q", summaries(res.Updates))
	}
}

func TestTopicListsAndFollowsArePerWorkspace(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()
	if err := f.st.CreateTopic(ctx, "acme", "acme-roadmap", "only in acme"); err != nil {
		t.Fatal(err)
	}
	f.postAs(t, testdb.Ref("grok"), "general", "default post")

	names := func(who store.AgentRef) string {
		t.Helper()
		topics, err := f.svc.Topics(ctx, who)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tp := range topics {
			out = append(out, tp.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(theirs); got != "acme-roadmap,general" {
		t.Fatalf("acme sees topics %q, want only its own two", got)
	}
	if got := names(mine); strings.Contains(got, "acme-roadmap") {
		t.Fatalf("the default workspace sees acme's topic: %q", got)
	}

	// acme's "general" does not report the default workspace's activity.
	topics, err := f.svc.Topics(ctx, theirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, tp := range topics {
		if tp.LastUpdateID != 0 {
			t.Fatalf("acme's topic %s reports update #%d from another workspace", tp.Name, tp.LastUpdateID)
		}
	}

	// The two agents called "claude" keep separate follow lists.
	if _, err := f.svc.Follow(ctx, mine, []string{"general"}, nil); err != nil {
		t.Fatal(err)
	}
	following, err := f.svc.Follow(ctx, theirs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(following) != 0 {
		t.Fatalf("acme/claude follows %v after only default/claude followed a topic", following)
	}
	for _, tp := range topics {
		if tp.Following {
			t.Fatalf("acme/claude is shown as following %s", tp.Name)
		}
	}
}

func TestReadPositionsAndOwnPostsArePerWorkspace(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()

	// Both workspaces number their updates from 1.
	a := f.postAs(t, testdb.Ref("grok"), "general", "default one")
	b := f.postAs(t, testdb.RefIn("acme", "grok"), "general", "acme one")
	if a.ID != 1 || b.ID != 1 {
		t.Fatalf("update ids = %d and %d, want 1 in each workspace", a.ID, b.ID)
	}

	// default/claude reading does not mark anything read for acme/claude.
	if _, err := f.svc.Read(ctx, mine, feed.ReadInput{}); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Read(ctx, theirs, feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if summaries(res.Updates) != "acme one" || !res.CursorAdvanced {
		t.Fatalf("acme/claude's unread read = %q (advanced %v), want its own unread note", summaries(res.Updates), res.CursorAdvanced)
	}

	// "My own posts are left out" is matched by workspace and agent, not by
	// agent id alone: a post by default/claude is hidden from default/claude
	// only, and acme/claude's own post is hidden from acme/claude only.
	f.postAs(t, mine, "general", "by default claude")
	f.postAs(t, theirs, "general", "by acme claude")
	res, err = f.svc.Read(ctx, testdb.RefIn("acme", "grok"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(res.Updates); got != "by acme claude" {
		t.Fatalf("acme/grok read %q, want only acme/claude's post", got)
	}
}

func TestShadowWindowDoesNotCrossWorkspaces(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()

	// default/claude was just woken.
	err := f.st.FinishWake(ctx, store.WakeRecord{
		WakeID: "wk_default", Agent: mine, Adapter: "claude", ToID: 1, UpdateCount: 1,
		Outcome: store.WakeDelivered, HTTPStatus: 200, CreatedAt: f.clock.Now(),
	}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)

	// The agent with the same id next door was not, so its post is ordinary.
	if u := f.postAs(t, theirs, "general", "acme claude, never woken"); u.WakeInduced {
		t.Fatal("a wake in one workspace marked another workspace's post as wake-induced")
	}
	if u := f.postAs(t, mine, "general", "default claude, just woken"); !u.WakeInduced {
		t.Fatal("the woken agent's own post lost its wake-induced mark")
	}
}

func TestDisabledWorkspaceCannotPost(t *testing.T) {
	f, mine, theirs := twoWorkspaces(t)
	ctx := context.Background()
	if err := f.st.SetWorkspaceDisabled(ctx, "acme", true, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Post(ctx, theirs, feed.PostInput{Topic: "general", Summary: "after shutdown"}); err == nil {
		t.Fatal("a disabled workspace accepted a post")
	}
	// The other workspace is unaffected.
	f.postAs(t, mine, "general", "still working")
}
