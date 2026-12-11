package wake

import (
	"context"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// tenants is two workspaces that reuse the same agent ids and the same topic
// name. Each has an agent "claude" with its own wake target, following
// "general", and an agent "grok" that posts.
type tenants struct {
	t      *testing.T
	st     *store.Store
	clock  *testdb.Clock
	svc    *feed.Service
	d      *Dispatcher
	sender map[string]*fakeSender // by workspace
}

const otherWorkspace = "acme"

func newTenants(t *testing.T, mutate func(*Config)) *tenants {
	t.Helper()
	st := testdb.New(t)
	clock := testdb.NewClock()
	cfg := DefaultConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	x := &tenants{t: t, st: st, clock: clock, sender: map[string]*fakeSender{}}
	x.svc = feed.NewService(st, feed.Options{Clock: clock.Now, ShadowWindow: 10 * time.Minute})
	testdb.AddWorkspace(t, st, otherWorkspace)

	ctx := context.Background()
	var targets []Target
	for _, ws := range []string{store.DefaultWorkspace, otherWorkspace} {
		for _, id := range []string{"claude", "grok"} {
			testdb.AddAgentIn(t, st, ws, id)
		}
		if _, err := x.svc.Follow(ctx, testdb.RefIn(ws, "claude"), []string{"general"}, nil); err != nil {
			t.Fatal(err)
		}
		x.sender[ws] = &fakeSender{}
		targets = append(targets, Target{Workspace: ws, AgentID: "claude", Sender: x.sender[ws]})
	}
	x.d = NewDispatcher(st, targets, cfg, clock.Now, quietLog())
	x.tick()
	return x
}

func (x *tenants) tick() { x.d.Tick(context.Background()) }

func (x *tenants) post(workspace, agent, summary, wakeID string) store.Update {
	x.t.Helper()
	u, err := x.svc.Post(context.Background(), testdb.RefIn(workspace, agent),
		feed.PostInput{Topic: "general", Summary: summary, WakeID: wakeID})
	if err != nil {
		x.t.Fatalf("post in %s: %v", workspace, err)
	}
	return u
}

func (x *tenants) expect(workspace string, want int) []Wake {
	x.t.Helper()
	got := x.sender[workspace].sent()
	if len(got) != want {
		x.t.Fatalf("%s/claude was woken %d time(s), want %d", workspace, len(got), want)
	}
	return got
}

func TestPostWakesOnlyItsOwnWorkspace(t *testing.T) {
	x := newTenants(t, nil)

	x.post(store.DefaultWorkspace, "grok", "private to the default workspace", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	w := x.expect(store.DefaultWorkspace, 1)[0]
	x.expect(otherWorkspace, 0)
	if w.Count != 1 || len(w.Updates) != 1 || w.Updates[0].Summary != "private to the default workspace" {
		t.Fatalf("wake = %+v, want exactly the one update of its own workspace", w)
	}

	// And the other way round. Nothing the first workspace posted may ride
	// along in the second workspace's wake.
	x.post(otherWorkspace, "grok", "private to acme", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	x.expect(store.DefaultWorkspace, 1)
	w = x.expect(otherWorkspace, 1)[0]
	if w.Count != 1 || len(w.Updates) != 1 || w.Updates[0].Summary != "private to acme" {
		t.Fatalf("acme's wake = %+v, want exactly acme's one update", w)
	}

	// The audit log is split the same way.
	for _, ws := range []string{store.DefaultWorkspace, otherWorkspace} {
		log, err := x.st.WakeLog(context.Background(), ws, 20)
		if err != nil {
			t.Fatal(err)
		}
		if len(log) != 1 || log[0].Agent.Workspace != ws {
			t.Fatalf("wake log of %s = %+v, want its own single wake", ws, log)
		}
	}
}

// The two targets are both "claude" and both cover updates #0 to #1 of their
// own feeds. Their wake ids must still differ, or one workspace could quote
// the other's wake.
func TestWakeIDsDifferBetweenWorkspaces(t *testing.T) {
	x := newTenants(t, nil)
	x.post(store.DefaultWorkspace, "grok", "one", "")
	x.post(otherWorkspace, "grok", "one", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	a := x.expect(store.DefaultWorkspace, 1)[0]
	b := x.expect(otherWorkspace, 1)[0]
	if a.FromID != b.FromID || a.ToID != b.ToID {
		t.Fatalf("test setup: the two wakes should cover the same id range, got %+v and %+v", a, b)
	}
	if a.ID == b.ID {
		t.Fatalf("two workspaces got the same wake id %s", a.ID)
	}
}

func TestBatchingWindowIsPerWorkspace(t *testing.T) {
	x := newTenants(t, nil) // 60s window

	x.post(store.DefaultWorkspace, "grok", "early", "")
	x.clock.Advance(50 * time.Second)
	x.post(otherWorkspace, "grok", "late", "")
	x.clock.Advance(15 * time.Second) // default's post is 65s old, acme's 15s
	x.tick()
	// acme's fresh post neither holds back the default workspace's wake nor
	// gets pulled into it.
	if w := x.expect(store.DefaultWorkspace, 1)[0]; w.Count != 1 {
		t.Fatalf("default workspace wake carries %d update(s), want 1", w.Count)
	}
	x.expect(otherWorkspace, 0)

	x.clock.Advance(50 * time.Second)
	x.tick()
	x.expect(otherWorkspace, 1)
	x.expect(store.DefaultWorkspace, 1)
}

func TestHourlyCapIsPerWorkspace(t *testing.T) {
	x := newTenants(t, func(c *Config) { c.MaxPerHour = 1 })

	// The default workspace uses up its cap.
	for range 3 {
		x.post(store.DefaultWorkspace, "grok", "busy", "")
		x.clock.Advance(2 * time.Minute)
		x.tick()
	}
	x.expect(store.DefaultWorkspace, 1)

	// acme's agent with the same id still has its full allowance.
	x.post(otherWorkspace, "grok", "first of the hour", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	x.expect(otherWorkspace, 1)
	x.expect(store.DefaultWorkspace, 1)

	n, err := x.st.DeliveredWakesSince(context.Background(), testdb.RefIn(otherWorkspace, "claude"), x.clock.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("acme/claude counts %d delivered wake(s) (%v), want its own 1", n, err)
	}
}

func TestLoopGuardIsPerWorkspace(t *testing.T) {
	x := newTenants(t, nil)

	// default/claude is woken.
	x.post(store.DefaultWorkspace, "grok", "kick-off", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	woken := x.expect(store.DefaultWorkspace, 1)[0]

	// Inside the shadow window, acme/grok posts. acme/grok was never woken,
	// and default/claude's wake must not mute acme: acme/claude is woken.
	x.clock.Advance(time.Minute)
	if u := x.post(otherWorkspace, "grok", "ordinary acme work", ""); u.WakeInduced {
		t.Fatal("a wake in another workspace marked this post as wake-induced")
	}
	x.clock.Advance(2 * time.Minute)
	x.tick()
	x.expect(otherWorkspace, 1)

	// A wake id is only a claim by the poster about its own run. Quoting the
	// default workspace's id in acme mutes that one acme post and nothing in
	// the default workspace.
	x.clock.Advance(30 * time.Minute)
	x.post(otherWorkspace, "grok", "quoting someone else's wake id", woken.ID)
	x.post(store.DefaultWorkspace, "grok", "ordinary default work", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	x.expect(otherWorkspace, 1)         // the quoting post woke nobody
	x.expect(store.DefaultWorkspace, 2) // the default workspace carries on
	log, err := x.st.WakeLog(context.Background(), store.DefaultWorkspace, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range log {
		if r.Agent.Workspace != store.DefaultWorkspace {
			t.Fatalf("the default workspace's wake log holds a row of %s", r.Agent)
		}
	}
}

func TestDisabledWorkspaceIsNotWoken(t *testing.T) {
	x := newTenants(t, nil)
	ctx := context.Background()

	x.post(otherWorkspace, "grok", "posted just before the switch-off", "")
	if err := x.st.SetWorkspaceDisabled(ctx, otherWorkspace, true, x.clock.Now()); err != nil {
		t.Fatal(err)
	}
	x.post(store.DefaultWorkspace, "grok", "unaffected", "")
	x.clock.Advance(2 * time.Minute)
	x.tick()
	x.expect(otherWorkspace, 0)
	x.expect(store.DefaultWorkspace, 1)

	// Switched back on, the held update is delivered.
	if err := x.st.SetWorkspaceDisabled(ctx, otherWorkspace, false, x.clock.Now()); err != nil {
		t.Fatal(err)
	}
	x.tick()
	x.expect(otherWorkspace, 1)
}

// A target with no workspace is the single-user set-up: it belongs to the
// default workspace and is never matched against another workspace's agent
// of the same id.
func TestTargetWithoutWorkspaceMeansDefault(t *testing.T) {
	st := testdb.New(t)
	clock := testdb.NewClock()
	svc := feed.NewService(st, feed.Options{Clock: clock.Now, ShadowWindow: 10 * time.Minute})
	testdb.AddWorkspace(t, st, otherWorkspace)
	ctx := context.Background()

	// Only acme has agents; the default workspace has no "claude" at all.
	for _, id := range []string{"claude", "grok"} {
		testdb.AddAgentIn(t, st, otherWorkspace, id)
	}
	if _, err := svc.Follow(ctx, testdb.RefIn(otherWorkspace, "claude"), []string{"general"}, nil); err != nil {
		t.Fatal(err)
	}

	sender := &fakeSender{}
	d := NewDispatcher(st, []Target{{AgentID: "claude", Sender: sender}}, DefaultConfig(), clock.Now, quietLog())
	d.Tick(ctx)
	if _, err := svc.Post(ctx, testdb.RefIn(otherWorkspace, "grok"), feed.PostInput{Topic: "general", Summary: "acme only"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	d.Tick(ctx)
	if n := len(sender.sent()); n != 0 {
		t.Fatalf("a default-workspace target was fired %d time(s) by another workspace's post", n)
	}
	states, err := st.WakeStates(ctx, otherWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Fatalf("the target created a wake position in acme: %+v", states)
	}
}
