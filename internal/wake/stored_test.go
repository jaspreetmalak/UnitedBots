package wake

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// endpoint is a fake vendor trigger. It is a local test server: nothing in
// these tests calls a real vendor.
type endpoint struct {
	srv *httptest.Server

	mu   sync.Mutex
	hits []endpointHit
}

type endpointHit struct {
	path, auth, body string
}

func newEndpoint(t *testing.T) *endpoint {
	e := &endpoint{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.hits = append(e.hits, endpointHit{path: r.URL.Path, auth: r.Header.Get("Authorization"), body: string(body)})
		e.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *endpoint) got() []endpointHit {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]endpointHit(nil), e.hits...)
}

// saved is two workspaces that reuse the agent id "claude", each with a
// trigger saved the way the dashboard saves it, and a poster "grok".
type saved struct {
	t     *testing.T
	st    *store.Store
	clock *testdb.Clock
	svc   *feed.Service
	box   *secretbox.Box
	d     *Dispatcher
	logs  *bytes.Buffer
	vend  *endpoint
}

func testBox(t *testing.T, fill byte) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{fill}, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func newSaved(t *testing.T, fixed ...Target) *saved {
	t.Helper()
	x := &saved{t: t, st: testdb.New(t), clock: testdb.NewClock(), box: testBox(t, 3), logs: &bytes.Buffer{}, vend: newEndpoint(t)}
	x.svc = feed.NewService(x.st, feed.Options{Clock: x.clock.Now, ShadowWindow: 10 * time.Minute})
	testdb.AddWorkspace(t, x.st, otherWorkspace)
	for _, ws := range []string{store.DefaultWorkspace, otherWorkspace} {
		for _, id := range []string{"claude", "grok"} {
			testdb.AddAgentIn(t, x.st, ws, id)
		}
		if _, err := x.svc.Follow(context.Background(), testdb.RefIn(ws, "claude"), []string{"general"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(x.logs, nil))
	x.d = NewDispatcher(x.st, fixed, DefaultConfig(), x.clock.Now, log)
	// insecure, with a plain client, so triggers can point at the local
	// fake endpoint.
	x.d.SetSource(NewStoredSource(x.st, x.box, NewHTTPClient(5*time.Second), true, x.clock.Now, log))
	return x
}

// save stores a trigger for workspace/claude that fires the fake endpoint at
// the given path with the given token.
func (x *saved) save(workspace, path, token string) {
	x.t.Helper()
	x.saveTrigger(x.box, testdb.RefIn(workspace, "claude"),
		Trigger{Adapter: AdapterClaude, URL: x.vend.srv.URL + path, Secret: token})
}

func (x *saved) saveTrigger(box *secretbox.Box, who store.AgentRef, tr Trigger) {
	x.t.Helper()
	sealed, err := SealTrigger(box, who, tr)
	if err != nil {
		x.t.Fatal(err)
	}
	err = x.st.SaveWakeTarget(context.Background(), store.WakeTarget{Agent: who, Adapter: tr.Adapter, Sealed: sealed, UpdatedAt: x.clock.Now()})
	if err != nil {
		x.t.Fatal(err)
	}
}

func (x *saved) postAndTick(workspace, summary string) {
	x.t.Helper()
	_, err := x.svc.Post(context.Background(), testdb.RefIn(workspace, "grok"), feed.PostInput{Topic: "general", Summary: summary})
	if err != nil {
		x.t.Fatal(err)
	}
	x.clock.Advance(2 * time.Minute)
	x.d.Tick(context.Background())
}

func (x *saved) expectHits(want int) []endpointHit {
	x.t.Helper()
	got := x.vend.got()
	if len(got) != want {
		x.t.Fatalf("the fake endpoint was called %d time(s), want %d: %+v\nlog:\n%s", len(got), want, got, x.logs)
	}
	return got
}

func TestSavedTriggerWakesOnlyItsOwnWorkspace(t *testing.T) {
	x := newSaved(t)
	x.save(store.DefaultWorkspace, "/default-trigger", "token-of-default")
	x.save(otherWorkspace, "/acme-trigger", "token-of-acme")
	x.d.Tick(context.Background())
	x.expectHits(0) // saving a trigger wakes nobody

	x.postAndTick(store.DefaultWorkspace, "news in the default workspace")
	hit := x.expectHits(1)[0]
	if hit.path != "/default-trigger" || hit.auth != "Bearer token-of-default" {
		t.Fatalf("hit = %+v, want the default workspace's own trigger and token", hit)
	}
	if !strings.Contains(hit.body, "news in the default workspace") {
		t.Fatalf("the wake does not carry the update: %s", hit.body)
	}

	x.postAndTick(otherWorkspace, "news in acme")
	hit = x.expectHits(2)[1]
	if hit.path != "/acme-trigger" || hit.auth != "Bearer token-of-acme" {
		t.Fatalf("hit = %+v, want acme's own trigger and token", hit)
	}
	if strings.Contains(hit.body, "default workspace") {
		t.Fatalf("acme's wake carries the default workspace's update: %s", hit.body)
	}

	// Nothing secret reaches the log.
	for _, leak := range []string{"token-of-default", "token-of-acme", "-trigger", x.vend.srv.URL} {
		if strings.Contains(x.logs.String(), leak) {
			t.Errorf("the log contains %q:\n%s", leak, x.logs)
		}
	}
}

func TestSavedTriggerChangesTakeEffectWithoutARestart(t *testing.T) {
	x := newSaved(t)
	x.save(store.DefaultWorkspace, "/first", "first-token")
	x.d.Tick(context.Background())
	x.postAndTick(store.DefaultWorkspace, "one")
	if hit := x.expectHits(1)[0]; hit.path != "/first" {
		t.Fatalf("hit = %+v", hit)
	}

	// Replaced: the next wake uses the new trigger.
	x.clock.Advance(time.Hour)
	x.save(store.DefaultWorkspace, "/second", "second-token")
	x.postAndTick(store.DefaultWorkspace, "two")
	if hit := x.expectHits(2)[1]; hit.path != "/second" || hit.auth != "Bearer second-token" {
		t.Fatalf("hit = %+v, want the replacement", hit)
	}

	// Agent switched off: no wake.
	x.clock.Advance(time.Hour)
	if err := x.st.SetAgentDisabled(context.Background(), testdb.Ref("claude"), true, x.clock.Now()); err != nil {
		t.Fatal(err)
	}
	x.postAndTick(store.DefaultWorkspace, "three")
	x.expectHits(2)
	if err := x.st.SetAgentDisabled(context.Background(), testdb.Ref("claude"), false, x.clock.Now()); err != nil {
		t.Fatal(err)
	}

	// Removed: no wake.
	if err := x.st.DeleteWakeTarget(context.Background(), testdb.Ref("claude")); err != nil {
		t.Fatal(err)
	}
	x.postAndTick(store.DefaultWorkspace, "four")
	x.expectHits(2)
}

// A sealed trigger only opens in the row it was saved for. Copying one
// workspace's row into another, or changing its vendor, sends nothing.
func TestSavedTriggerCannotBeMovedBetweenRows(t *testing.T) {
	x := newSaved(t)
	ctx := context.Background()
	acme := testdb.RefIn(otherWorkspace, "claude")
	sealed, err := SealTrigger(x.box, acme, Trigger{Adapter: AdapterClaude, URL: x.vend.srv.URL + "/acme", Secret: "token-of-acme"})
	if err != nil {
		t.Fatal(err)
	}
	// The same bytes, planted on the default workspace's agent of the same id.
	if err := x.st.SaveWakeTarget(ctx, store.WakeTarget{Agent: testdb.Ref("claude"), Adapter: AdapterClaude, Sealed: sealed, UpdatedAt: x.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	// And on acme's own row, but relabelled as another vendor.
	if err := x.st.SaveWakeTarget(ctx, store.WakeTarget{Agent: acme, Adapter: AdapterChatGPT, Sealed: sealed, UpdatedAt: x.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	x.d.Tick(ctx)
	x.postAndTick(store.DefaultWorkspace, "news")
	x.postAndTick(otherWorkspace, "news")
	x.expectHits(0)
	if !strings.Contains(x.logs.String(), "saved wake trigger cannot be used") {
		t.Fatalf("an unusable trigger should be logged once:\n%s", x.logs)
	}
	if strings.Contains(x.logs.String(), "token-of-acme") {
		t.Fatal("the log contains the token")
	}
	if n := strings.Count(x.logs.String(), "agent=default/claude"); n != 1 {
		t.Errorf("the unusable trigger was logged %d times for one saved version, want 1", n)
	}
}

func TestSavedTriggerNeedsTheSameKey(t *testing.T) {
	x := newSaved(t)
	x.saveTrigger(testBox(t, 4), testdb.Ref("claude"),
		Trigger{Adapter: AdapterClaude, URL: x.vend.srv.URL + "/x", Secret: "sealed-with-another-key"})
	x.d.Tick(context.Background())
	x.postAndTick(store.DefaultWorkspace, "news")
	x.expectHits(0)
}

// A trigger set in the environment wins over one saved for the same agent,
// so the operator's own configuration keeps working as before.
func TestEnvironmentTargetWinsOverSavedOne(t *testing.T) {
	env := &fakeSender{}
	x := newSaved(t, Target{AgentID: "claude", Sender: env})
	x.save(store.DefaultWorkspace, "/saved", "saved-token")
	x.save(otherWorkspace, "/acme", "acme-token")
	x.d.Tick(context.Background())

	x.postAndTick(store.DefaultWorkspace, "news")
	if got := env.sent(); len(got) != 1 {
		t.Fatalf("the environment target was woken %d time(s), want 1", len(got))
	}
	x.expectHits(0)

	// Another workspace's agent of the same id still uses its saved trigger.
	x.postAndTick(otherWorkspace, "acme news")
	if hit := x.expectHits(1)[0]; hit.path != "/acme" {
		t.Fatalf("hit = %+v", hit)
	}
}

// Outside rehearsal mode a stored URL is checked again before every use.
func TestStoredSourceRechecksTheURL(t *testing.T) {
	x := newSaved(t)
	x.save(store.DefaultWorkspace, "/would-leak", "token")
	strict := NewStoredSource(x.st, x.box, NewHTTPClient(time.Second), false, x.clock.Now, quietLog())
	targets, err := strict.Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 0 {
		t.Fatalf("a plain-http trigger on a local address was accepted: %+v", targets)
	}
}

func TestTriggerValidation(t *testing.T) {
	const claudeURL = "https://api.anthropic.com/v1/claude_code/routines/trig_abc123/fire"
	const chatgptURL = "https://api.chatgpt.com/v1/workspace_agents/agtch_abc123/trigger"
	const grokSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

	for name, tr := range map[string]Trigger{
		"claude":  {Adapter: AdapterClaude, URL: claudeURL, Secret: "t"},
		"chatgpt": {Adapter: AdapterChatGPT, URL: chatgptURL, Secret: "t", ConversationKey: "feed"},
		"grok":    {Adapter: AdapterGrok, URL: "https://hooks.example.test/automations/abc", Secret: grokSecret},
	} {
		if problems := tr.Validate(false); len(problems) != 0 {
			t.Errorf("%s: a good trigger was refused: %v", name, problems)
		}
	}

	const marker = "PRIVATE-MARKER"
	for name, tr := range map[string]Trigger{
		"no adapter":           {URL: claudeURL, Secret: marker},
		"unknown adapter":      {Adapter: "muse", URL: claudeURL, Secret: marker},
		"no url":               {Adapter: AdapterClaude, Secret: marker},
		"no secret":            {Adapter: AdapterClaude, URL: claudeURL},
		"claude wrong host":    {Adapter: AdapterClaude, URL: "https://example.test/" + marker, Secret: marker},
		"claude host suffix":   {Adapter: AdapterClaude, URL: "https://api.anthropic.com.example.test/v1/claude_code/routines/trig_a/fire", Secret: marker},
		"claude with port":     {Adapter: AdapterClaude, URL: "https://api.anthropic.com:8443/v1/claude_code/routines/trig_a/fire", Secret: marker},
		"claude wrong path":    {Adapter: AdapterClaude, URL: "https://api.anthropic.com/v1/messages", Secret: marker},
		"claude http":          {Adapter: AdapterClaude, URL: "http://api.anthropic.com/v1/claude_code/routines/trig_a/fire", Secret: marker},
		"chatgpt wrong host":   {Adapter: AdapterChatGPT, URL: "https://chat.example.test/v1/workspace_agents/a/trigger", Secret: marker},
		"grok http":            {Adapter: AdapterGrok, URL: "http://hooks.example.test/" + marker, Secret: grokSecret},
		"grok bad secret":      {Adapter: AdapterGrok, URL: "https://hooks.example.test/a", Secret: marker},
		"credentials in url":   {Adapter: AdapterGrok, URL: "https://user:" + marker + "@hooks.example.test/a", Secret: grokSecret},
		"not a url":            {Adapter: AdapterGrok, URL: "::" + marker, Secret: grokSecret},
		"oversized url":        {Adapter: AdapterGrok, URL: "https://hooks.example.test/" + strings.Repeat("a", maxTriggerURL), Secret: grokSecret},
		"oversized secret":     {Adapter: AdapterClaude, URL: claudeURL, Secret: strings.Repeat("s", maxTriggerSecret+1)},
		"oversized convo key":  {Adapter: AdapterChatGPT, URL: chatgptURL, Secret: "t", ConversationKey: strings.Repeat("k", maxConversation+1)},
		"javascript scheme":    {Adapter: AdapterGrok, URL: "javascript:alert(1)", Secret: grokSecret},
		"file scheme":          {Adapter: AdapterGrok, URL: "file:///etc/passwd", Secret: grokSecret},
		"relative path":        {Adapter: AdapterGrok, URL: "/just/a/path", Secret: grokSecret},
		"scheme-less hostname": {Adapter: AdapterGrok, URL: "hooks.example.test/a", Secret: grokSecret},
	} {
		problems := tr.Validate(false)
		if len(problems) == 0 {
			t.Errorf("%s: accepted", name)
		}
		// The messages go on a web page: they must not repeat what was typed.
		if strings.Contains(strings.Join(problems, " "), marker) {
			t.Errorf("%s: the message repeats the input: %v", name, problems)
		}
	}
}

func TestIsPublicIP(t *testing.T) {
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "160.79.104.10", "2606:4700:4700::1111"} {
		if !isPublicIP(net.ParseIP(ip)) {
			t.Errorf("%s should count as public", ip)
		}
	}
	for _, ip := range []string{
		"127.0.0.1", "10.0.0.5", "172.16.0.1", "192.168.1.1", // loopback and private
		"169.254.169.254", // cloud metadata
		"100.64.0.1",      // carrier-grade NAT, platform-internal networks
		"0.0.0.0", "255.255.255.255", "224.0.0.1",
		"::1", "::", "fe80::1", "fc00::1", "fd12:3456::1", "ff02::1",
		"::ffff:10.0.0.5", "::ffff:127.0.0.1", // IPv4 addresses written as IPv6
		"64:ff9b::a00:5", // NAT64 form of 10.0.0.5
	} {
		if isPublicIP(net.ParseIP(ip)) {
			t.Errorf("%s should not count as public", ip)
		}
	}
}

// The guarded client refuses to connect to a local address, so a saved
// trigger cannot be used to reach the server's own network.
func TestGuardedClientRefusesLocalAddresses(t *testing.T) {
	var called bool
	local := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer local.Close()

	client := NewGuardedHTTPClient(2 * time.Second)
	for _, target := range []string{
		local.URL,                         // loopback, wrong port
		"https://127.0.0.1/",              // loopback on 443
		"https://localhost/",              // a name that resolves to loopback
		"https://169.254.169.254/latest/", // cloud metadata
		"https://10.0.0.1/",               // private network
		"http://127.0.0.1:80/",            // not 443
		"https://0x7f000001/",             // loopback written as one hex number
		"https://[::ffff:127.0.0.1]/",     // loopback written as IPv6
	} {
		res, err := client.Get(target)
		if err == nil {
			res.Body.Close()
			t.Errorf("GET %s went through", target)
			continue
		}
		if !errors.Is(err, errBlockedAddress) && !strings.Contains(err.Error(), "no such host") {
			t.Errorf("GET %s failed for another reason: %v", target, err)
		}
	}
	if called {
		t.Fatal("the local server was reached")
	}
}
