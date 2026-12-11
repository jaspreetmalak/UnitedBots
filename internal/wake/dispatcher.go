package wake

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

// Config holds the dispatcher's guards and timing.
type Config struct {
	// BatchWindow is how long the dispatcher waits after the first new
	// update before it wakes an agent, so a burst of posts becomes one wake.
	BatchWindow time.Duration
	// MaxPerHour caps delivered wakes per agent in any rolling hour. Updates
	// that arrive while an agent is capped are not lost: they ride in the
	// next wake once the cap frees up.
	MaxPerHour int
	// AllowChain lets posts made by a woken run wake other agents. Off by
	// default, which is what stops two agents from waking each other forever.
	AllowChain bool
	// PollInterval is how often the dispatcher looks for work when nothing
	// nudges it.
	PollInterval time.Duration
	// SendTimeout bounds one call to a vendor.
	SendTimeout time.Duration
	// MaxAttempts is how many times a batch is tried before it is dropped.
	MaxAttempts int
	// BaseBackoff is the delay after the first failed attempt; it doubles
	// with each further failure up to MaxBackoff.
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

// DefaultConfig returns conservative defaults.
func DefaultConfig() Config {
	return Config{
		BatchWindow:  60 * time.Second,
		MaxPerHour:   6,
		PollInterval: 5 * time.Second,
		SendTimeout:  15 * time.Second,
		MaxAttempts:  5,
		BaseBackoff:  30 * time.Second,
		MaxBackoff:   15 * time.Minute,
	}
}

// Target binds an agent to the sender that wakes it.
type Target struct {
	// Workspace is the agent's workspace. Empty means the default workspace.
	Workspace string
	AgentID   string
	Sender    Sender
	// MaxPerHour overrides Config.MaxPerHour for this agent when positive.
	MaxPerHour int
}

// ref returns the workspace-qualified agent the target wakes.
func (t Target) ref() store.AgentRef {
	return store.AgentRef{Workspace: t.Workspace, ID: t.AgentID}
}

// Source supplies wake targets that can change while the server runs, such
// as the triggers people save in the dashboard.
type Source interface {
	Targets(ctx context.Context) ([]Target, error)
}

// Dispatcher watches the feed and wakes agents.
//
// Each target is worked on its own, inside its own workspace: what is
// pending, the batching window, the hourly cap and the loop guard are all
// computed from that workspace's rows only, so activity in one workspace can
// neither wake nor hold back an agent in another.
//
// All of its state lives in Postgres (wake_state and wake_log), so a restart
// loses nothing, and a per-agent lease keeps two replicas from firing the
// same batch. Delivery is at-least-once: if the process dies between a
// vendor accepting a wake and the cursor moving, the batch is sent again.
type Dispatcher struct {
	store   *store.Store
	targets []Target
	source  Source
	cfg     Config
	clock   func() time.Time
	log     *slog.Logger
	nudge   chan struct{}

	mu      sync.Mutex
	ensured map[store.AgentRef]bool
	warned  map[store.AgentRef]bool
}

// NewDispatcher returns a dispatcher. A nil clock means time.Now.
func NewDispatcher(st *store.Store, targets []Target, cfg Config, clock func() time.Time, log *slog.Logger) *Dispatcher {
	if clock == nil {
		clock = time.Now
	}
	// Settle each target's workspace once, here, so no query ever runs with
	// an empty workspace.
	targets = slices.Clone(targets)
	for i := range targets {
		if targets[i].Workspace == "" {
			targets[i].Workspace = store.DefaultWorkspace
		}
	}
	return &Dispatcher{
		store:   st,
		targets: targets,
		cfg:     cfg,
		clock:   clock,
		log:     log,
		nudge:   make(chan struct{}, 1),
		ensured: make(map[store.AgentRef]bool),
		warned:  make(map[store.AgentRef]bool),
	}
}

// SetSource adds a source of targets that is read on every tick, beside the
// fixed targets given to NewDispatcher. A fixed target wins when both name
// the same agent. Call it before Run.
func (d *Dispatcher) SetSource(src Source) { d.source = src }

// Notify asks the dispatcher to look for work soon. It never blocks.
func (d *Dispatcher) Notify() {
	select {
	case d.nudge <- struct{}{}:
	default:
	}
}

// Run processes wakes until ctx is done.
func (d *Dispatcher) Run(ctx context.Context) {
	if len(d.targets) == 0 && d.source == nil {
		d.log.Info("wake dispatcher idle: no wake targets configured")
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()
	for {
		d.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.nudge:
		}
	}
}

// Tick looks at every target once and sends whatever is due.
func (d *Dispatcher) Tick(ctx context.Context) {
	var wg sync.WaitGroup
	for _, t := range d.currentTargets(ctx) {
		wg.Go(func() {
			if err := d.process(ctx, t); err != nil && ctx.Err() == nil {
				d.log.Error("wake dispatch failed", "agent", t.ref().String(), "err", err)
			}
		})
	}
	wg.Wait()
}

// currentTargets returns the fixed targets plus whatever the source holds
// right now. If the source fails, the fixed targets are still worked.
func (d *Dispatcher) currentTargets(ctx context.Context) []Target {
	if d.source == nil {
		return d.targets
	}
	stored, err := d.source.Targets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Error("load saved wake targets", "err", err)
		}
		return d.targets
	}
	fixed := make(map[store.AgentRef]bool, len(d.targets))
	for _, t := range d.targets {
		fixed[t.ref()] = true
	}
	targets := slices.Clone(d.targets)
	for _, t := range stored {
		if t.Workspace == "" || fixed[t.ref()] {
			continue
		}
		targets = append(targets, t)
	}
	return targets
}

