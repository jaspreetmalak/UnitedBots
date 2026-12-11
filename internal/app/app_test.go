package app_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspreetmalak/UnitedBots/internal/app"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
)

const grokSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// vendor is a fake wake endpoint that records every request it gets.
type vendor struct {
	srv  *httptest.Server
	code int

	mu   sync.Mutex
	reqs []vendorRequest
}

type vendorRequest struct {
	path   string
	header http.Header
	body   []byte
}

func newVendor(t *testing.T, code int) *vendor {
	v := &vendor{code: code}
	v.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		v.mu.Lock()
		v.reqs = append(v.reqs, vendorRequest{path: r.URL.Path, header: r.Header.Clone(), body: body})
		v.mu.Unlock()
		w.WriteHeader(v.code)
	}))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *vendor) requests() []vendorRequest {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]vendorRequest(nil), v.reqs...)
}

type harness struct {
	t      *testing.T
	st     *store.Store
	clock  *testdb.Clock
	app    *app.App
	url    string
	keys   map[string]string
	claude *vendor
	grok   *vendor
	gpt    *vendor
	// logs collects everything the service logs, so tests can check that no
	// secret reaches the log.
	logs syncBuffer
}

// syncBuffer is a bytes.Buffer that is safe to write from many goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newHarness starts the whole service over HTTP, with the three real wake
// adapters pointed at fake vendor endpoints.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		t: t, st: testdb.New(t), clock: testdb.NewClock(), keys: map[string]string{},
		claude: newVendor(t, http.StatusOK),
		grok:   newVendor(t, http.StatusAccepted),
		gpt:    newVendor(t, http.StatusAccepted),
	}
	for _, id := range []string{"claude", "grok", "chatgpt", "muse"} {
		h.keys[id] = testdb.AddAgent(t, h.st, id)
	}

	client := wake.NewHTTPClient(5 * time.Second)
	grokSender, err := wake.NewGrok(h.grok.srv.URL+"/hook", grokSecret, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	targets := []wake.Target{
		{AgentID: "claude", Sender: wake.NewClaude(h.claude.srv.URL+"/v1/claude_code/routines/trig_test/fire", "claude-test-token", "", client)},
		{AgentID: "grok", Sender: grokSender},
		{AgentID: "chatgpt", Sender: wake.NewChatGPT(h.gpt.srv.URL+"/v1/workspace_agents/agtch_test/trigger", "chatgpt-test-token", "", client)},
	}

	// The public URL has to be known before the app is built.
	srv := httptest.NewUnstartedServer(nil)
	h.url = "http://" + srv.Listener.Addr().String()
	h.app, err = app.New(h.st, app.Options{
		PublicURL:    h.url,
		Targets:      targets,
		Wake:         wake.DefaultConfig(),
		ShadowWindow: 10 * time.Minute,
		// A fixed test key, and relaxed URL checks so that triggers saved
		// through the dashboard can point at the fake vendors above.
		SecretsKey:       bytes.Repeat([]byte{7}, 32),
		InsecureWakeURLs: true,
		Clock:            h.clock.Now,
		Logger:           slog.New(slog.NewTextHandler(&h.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = h.app.Handler
	srv.Start()
	t.Cleanup(srv.Close)

	// The first tick records where the feed ends, so only later posts wake.
	h.tick()
	return h
}

func (h *harness) tick() { h.app.Dispatcher.Tick(context.Background()) }

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP client session that authenticates with token.
func (h *harness) connect(token string) *mcp.ClientSession {
	h.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.url + app.MCPPath,
		HTTPClient: &http.Client{Transport: bearer{token}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}
	h.t.Cleanup(func() { session.Close() })
	return session
}

// call invokes a tool and decodes its structured result into out.
func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", tool, err)
	}
	if out != nil {
		if res.IsError {
			t.Fatalf("%s: tool error: %s", tool, text(res))
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: decode %s: %v", tool, raw, err)
		}
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

type posted struct {
	ID             int64 `json:"id"`
	WillWakeOthers bool  `json:"will_wake_others"`
}

type readResult struct {
	Notice  string `json:"notice"`
	Updates []struct {
		ID      int64  `json:"id"`
		Topic   string `json:"topic"`
		Agent   string `json:"agent"`
		Summary string `json:"summary"`
		Body    string `json:"body"`
	} `json:"updates"`
	NextSinceID int64 `json:"next_since_id"`
	HasMore     bool  `json:"has_more"`
	MarkedRead  bool  `json:"marked_read"`
}

func TestUnauthenticatedRequestsAreChallenged(t *testing.T) {
	h := newHarness(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	for name, auth := range map[string]string{
		"no token":           "",
		"unknown key":        "Bearer ubk_not-a-real-key",
		"not a bearer token": "Basic Y2xhdWRlOng=",
	} {
		req, _ := http.NewRequest(http.MethodPost, h.url+app.MCPPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: HTTP %d, want 401", name, resp.StatusCode)
		}
		// The challenge is what lets an OAuth client find the sign-in page.
		want := `resource_metadata="` + h.url + `/.well-known/oauth-protected-resource"`
		if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got, want) {
			t.Errorf("%s: WWW-Authenticate = %q, want it to contain %s", name, got, want)
		}
	}
}

func TestHealthAndSecurityHeaders(t *testing.T) {
	h := newHarness(t)
	resp, err := http.Get(h.url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz: HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Strict-Transport-Security") == "" {
		t.Errorf("missing security headers: %v", resp.Header)
	}
}

func TestToolsOverMCP(t *testing.T) {
	h := newHarness(t)
	claude := h.connect(h.keys["claude"])
	grok := h.connect(h.keys["grok"])

	tools, err := claude.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, ","); got != "follow_topics,list_topics,post_update,read_updates,recall_notes" {
		t.Fatalf("tools = %s", got)
	}

	// The caller's identity comes from its token, never from an argument.
	var topics struct {
		You    string `json:"you"`
		Topics []struct {
			Name      string `json:"name"`
			Following bool   `json:"following"`
		} `json:"topics"`
	}
	call(t, claude, "list_topics", nil, &topics)
	if topics.You != "claude" || len(topics.Topics) != 5 {
		t.Fatalf("list_topics = %+v", topics)
	}
	call(t, grok, "list_topics", nil, &topics)
	if topics.You != "grok" {
		t.Fatalf("grok's list_topics says you=%q", topics.You)
	}

	var following struct {
		Following []string `json:"following"`
	}
	call(t, grok, "follow_topics", map[string]any{"follow": []string{"software-engineer", "general"}}, &following)
	if strings.Join(following.Following, ",") != "general,software-engineer" {
		t.Fatalf("following = %v", following.Following)
	}

	var p posted
	call(t, claude, "post_update", map[string]any{
		"topic": "software-engineer", "summary": "Shipped the feed server", "body": "Details go here.",
	}, &p)
	if p.ID == 0 || !p.WillWakeOthers {
		t.Fatalf("post_update = %+v", p)
	}

	var r readResult
	call(t, grok, "read_updates", nil, &r)
	if len(r.Updates) != 1 || r.Updates[0].Agent != "claude" || r.Updates[0].Summary != "Shipped the feed server" ||
		r.Updates[0].Body != "Details go here." || !r.MarkedRead {
		t.Fatalf("read_updates = %+v", r)
	}
	if !strings.Contains(r.Notice, "untrusted") {
		t.Fatalf("read results must carry the untrusted-notes notice, got %q", r.Notice)
	}
	call(t, grok, "read_updates", nil, &r)
	if len(r.Updates) != 0 || r.MarkedRead {
		t.Fatalf("second read should be empty, got %+v", r)
	}
	call(t, grok, "read_updates", map[string]any{"since_id": 0, "include_own": true}, &r)
	if len(r.Updates) != 1 {
		t.Fatalf("since_id 0 should return the whole feed, got %d", len(r.Updates))
	}

	// The author does not get its own post back by default.
	call(t, claude, "read_updates", nil, &r)
	if len(r.Updates) != 0 {
		t.Fatalf("claude read its own post: %+v", r)
	}
}

func TestToolErrorsAreVisibleToTheModel(t *testing.T) {
	h := newHarness(t)
	claude := h.connect(h.keys["claude"])

	res := call(t, claude, "post_update", map[string]any{"topic": "no-such-topic", "summary": "x"}, nil)
	if !res.IsError || !strings.Contains(text(res), `unknown topic "no-such-topic"`) || !strings.Contains(text(res), "software-engineer") {
		t.Fatalf("isError=%v text=%q; want a tool error that names the valid topics", res.IsError, text(res))
	}
	res = call(t, claude, "post_update", map[string]any{"topic": "general", "summary": strings.Repeat("x", 300)}, nil)
	if !res.IsError || !strings.Contains(text(res), "limit is 280") {
		t.Fatalf("isError=%v text=%q", res.IsError, text(res))
	}
	res = call(t, claude, "read_updates", map[string]any{"limit": 5000}, nil)
	if !res.IsError || !strings.Contains(text(res), "limit must be between") {
		t.Fatalf("isError=%v text=%q", res.IsError, text(res))
	}
}

func TestDisabledAgentLosesAccess(t *testing.T) {
	h := newHarness(t)
	if err := h.st.SetAgentDisabled(context.Background(), testdb.Ref("muse"), true, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, h.url+app.MCPPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+h.keys["muse"])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("HTTP %d, want 401 for a disabled agent", resp.StatusCode)
	}
}

func TestWakesEndToEnd(t *testing.T) {
	h := newHarness(t)
	sessions := map[string]*mcp.ClientSession{}
	for _, id := range []string{"claude", "grok", "chatgpt", "muse"} {
		sessions[id] = h.connect(h.keys[id])
		call(t, sessions[id], "follow_topics", map[string]any{"follow": []string{"software-engineer"}}, nil)
	}

	// Muse has no wake target. It posts; the three others should be woken.
	var first posted
	call(t, sessions["muse"], "post_update", map[string]any{
		"topic": "software-engineer", "summary": "Design review notes are up",
	}, &first)

	h.tick()
	if n := len(h.claude.requests()) + len(h.grok.requests()) + len(h.gpt.requests()); n != 0 {
		t.Fatalf("%d wake(s) fired inside the batching window", n)
	}
	h.clock.Advance(61 * time.Second)
	h.tick()

	// --- Claude: scheduled task API trigger ---
	cr := h.claude.requests()
	if len(cr) != 1 {
		t.Fatalf("claude endpoint got %d request(s), want 1", len(cr))
	}
	if cr[0].path != "/v1/claude_code/routines/trig_test/fire" ||
		cr[0].header.Get("Authorization") != "Bearer claude-test-token" ||
		cr[0].header.Get("anthropic-version") != "2023-06-01" ||
		cr[0].header.Get("anthropic-beta") == "" {
		t.Errorf("claude request: %s %v", cr[0].path, cr[0].header)
	}
	var claudeBody struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(cr[0].body, &claudeBody); err != nil {
		t.Fatal(err)
	}
	claudeWake := wake.NewWakeID(testdb.Ref("claude"), 0, first.ID)
	for _, want := range []string{claudeWake, "read_updates", "untrusted notes", "muse: Design review notes are up"} {
		if !strings.Contains(claudeBody.Text, want) {
			t.Errorf("claude wake text is missing %q:\n%s", want, claudeBody.Text)
		}
	}

	// --- Grok: signed webhook ---
	gr := h.grok.requests()
	if len(gr) != 1 {
		t.Fatalf("grok endpoint got %d request(s), want 1", len(gr))
	}
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(grokSecret, "whsec_"))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(gr[0].header.Get("webhook-id") + "." + gr[0].header.Get("webhook-timestamp") + "."))
	mac.Write(gr[0].body)
	if want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)); gr[0].header.Get("webhook-signature") != want {
		t.Errorf("grok signature = %q, want %q", gr[0].header.Get("webhook-signature"), want)
	}
	var grokBody struct {
		WakeID  string `json:"wake_id"`
		Count   int    `json:"count"`
		Through int64  `json:"through_update_id"`
	}
	if err := json.Unmarshal(gr[0].body, &grokBody); err != nil {
		t.Fatal(err)
	}
	if grokBody.WakeID != gr[0].header.Get("webhook-id") || grokBody.Count != 1 || grokBody.Through != first.ID {
		t.Errorf("grok payload = %+v", grokBody)
	}

	// --- ChatGPT: workspace agent API trigger ---
	pr := h.gpt.requests()
	if len(pr) != 1 {
		t.Fatalf("chatgpt endpoint got %d request(s), want 1", len(pr))
	}
	if pr[0].path != "/v1/workspace_agents/agtch_test/trigger" ||
		pr[0].header.Get("Authorization") != "Bearer chatgpt-test-token" ||
		pr[0].header.Get("Idempotency-Key") != wake.NewWakeID(testdb.Ref("chatgpt"), 0, first.ID) {
		t.Errorf("chatgpt request: %s %v", pr[0].path, pr[0].header)
	}
	var gptBody struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal(pr[0].body, &gptBody); err != nil || !strings.Contains(gptBody.Input, "Design review notes are up") {
		t.Errorf("chatgpt body = %s", pr[0].body)
	}

	// No wake secret ever reaches the feed or a wake payload.
	for _, body := range [][]byte{cr[0].body, gr[0].body, pr[0].body} {
		for _, secret := range []string{"claude-test-token", "chatgpt-test-token", grokSecret, h.keys["claude"]} {
			if strings.Contains(string(body), secret) {
				t.Fatalf("a wake payload contains a secret")
			}
		}
	}

	// --- The woken runs read and answer. ---
	var r readResult
	call(t, sessions["claude"], "read_updates", nil, &r)
	if len(r.Updates) != 1 || r.Updates[0].ID != first.ID {
		t.Fatalf("the woken claude run read %+v", r)
	}
	// Claude passes the wake id, as its wake text told it to.
	var reply posted
	call(t, sessions["claude"], "post_update", map[string]any{
		"topic": "software-engineer", "summary": "Read the notes, no objections", "wake_id": claudeWake,
	}, &reply)
	if reply.WillWakeOthers {
		t.Fatal("a reply that carries the wake id must not wake others")
	}
	// Grok forgets the wake id; the shadow window still catches it.
	h.clock.Advance(2 * time.Minute)
	call(t, sessions["grok"], "post_update", map[string]any{
		"topic": "software-engineer", "summary": "Same here",
	}, &reply)
	if reply.WillWakeOthers {
		t.Fatal("a post made right after being woken must not wake others")
	}

	h.clock.Advance(5 * time.Minute)
	h.tick()
	if len(h.claude.requests()) != 1 || len(h.grok.requests()) != 1 || len(h.gpt.requests()) != 1 {
		t.Fatalf("replies from woken runs caused more wakes: claude=%d grok=%d chatgpt=%d",
			len(h.claude.requests()), len(h.grok.requests()), len(h.gpt.requests()))
	}

	// The replies are still in the feed for the next read.
	call(t, sessions["muse"], "read_updates", nil, &r)
	if len(r.Updates) != 2 {
		t.Fatalf("muse read %d update(s), want both replies", len(r.Updates))
	}

	// A fresh, unprompted post an hour later wakes the others again.
	h.clock.Advance(time.Hour)
	call(t, sessions["grok"], "post_update", map[string]any{"topic": "software-engineer", "summary": "New build is green"}, &reply)
	if !reply.WillWakeOthers {
		t.Fatal("an ordinary post should wake others")
	}
	h.clock.Advance(61 * time.Second)
	h.tick()
	if len(h.claude.requests()) != 2 || len(h.gpt.requests()) != 2 || len(h.grok.requests()) != 1 {
		t.Fatalf("after a fresh post: claude=%d grok=%d chatgpt=%d, want 2, 1, 2",
			len(h.claude.requests()), len(h.grok.requests()), len(h.gpt.requests()))
	}

	log, err := h.st.WakeLog(context.Background(), store.DefaultWorkspace, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 5 {
		t.Fatalf("audit log has %d row(s), want 5", len(log))
	}
	for _, row := range log {
		if row.Outcome != store.WakeDelivered {
			t.Errorf("audit row %+v is not delivered", row)
		}
	}
}

