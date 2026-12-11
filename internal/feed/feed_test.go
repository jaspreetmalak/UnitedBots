package feed_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

type fixture struct {
	st    *store.Store
	svc   *feed.Service
	clock *testdb.Clock
	nudge *countingNotifier
}

type countingNotifier struct{ n int }

func (c *countingNotifier) Notify() { c.n++ }

func newFixture(t *testing.T) fixture {
	st := testdb.New(t)
	clock := testdb.NewClock()
	nudge := &countingNotifier{}
	for _, id := range []string{"claude", "grok", "chatgpt"} {
		testdb.AddAgent(t, st, id)
	}
	svc := feed.NewService(st, feed.Options{Clock: clock.Now, Notifier: nudge, ShadowWindow: 10 * time.Minute})
	return fixture{st: st, svc: svc, clock: clock, nudge: nudge}
}

func (f fixture) post(t *testing.T, agent, topic, summary string) store.Update {
	t.Helper()
	u, err := f.svc.Post(context.Background(), testdb.Ref(agent), feed.PostInput{Topic: topic, Summary: summary})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	f.clock.Advance(time.Second)
	return u
}

func summaries(us []store.Update) string {
	var s []string
	for _, u := range us {
		s = append(s, u.Summary)
	}
	return strings.Join(s, ",")
}

func TestPostValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	cases := []struct {
		name string
		in   feed.PostInput
		want string
	}{
		{"unknown topic", feed.PostInput{Topic: "nope", Summary: "x"}, `unknown topic "nope"`},
		{"malformed topic", feed.PostInput{Topic: "Not A Topic", Summary: "x"}, "unknown topic"},
		{"empty summary", feed.PostInput{Topic: "general", Summary: "   "}, "summary is required"},
		{"multi-line summary", feed.PostInput{Topic: "general", Summary: "a\nb"}, "single line"},
		{"long summary", feed.PostInput{Topic: "general", Summary: strings.Repeat("x", 281)}, "limit is 280"},
		{"long body", feed.PostInput{Topic: "general", Summary: "x", Body: strings.Repeat("x", 16001)}, "limit is 16000"},
		{"NUL", feed.PostInput{Topic: "general", Summary: "a\x00b"}, "NUL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.svc.Post(ctx, testdb.Ref("claude"), tc.in)
			var inputErr *feed.InputError
			if !errors.As(err, &inputErr) {
				t.Fatalf("want InputError, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
	if f.nudge.n != 0 {
		t.Fatalf("rejected posts must not nudge the dispatcher, got %d nudges", f.nudge.n)
	}

	// The unknown-topic error names the real topics, so a model can recover.
	_, err := f.svc.Post(ctx, testdb.Ref("claude"), feed.PostInput{Topic: "nope", Summary: "x"})
	if !strings.Contains(err.Error(), "software-engineer") {
		t.Fatalf("error should list known topics: %v", err)
	}

	// 280 multi-byte characters are within the limit: the limit counts characters, not bytes.
	if _, err := f.svc.Post(ctx, testdb.Ref("claude"), feed.PostInput{Topic: "general", Summary: strings.Repeat("é", 280)}); err != nil {
		t.Fatalf("280-character summary rejected: %v", err)
	}
	if f.nudge.n != 1 {
		t.Fatalf("an accepted post should nudge the dispatcher once, got %d", f.nudge.n)
	}
}

func TestSeededTopics(t *testing.T) {
	f := newFixture(t)
	topics, err := f.svc.Topics(context.Background(), testdb.Ref("claude"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tp := range topics {
		names = append(names, tp.Name)
	}
	got := strings.Join(names, ",")
	for _, want := range []string{"software-engineer", "embedded-systems", "uiux-designer", "senior-engineer", "general"} {
		if !strings.Contains(got, want) {
			t.Errorf("topic %s is not seeded (have %s)", want, got)
		}
	}
}

func TestUnreadModeAdvancesCursorOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.post(t, "grok", "software-engineer", "g1")
	f.post(t, "claude", "software-engineer", "own")
	f.post(t, "chatgpt", "embedded-systems", "c1")

	first, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(first.Updates); got != "g1,c1" {
		t.Fatalf("first read = %q, want other agents' posts only (g1,c1)", got)
	}
	if !first.CursorAdvanced {
		t.Fatal("an unread-mode read should mark what it returned as read")
	}

	again, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Updates) != 0 || again.CursorAdvanced {
		t.Fatalf("second read should be empty, got %q", summaries(again.Updates))
	}

	f.post(t, "grok", "general", "g2")
	third, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(third.Updates); got != "g2" {
		t.Fatalf("third read = %q, want g2", got)
	}

	// Another agent has its own cursor.
	other, err := f.svc.Read(ctx, testdb.Ref("chatgpt"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(other.Updates); got != "g1,own,g2" {
		t.Fatalf("chatgpt read = %q, want g1,own,g2", got)
	}
}

func TestPeekAndExplicitReadsLeaveCursor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	u1 := f.post(t, "grok", "software-engineer", "g1")
	f.post(t, "grok", "general", "g2")

	peek, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Peek: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(peek.Updates) != 2 || peek.CursorAdvanced {
		t.Fatalf("peek returned %d updates, advanced=%v", len(peek.Updates), peek.CursorAdvanced)
	}

	zero := int64(0)
	byID, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{SinceID: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if len(byID.Updates) != 2 || byID.CursorAdvanced {
		t.Fatalf("since_id read returned %d updates, advanced=%v", len(byID.Updates), byID.CursorAdvanced)
	}

	afterFirst, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{SinceID: &u1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(afterFirst.Updates); got != "g2" {
		t.Fatalf("since_id=%d read = %q, want g2", u1.ID, got)
	}

	byTopic, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Topics: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(byTopic.Updates); got != "g2" || byTopic.CursorAdvanced {
		t.Fatalf("topic read = %q advanced=%v, want g2 and no cursor move", got, byTopic.CursorAdvanced)
	}

	// Nothing above moved the cursor, so unread mode still returns everything.
	unread, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(unread.Updates) != 2 {
		t.Fatalf("unread read returned %d updates, want 2", len(unread.Updates))
	}
}

func TestReadSinceTime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.post(t, "grok", "general", "old")
	f.clock.Advance(time.Hour)
	cut := f.clock.Now()
	f.post(t, "grok", "general", "new")

	res, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Since: &cut})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(res.Updates); got != "new" {
		t.Fatalf("since read = %q, want new", got)
	}
}

func TestFollowsScopeDefaultRead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	following, err := f.svc.Follow(ctx, testdb.Ref("claude"), []string{"software-engineer", " software-engineer "}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(following, ",") != "software-engineer" {
		t.Fatalf("following = %v", following)
	}

	f.post(t, "grok", "software-engineer", "followed")
	f.post(t, "grok", "embedded-systems", "not followed")

	res, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(res.Updates); got != "followed" {
		t.Fatalf("default read = %q, want only the followed topic", got)
	}

	// An explicit topic still reaches a topic the agent does not follow.
	res, err = f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Topics: []string{"embedded-systems"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := summaries(res.Updates); got != "not followed" {
		t.Fatalf("explicit topic read = %q", got)
	}

	if _, err := f.svc.Follow(ctx, testdb.Ref("claude"), []string{"nope"}, nil); err == nil || !strings.Contains(err.Error(), "unknown topic") {
		t.Fatalf("following an unknown topic should fail, got %v", err)
	}
	if _, err := f.svc.Follow(ctx, testdb.Ref("claude"), []string{"general"}, []string{"general"}); err == nil {
		t.Fatal("a topic in both follow and unfollow should fail")
	}

	following, err = f.svc.Follow(ctx, testdb.Ref("claude"), nil, []string{"software-engineer"})
	if err != nil {
		t.Fatal(err)
	}
	if len(following) != 0 {
		t.Fatalf("after unfollow, following = %v", following)
	}
}

func TestPagination(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		f.post(t, "grok", "general", s)
	}

	page1, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if summaries(page1.Updates) != "a,b" || !page1.HasMore {
		t.Fatalf("page 1 = %q hasMore=%v", summaries(page1.Updates), page1.HasMore)
	}
	// Unread mode continues from the cursor, so nothing is skipped or repeated.
	page2, _ := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Limit: 2})
	page3, _ := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Limit: 2})
	if summaries(page2.Updates) != "c,d" || !page2.HasMore || summaries(page3.Updates) != "e" || page3.HasMore {
		t.Fatalf("page 2 = %q, page 3 = %q", summaries(page2.Updates), summaries(page3.Updates))
	}

	for _, limit := range []int{-1, 201} {
		if _, err := f.svc.Read(ctx, testdb.Ref("claude"), feed.ReadInput{Limit: limit}); err == nil {
			t.Errorf("limit %d should be rejected", limit)
		}
	}
}

