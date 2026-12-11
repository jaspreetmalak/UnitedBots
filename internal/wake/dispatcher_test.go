package wake

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// fakeSender records wakes and answers from a script; once the script runs
// out it reports delivery.
type fakeSender struct {
	mu     sync.Mutex
	wakes  []Wake
	script []Result
	block  chan struct{} // when set, Send waits here before answering
}

func (f *fakeSender) Name() string { return "fake" }

func (f *fakeSender) Send(ctx context.Context, w Wake) Result {
	f.mu.Lock()
	f.wakes = append(f.wakes, w)
	res := Result{Outcome: Delivered, Status: 200, Detail: "HTTP 200"}
	if len(f.script) > 0 {
		res, f.script = f.script[0], f.script[1:]
	}
	block := f.block
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	return res
}

func (f *fakeSender) sent() []Wake {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Wake(nil), f.wakes...)
}

type rig struct {
	t       *testing.T
	st      *store.Store
	clock   *testdb.Clock
	svc     *feed.Service
	cfg     Config
	senders map[string]*fakeSender
	d       *Dispatcher
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newRig builds a feed with agents claude, grok and chatgpt, each following
// software-engineer, and a dispatcher that wakes the named targets.
func newRig(t *testing.T, mutate func(*Config), targets ...string) *rig {
	t.Helper()
	st := testdb.New(t)
	clock := testdb.NewClock()
	cfg := DefaultConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	r := &rig{t: t, st: st, clock: clock, cfg: cfg, senders: map[string]*fakeSender{}}
	r.svc = feed.NewService(st, feed.Options{Clock: clock.Now, ShadowWindow: 10 * time.Minute})

	ctx := context.Background()
	for _, id := range []string{"claude", "grok", "chatgpt"} {
		testdb.AddAgent(t, st, id)
		if _, err := r.svc.Follow(ctx, testdb.Ref(id), []string{"software-engineer"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	r.d = r.dispatcher(targets...)
	// The first tick creates each target's position at the end of the feed.
	r.tick()
	return r
}

// dispatcher builds another dispatcher over the same store and senders, as a
// second replica would be.
func (r *rig) dispatcher(targets ...string) *Dispatcher {
	var ts []Target
	for _, id := range targets {
		if r.senders[id] == nil {
			r.senders[id] = &fakeSender{}
		}
		ts = append(ts, Target{AgentID: id, Sender: r.senders[id]})
	}
	return NewDispatcher(r.st, ts, r.cfg, r.clock.Now, quietLog())
}

func (r *rig) tick() { r.d.Tick(context.Background()) }

func (r *rig) post(agent, topic, summary, wakeID string) store.Update {
	r.t.Helper()
	u, err := r.svc.Post(context.Background(), testdb.Ref(agent), feed.PostInput{Topic: topic, Summary: summary, WakeID: wakeID})
	if err != nil {
		r.t.Fatalf("post: %v", err)
	}
	return u
}

func (r *rig) wakes(agent string) []Wake { return r.senders[agent].sent() }

func (r *rig) expectWakes(agent string, want int) []Wake {
	r.t.Helper()
	got := r.wakes(agent)
	if len(got) != want {
		r.t.Fatalf("%s was woken %d time(s), want %d", agent, len(got), want)
	}
	return got
}

func (r *rig) state(agent string) store.WakeState {
	r.t.Helper()
	states, err := r.st.WakeStates(context.Background(), store.DefaultWorkspace)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, s := range states {
		if s.AgentID == agent {
			return s
		}
	}
	r.t.Fatalf("no wake state for %s", agent)
	return store.WakeState{}
}

func TestBatchingWindowGroupsABurstIntoOneWake(t *testing.T) {
	r := newRig(t, nil, "claude")

	first := r.post("grok", "software-engineer", "one", "")
	r.clock.Advance(20 * time.Second)
	r.post("grok", "software-engineer", "two", "")
	r.clock.Advance(20 * time.Second)
	last := r.post("chatgpt", "software-engineer", "three", "")

	r.tick() // 40s after the first post: still inside the 60s window
	r.expectWakes("claude", 0)

	r.clock.Advance(19 * time.Second)
	r.tick() // 59s
	r.expectWakes("claude", 0)

	r.clock.Advance(time.Second)
	r.tick() // 60s
	w := r.expectWakes("claude", 1)[0]
	if w.Count != 3 || w.FromID != first.ID-1 || w.ToID != last.ID || len(w.Updates) != 3 {
		t.Fatalf("wake = %+v, want all three updates in one batch", w)
	}
	if w.ID != NewWakeID(testdb.Ref("claude"), w.FromID, w.ToID) {
		t.Fatalf("wake id %s does not match its batch", w.ID)
	}

	r.clock.Advance(10 * time.Minute)
	r.tick()
	r.expectWakes("claude", 1) // nothing new, no second wake
	if s := r.state("claude"); s.Cursor != last.ID {
		t.Fatalf("cursor = %d, want %d", s.Cursor, last.ID)
	}
}

func TestOnlyFollowedTopicsFromOtherAgentsWake(t *testing.T) {
	r := newRig(t, nil, "claude")

	r.post("claude", "software-engineer", "my own post", "")
	r.post("grok", "embedded-systems", "a topic claude does not follow", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 0)

	// Nothing concerned claude, so its position moved past both posts.
	head, _ := r.st.MaxUpdateID(context.Background(), store.DefaultWorkspace)
	if s := r.state("claude"); s.Cursor != head {
		t.Fatalf("cursor = %d, want it to skip to the end of the feed (%d)", s.Cursor, head)
	}

	relevant := r.post("grok", "software-engineer", "this one counts", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	w := r.expectWakes("claude", 1)[0]
	if w.Count != 1 || w.Updates[0].ID != relevant.ID {
		t.Fatalf("wake = %+v, want only the followed-topic post", w)
	}
}

func TestNoWakeForHistory(t *testing.T) {
	st := testdb.New(t)
	clock := testdb.NewClock()
	svc := feed.NewService(st, feed.Options{Clock: clock.Now})
	ctx := context.Background()
	testdb.AddAgent(t, st, "claude")
	testdb.AddAgent(t, st, "grok")
	if _, err := svc.Follow(ctx, testdb.Ref("claude"), []string{"general"}, nil); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := svc.Post(ctx, testdb.Ref("grok"), feed.PostInput{Topic: "general", Summary: "posted before wakes were set up"}); err != nil {
			t.Fatal(err)
		}
	}
	clock.Advance(time.Hour)

	sender := &fakeSender{}
	d := NewDispatcher(st, []Target{{AgentID: "claude", Sender: sender}}, DefaultConfig(), clock.Now, quietLog())
	d.Tick(ctx)
	clock.Advance(time.Hour)
	d.Tick(ctx)
	if n := len(sender.sent()); n != 0 {
		t.Fatalf("turning wakes on fired %d wake(s) for old posts", n)
	}
}

func TestHourlyCapHoldsThenCatchesUp(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MaxPerHour = 2 }, "claude")

	for i := range 4 {
		r.post("grok", "software-engineer", "update", "")
		r.clock.Advance(2 * time.Minute)
		r.tick()
		want := min(i+1, 2)
		r.expectWakes("claude", want)
	}
	// Two posts are waiting behind the cap; they are not lost.
	if s := r.state("claude"); s.Attempts != 0 || s.NextAttemptAt != nil {
		t.Fatalf("a capped agent must not look like a failing one: %+v", s)
	}

	r.clock.Advance(50 * time.Minute) // 56 minutes after the first wake: both still count
	r.tick()
	r.expectWakes("claude", 2)

	r.clock.Advance(5 * time.Minute) // the first wake is now over an hour old
	r.tick()
	w := r.expectWakes("claude", 3)[2]
	if w.Count != 2 {
		t.Fatalf("the catch-up wake carries %d update(s), want the 2 that were held", w.Count)
	}
}

func TestPerTargetCapOverridesDefault(t *testing.T) {
	r := newRig(t, nil, "claude")
	r.d.targets[0].MaxPerHour = 1

	for range 2 {
		r.post("grok", "software-engineer", "update", "")
		r.clock.Advance(2 * time.Minute)
		r.tick()
	}
	r.expectWakes("claude", 1)
}

func TestLoopGuardWithWakeID(t *testing.T) {
	r := newRig(t, nil, "claude", "grok")

	r.post("chatgpt", "software-engineer", "kick-off", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	cw := r.expectWakes("claude", 1)[0]
	r.expectWakes("grok", 1)

	// Claude's woken run answers on the feed and passes the wake id.
	reply := r.post("claude", "software-engineer", "done, thanks", cw.ID)
	if !reply.WakeInduced {
		t.Fatal("reply with a wake id should be marked wake-induced")
	}
	r.clock.Advance(30 * time.Minute)
	r.tick()
	r.expectWakes("grok", 1) // not woken by the reply
	r.expectWakes("claude", 1)

	// The reply is still in the feed for anyone who reads.
	res, err := r.svc.Read(context.Background(), testdb.Ref("grok"), feed.ReadInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updates) != 2 || res.Updates[1].ID != reply.ID {
		t.Fatalf("grok's read returned %d update(s); the wake-induced reply must still be readable", len(res.Updates))
	}
}

func TestLoopGuardShadowWindowWithoutWakeID(t *testing.T) {
	r := newRig(t, nil, "claude", "grok")

	r.post("chatgpt", "software-engineer", "kick-off", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 1)
	r.expectWakes("grok", 1)

	// Both woken runs post back and neither passes the wake id. Without the
	// shadow window this is exactly the ping-pong that never ends.
	r.clock.Advance(time.Minute)
	r.post("claude", "software-engineer", "claude's reply, no wake id", "")
	r.post("grok", "software-engineer", "grok's reply, no wake id", "")
	r.clock.Advance(5 * time.Minute)
	r.tick()
	r.expectWakes("claude", 1)
	r.expectWakes("grok", 1)

	// Well after the window, an ordinary post wakes the other agent again.
	r.clock.Advance(30 * time.Minute)
	r.post("claude", "software-engineer", "new work, unrelated to the wake", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("grok", 2)
	r.expectWakes("claude", 1)
}

func TestAllowChainLetsWokenPostsWake(t *testing.T) {
	r := newRig(t, func(c *Config) { c.AllowChain = true }, "claude", "grok")

	r.post("chatgpt", "software-engineer", "kick-off", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	cw := r.expectWakes("claude", 1)[0]

	r.post("claude", "software-engineer", "reply", cw.ID)
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("grok", 2) // chained on purpose
	r.expectWakes("claude", 1)
}

func TestRetryBackoffThenDelivery(t *testing.T) {
	r := newRig(t, nil, "claude")
	r.senders["claude"].script = []Result{
		{Outcome: Retry, Status: 503, Detail: "HTTP 503"},
		{Outcome: Retry, Status: 429, Detail: "HTTP 429", RetryAfter: 10 * time.Minute},
	}

	r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 1)
	s := r.state("claude")
	if s.Attempts != 1 || s.NextAttemptAt == nil || !s.NextAttemptAt.Equal(r.clock.Now().Add(30*time.Second)) {
		t.Fatalf("after the first failure: %+v, want 1 attempt and a 30s backoff", s)
	}

	r.clock.Advance(29 * time.Second)
	r.tick()
	r.expectWakes("claude", 1) // still backing off

	r.clock.Advance(time.Second)
	r.tick()
	r.expectWakes("claude", 2)
	s = r.state("claude")
	if s.Attempts != 2 || !s.NextAttemptAt.Equal(r.clock.Now().Add(10*time.Minute)) {
		t.Fatalf("after a 429 with Retry-After: %+v, want the vendor's 10m honoured over the 60s backoff", s)
	}

	r.clock.Advance(10 * time.Minute)
	r.tick()
	ws := r.expectWakes("claude", 3)
	if ws[0].ID != ws[1].ID || ws[1].ID != ws[2].ID {
		t.Fatalf("retries of one batch must reuse the wake id: %s %s %s", ws[0].ID, ws[1].ID, ws[2].ID)
	}
	s = r.state("claude")
	if s.Attempts != 0 || s.NextAttemptAt != nil || s.Cursor != ws[2].ToID {
		t.Fatalf("after delivery: %+v, want a clean state at the end of the batch", s)
	}

	log, err := r.st.WakeLog(context.Background(), store.DefaultWorkspace, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 3 || log[0].Outcome != store.WakeDelivered || log[1].Outcome != store.WakeRetry || log[2].Outcome != store.WakeRetry {
		t.Fatalf("audit log = %+v", log)
	}
	// Failed attempts do not count against the hourly cap.
	n, _ := r.st.DeliveredWakesSince(context.Background(), testdb.Ref("claude"), r.clock.Now().Add(-time.Hour))
	if n != 1 {
		t.Fatalf("delivered wakes in the last hour = %d, want 1", n)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MaxAttempts = 3 }, "claude")
	fail := Result{Outcome: Retry, Status: 500, Detail: "HTTP 500"}
	r.senders["claude"].script = []Result{fail, fail, fail}

	u := r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	for range 3 {
		r.tick()
		r.clock.Advance(20 * time.Minute)
	}
	r.expectWakes("claude", 3)
	s := r.state("claude")
	if s.Cursor != u.ID || s.Attempts != 0 || s.NextAttemptAt != nil {
		t.Fatalf("after giving up: %+v, want the batch skipped and a clean state", s)
	}
	log, _ := r.st.WakeLog(context.Background(), store.DefaultWorkspace, 1)
	if log[0].Outcome != store.WakeDropped || log[0].Detail != "HTTP 500 (gave up after retries)" {
		t.Fatalf("last audit row = %+v", log[0])
	}

	// The dispatcher is not stuck: the next post is delivered normally.
	r.post("grok", "software-engineer", "next", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 4)

	// The dropped update was never lost from the feed itself.
	res, err := r.svc.Read(context.Background(), testdb.Ref("claude"), feed.ReadInput{})
	if err != nil || len(res.Updates) != 2 {
		t.Fatalf("read returned %d update(s), err=%v; want both", len(res.Updates), err)
	}
}

func TestPermanentErrorDropsWithoutRetry(t *testing.T) {
	r := newRig(t, nil, "claude")
	r.senders["claude"].script = []Result{{Outcome: Drop, Status: 401, Detail: "HTTP 401"}}

	u := r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.clock.Advance(time.Hour)
	r.tick()
	r.expectWakes("claude", 1)
	if s := r.state("claude"); s.Cursor != u.ID || s.Attempts != 0 {
		t.Fatalf("after a permanent error: %+v", s)
	}
	log, _ := r.st.WakeLog(context.Background(), store.DefaultWorkspace, 1)
	if log[0].Outcome != store.WakeDropped || log[0].HTTPStatus != 401 {
		t.Fatalf("audit row = %+v", log[0])
	}
}

func TestLeaseStopsTwoReplicasFromFiringTheSameBatch(t *testing.T) {
	r := newRig(t, nil, "claude")
	second := r.dispatcher("claude")
	sender := r.senders["claude"]
	sender.block = make(chan struct{})

	r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.tick()
	}()
	// Wait until the first replica is inside Send, holding the lease.
	deadline := time.Now().Add(5 * time.Second)
	for len(sender.sent()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first replica never reached Send")
		}
		time.Sleep(5 * time.Millisecond)
	}

	second.Tick(context.Background())
	if n := len(sender.sent()); n != 1 {
		t.Fatalf("second replica fired while the first held the lease: %d sends", n)
	}

	close(sender.block)
	<-done
	second.Tick(context.Background())
	r.expectWakes("claude", 1) // the batch is finished; nothing left to send
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	r := newRig(t, nil, "claude")
	ctx := context.Background()

	r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	// A replica claimed the agent and then died before sending.
	if _, ok, err := r.st.ClaimWake(ctx, testdb.Ref("claude"), r.clock.Now(), r.d.leaseFor()); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}

	r.tick()
	r.expectWakes("claude", 0)

	r.clock.Advance(r.d.leaseFor())
	r.tick()
	r.expectWakes("claude", 1)
}

func TestDisabledAgentIsNotWoken(t *testing.T) {
	r := newRig(t, nil, "claude")
	ctx := context.Background()
	if err := r.st.SetAgentDisabled(ctx, testdb.Ref("claude"), true, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 0)

	if err := r.st.SetAgentDisabled(ctx, testdb.Ref("claude"), false, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.expectWakes("claude", 1)
}

func TestTargetForMissingAgentIsHarmless(t *testing.T) {
	r := newRig(t, nil, "claude", "ghost")
	r.post("grok", "software-engineer", "update", "")
	r.clock.Advance(2 * time.Minute)
	r.tick()
	r.expectWakes("claude", 1)
	r.expectWakes("ghost", 0)
}

func TestLargeBatchCarriesASample(t *testing.T) {
	r := newRig(t, nil, "claude")
	for range 25 {
		r.post("grok", "software-engineer", "update", "")
	}
	r.clock.Advance(2 * time.Minute)
	r.tick()
	w := r.expectWakes("claude", 1)[0]
	if w.Count != 25 || len(w.Updates) != maxPayloadBriefs {
		t.Fatalf("wake has count=%d and %d summaries, want 25 and %d", w.Count, len(w.Updates), maxPayloadBriefs)
	}
}

func TestRunWakesOnNotify(t *testing.T) {
	r := newRig(t, func(c *Config) {
		c.BatchWindow = 0
		c.PollInterval = time.Hour // only a nudge can trigger the second look
	}, "claude")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.d.Run(ctx)
	}()

	r.post("grok", "software-engineer", "update", "")
	deadline := time.Now().Add(5 * time.Second)
	for len(r.wakes("claude")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Notify did not lead to a wake")
		}
		r.d.Notify()
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestBackoffSchedule(t *testing.T) {
	d := NewDispatcher(nil, nil, DefaultConfig(), nil, quietLog())
	cases := []struct {
		attempt    int
		retryAfter time.Duration
		want       time.Duration
	}{
		{1, 0, 30 * time.Second},
		{2, 0, time.Minute},
		{3, 0, 2 * time.Minute},
		{4, 0, 4 * time.Minute},
		{10, 0, 15 * time.Minute},             // capped at MaxBackoff
		{1, 5 * time.Minute, 5 * time.Minute}, // vendor asks for longer
		{4, time.Second, 4 * time.Minute},     // vendor asks for less: keep ours
		{1, 24 * time.Hour, time.Hour},        // a huge Retry-After is bounded
	}
	for _, tc := range cases {
		if got := d.backoff(tc.attempt, tc.retryAfter); got != tc.want {
			t.Errorf("backoff(%d, %v) = %v, want %v", tc.attempt, tc.retryAfter, got, tc.want)
		}
	}
}