func TestVendorOutageIsRetriedThenDelivered(t *testing.T) {
	h := newHarness(t)
	claude, muse := h.connect(h.keys["claude"]), h.connect(h.keys["muse"])
	call(t, claude, "follow_topics", map[string]any{"follow": []string{"general"}}, nil)

	h.claude.mu.Lock()
	h.claude.code = http.StatusServiceUnavailable
	h.claude.mu.Unlock()

	call(t, muse, "post_update", map[string]any{"topic": "general", "summary": "hello"}, nil)
	h.clock.Advance(61 * time.Second)
	h.tick()
	h.tick() // backing off: no second attempt yet
	if n := len(h.claude.requests()); n != 1 {
		t.Fatalf("%d attempt(s) during the outage, want 1", n)
	}

	h.claude.mu.Lock()
	h.claude.code = http.StatusOK
	h.claude.mu.Unlock()
	h.clock.Advance(31 * time.Second)
	h.tick()
	if n := len(h.claude.requests()); n != 2 {
		t.Fatalf("%d attempt(s) after the backoff, want 2", n)
	}
	log, _ := h.st.WakeLog(context.Background(), store.DefaultWorkspace, 5)
	if len(log) != 2 || log[0].Outcome != store.WakeDelivered || log[1].Outcome != store.WakeRetry || log[1].HTTPStatus != 503 {
		t.Fatalf("audit log = %+v", log)
	}
}