func TestWakeInducedMarking(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	plain := f.post(t, "claude", "general", "plain")
	if plain.WakeInduced {
		t.Fatal("an ordinary post must not be marked wake-induced")
	}

	withID, err := f.svc.Post(ctx, testdb.Ref("claude"), feed.PostInput{Topic: "general", Summary: "reply", WakeID: "wk_abc"})
	if err != nil {
		t.Fatal(err)
	}
	if !withID.WakeInduced {
		t.Fatal("a post that carries a wake id must be marked wake-induced")
	}

	// Shadow window: grok was woken a minute ago and posts without the id.
	err = f.st.FinishWake(ctx, store.WakeRecord{
		WakeID: "wk_x", Agent: testdb.Ref("grok"), Adapter: "grok", ToID: plain.ID, UpdateCount: 1,
		Outcome: store.WakeDelivered, HTTPStatus: 202, CreatedAt: f.clock.Now(),
	}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)
	shadowed := f.post(t, "grok", "general", "forgot the id")
	if !shadowed.WakeInduced {
		t.Fatal("a post made inside the shadow window after a wake must be marked wake-induced")
	}

	f.clock.Advance(10 * time.Minute)
	later := f.post(t, "grok", "general", "later")
	if later.WakeInduced {
		t.Fatal("a post made after the shadow window must not be marked wake-induced")
	}

	// A failed wake attempt casts no shadow.
	err = f.st.FinishWake(ctx, store.WakeRecord{
		WakeID: "wk_y", Agent: testdb.Ref("chatgpt"), Adapter: "chatgpt", ToID: later.ID, UpdateCount: 1,
		Outcome: store.WakeDropped, HTTPStatus: 401, CreatedAt: f.clock.Now(),
	}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if u := f.post(t, "chatgpt", "general", "never woken"); u.WakeInduced {
		t.Fatal("a dropped wake must not mark later posts wake-induced")
	}
}