// leaseFor is how long a claim is held: long enough for one send plus the
// bookkeeping around it. If the process dies mid-send, another dispatcher
// picks the batch up after this.
func (d *Dispatcher) leaseFor() time.Duration { return d.cfg.SendTimeout + 30*time.Second }

func (d *Dispatcher) process(ctx context.Context, t Target) error {
	who := t.ref()
	if ok, err := d.ensure(ctx, who); err != nil || !ok {
		return err
	}

	now := d.clock()
	state, claimed, err := d.store.ClaimWake(ctx, who, now, d.leaseFor())
	if err != nil || !claimed {
		return err
	}
	// From here on the lease must be given back on every path. FinishWake
	// releases it; everything else goes through release.
	release := func() error { return d.store.ReleaseWake(context.WithoutCancel(ctx), who) }

	// Read the end of the feed before looking for pending updates. If nothing
	// is pending, the cursor can jump to that point: every update up to it has
	// just been examined and found not to concern this agent. Without the
	// jump, an agent that is rarely woken would rescan a growing tail of the
	// feed on every tick.
	head, err := d.store.MaxUpdateID(ctx, who.Workspace)
	if err != nil {
		return errors.Join(err, release())
	}
	pending, err := d.store.PendingWake(ctx, who, state.Cursor, d.cfg.AllowChain, maxPayloadBriefs)
	if err != nil {
		return errors.Join(err, release())
	}
	if pending.Count == 0 {
		return d.store.SkipWake(context.WithoutCancel(ctx), who, head)
	}

	// Guard: batching. Wait until the oldest pending update has aged a full
	// window, so everything posted in that window shares one wake.
	if now.Before(pending.FirstCreatedAt.Add(d.cfg.BatchWindow)) {
		return release()
	}

	// Guard: hourly cap.
	limit := d.cfg.MaxPerHour
	if t.MaxPerHour > 0 {
		limit = t.MaxPerHour
	}
	delivered, err := d.store.DeliveredWakesSince(ctx, who, now.Add(-time.Hour))
	if err != nil {
		return errors.Join(err, release())
	}
	if delivered >= limit {
		d.log.Debug("wake held by hourly cap", "agent", who.String(), "pending", pending.Count, "cap", limit)
		return release()
	}

	w := Wake{
		ID:      NewWakeID(who, state.Cursor, pending.MaxID),
		AgentID: t.AgentID,
		FromID:  state.Cursor,
		ToID:    pending.MaxID,
		Count:   pending.Count,
	}
	for _, u := range pending.Updates {
		w.Updates = append(w.Updates, Brief{ID: u.ID, Topic: u.Topic, Agent: u.AgentID, Summary: u.Summary})
	}

	sendCtx, cancel := context.WithTimeout(ctx, d.cfg.SendTimeout)
	res := t.Sender.Send(sendCtx, w)
	cancel()

	return d.finish(ctx, t, state, w, res)
}