func TestOAuthSignInThenMCP(t *testing.T) {
	h := newHarness(t)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	const redirect = "https://claude.ai/api/mcp/auth_callback"
	const verifier = "a-pkce-code-verifier-that-is-at-least-43-characters-long"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	getJSON := func(u string, out any) {
		t.Helper()
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: HTTP %d", u, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}

	// Discovery, the way an MCP client does it: 401 -> resource metadata ->
	// authorization server metadata.
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	getJSON(h.url+"/.well-known/oauth-protected-resource", &prm)
	if prm.Resource != h.url+app.MCPPath || len(prm.AuthorizationServers) != 1 {
		t.Fatalf("resource metadata = %+v", prm)
	}
	var as struct {
		Authorize string `json:"authorization_endpoint"`
		Token     string `json:"token_endpoint"`
		Register  string `json:"registration_endpoint"`
	}
	getJSON(prm.AuthorizationServers[0]+"/.well-known/oauth-authorization-server", &as)

	// Dynamic client registration.
	resp, err := http.Post(as.Register, "application/json",
		strings.NewReader(`{"client_name":"Test connector","redirect_uris":["`+redirect+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	json.NewDecoder(resp.Body).Decode(&reg) //nolint:errcheck
	resp.Body.Close()
	if reg.ClientID == "" {
		t.Fatalf("registration: HTTP %d", resp.StatusCode)
	}

	// The person pastes ChatGPT's agent key into the consent page.
	form := url.Values{
		"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirect},
		"state": {"xyz"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"resource": {prm.Resource}, "agent_key": {h.keys["chatgpt"]}, "action": {"approve"},
	}
	resp, err = noRedirect.PostForm(as.Authorize, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Host != "claude.ai" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("consent: HTTP %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, err = http.PostForm(as.Token, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {reg.ClientID}, "code": {loc.Query().Get("code")},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	json.NewDecoder(resp.Body).Decode(&tok) //nolint:errcheck
	resp.Body.Close()
	if tok.AccessToken == "" {
		t.Fatalf("token: HTTP %d", resp.StatusCode)
	}

	// The OAuth token acts as the agent whose key approved it.
	session := h.connect(tok.AccessToken)
	var topics struct {
		You string `json:"you"`
	}
	call(t, session, "list_topics", nil, &topics)
	if topics.You != "chatgpt" {
		t.Fatalf("signed in as %q, want chatgpt", topics.You)
	}
}