// finish records the attempt and moves the dispatcher position.
func (d *Dispatcher) finish(ctx context.Context, t Target, state store.WakeState, w Wake, res Result) error {
	now := d.clock()
	rec := store.WakeRecord{
		WakeID:      w.ID,
		Agent:       t.ref(),
		Adapter:     t.Sender.Name(),
		FromID:      w.FromID,
		ToID:        w.ToID,
		UpdateCount: w.Count,
		HTTPStatus:  res.Status,
		Detail:      res.Detail,
		CreatedAt:   now,
	}
	var nextAttempt time.Time

	attempt := state.Attempts + 1
	switch {
	case res.Outcome == Delivered:
		rec.Outcome = store.WakeDelivered
		d.log.Info("wake delivered", "agent", t.ref().String(), "adapter", rec.Adapter, "wake_id", w.ID, "updates", w.Count)
	case res.Outcome == Retry && attempt < d.cfg.MaxAttempts:
		rec.Outcome = store.WakeRetry
		nextAttempt = now.Add(d.backoff(attempt, res.RetryAfter))
		d.log.Warn("wake failed, will retry", "agent", t.ref().String(), "adapter", rec.Adapter, "wake_id", w.ID,
			"attempt", attempt, "detail", res.Detail, "retry_at", nextAttempt)
	default:
		// Either the vendor said the request is wrong, or retries ran out.
		// The updates stay in the feed; the agent sees them on its next read.
		rec.Outcome = store.WakeDropped
		if res.Outcome == Retry {
			rec.Detail += " (gave up after retries)"
		}
		d.log.Error("wake dropped", "agent", t.ref().String(), "adapter", rec.Adapter, "wake_id", w.ID,
			"attempt", attempt, "detail", rec.Detail)
	}

	// Record the outcome even if the caller is shutting down: the vendor has
	// already been called, and losing the record would repeat the wake.
	return d.store.FinishWake(context.WithoutCancel(ctx), rec, nextAttempt)
}

// maxRetryAfter bounds how long a vendor's Retry-After can park an agent.
const maxRetryAfter = time.Hour

// backoff returns the delay before the next attempt: exponential from
// BaseBackoff, or the vendor's Retry-After when that is longer.
func (d *Dispatcher) backoff(attempt int, retryAfter time.Duration) time.Duration {
	delay := d.cfg.BaseBackoff
	for i := 1; i < attempt && delay < d.cfg.MaxBackoff; i++ {
		delay *= 2
	}
	delay = min(delay, d.cfg.MaxBackoff)
	return max(delay, min(retryAfter, maxRetryAfter))
}

// ensure makes sure the agent has a dispatcher row. It reports false, without
// an error, while the agent does not exist yet: wake targets are configured by
// environment and agents by CLI, in either order.
func (d *Dispatcher) ensure(ctx context.Context, who store.AgentRef) (bool, error) {
	d.mu.Lock()
	done := d.ensured[who]
	d.mu.Unlock()
	if done {
		return true, nil
	}
	err := d.store.EnsureWakeState(ctx, who)
	if errors.Is(err, store.ErrNotFound) {
		d.mu.Lock()
		first := !d.warned[who]
		d.warned[who] = true
		d.mu.Unlock()
		if first {
			d.log.Warn("wake target configured for an agent that does not exist yet; create it with `unitedbots agent add`", "agent", who.String())
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	d.mu.Lock()
	d.ensured[who] = true
	d.mu.Unlock()
	return true, nil
}
