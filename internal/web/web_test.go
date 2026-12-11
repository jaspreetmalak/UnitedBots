package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/authn"
	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

const testPassword = "a long enough password"

// site is the web pages served over TLS on a fresh database, the way a
// browser reaches them in production.
type site struct {
	t     *testing.T
	st    *store.Store
	clock *testdb.Clock
	url   string
	tls   *tls.Config
	logs  *syncBuffer
	// nudges counts calls to the dispatcher's Notify hook.
	nudges int
}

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

func newSite(t *testing.T, mutate func(*Options)) *site {
	t.Helper()
	x := &site{t: t, st: testdb.New(t), clock: testdb.NewClock(), logs: &syncBuffer{}}

	box, err := secretbox.New(bytes.Repeat([]byte{9}, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	x.url = "https://" + srv.Listener.Addr().String()
	opts := Options{
		PublicURL: x.url, MCPPath: "/mcp", Box: box,
		ClientIPHeader: "X-Real-IP",
		Notify:         func() { x.nudges++ },
		Clock:          x.clock.Now,
		Logger:         slog.New(slog.NewTextHandler(x.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mutate != nil {
		mutate(&opts)
	}
	mux := http.NewServeMux()
	New(x.st, opts).Register(mux)
	srv.Config.Handler = mux
	srv.StartTLS()
	t.Cleanup(srv.Close)
	x.tls = srv.Client().Transport.(*http.Transport).TLSClientConfig
	return x
}

// browser is one person's browser: its own cookies, no automatic redirects.
type browser struct {
	t    *testing.T
	site *site
	c    *http.Client
	// ip is sent as the proxy's client-address header.
	ip string
}

func (x *site) browser() *browser {
	x.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		x.t.Fatal(err)
	}
	return &browser{t: x.t, site: x, ip: "198.51.100.7", c: &http.Client{
		Jar:       jar,
		Transport: &http.Transport{TLSClientConfig: x.tls},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

type reply struct {
	status   int
	body     string
	location string
	header   http.Header
	cookies  []*http.Cookie
}

func (b *browser) do(req *http.Request) reply {
	b.t.Helper()
	req.Header.Set("X-Real-IP", b.ip)
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return reply{status: res.StatusCode, body: string(body), location: res.Header.Get("Location"),
		header: res.Header, cookies: res.Cookies()}
}

func (b *browser) get(path string) reply {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodGet, b.site.url+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do(req)
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// token reads the CSRF token the way a browser gets it: from a form on a page.
func (b *browser) token() string {
	b.t.Helper()
	m := csrfField.FindStringSubmatch(b.get("/signin").body + b.get("/dashboard").body)
	if m == nil {
		b.t.Fatal("no form with a csrf field on the page")
	}
	return m[1]
}

// post submits a form with the browser's own CSRF token, like a real form.
func (b *browser) post(path string, form url.Values) reply {
	b.t.Helper()
	form = cloneValues(form)
	form.Set("csrf", b.token())
	return b.rawPost(path, form, nil)
}

// rawPost submits exactly the given form, with optional extra headers.
func (b *browser) rawPost(path string, form url.Values, header map[string]string) reply {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodPost, b.site.url+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return b.do(req)
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func (b *browser) signUp(email string) reply {
	b.t.Helper()
	// The old sign-up form had a workspace name field. A value posted for it is ignored.
	return b.post("/signup", url.Values{"email": {email}, "password": {testPassword}, "workspace": {"Space of " + email}})
}

// member returns a browser signed in to a brand new account.
func (x *site) member(email string) *browser {
	x.t.Helper()
	b := x.browser()
	if r := b.signUp(email); r.status != http.StatusSeeOther || r.location != "/dashboard" {
		x.t.Fatalf("sign up %s = %d to %q, want a redirect to the dashboard\n%s", email, r.status, r.location, r.body)
	}
	return b
}

func (x *site) workspaceOf(email string) string {
	x.t.Helper()
	u, err := x.st.UserByEmail(context.Background(), email)
	if err != nil {
		x.t.Fatalf("user %s: %v", email, err)
	}
	return u.Workspace
}

var keyOnPage = regexp.MustCompile(`ubk_[A-Za-z0-9_-]{20,}`)

// addAgent creates an agent through the dashboard and returns its key.
func (b *browser) addAgent(id string) string {
	b.t.Helper()
	r := b.post("/dashboard/agents", url.Values{"id": {id}})
	key := keyOnPage.FindString(r.body)
	if r.status != http.StatusOK || key == "" {
		b.t.Fatalf("add agent %s = %d, want the key page\n%s", id, r.status, r.body)
	}
	return key
}

func (x *site) agentForKey(key string) (store.Agent, error) {
	return x.st.AgentByKeyHash(context.Background(), authn.HashToken(key))
}

func wantStatus(t *testing.T, r reply, want int, what string) {
	t.Helper()
	if r.status != want {
		t.Fatalf("%s = %d, want %d\n%s", what, r.status, want, r.body)
	}
}

func wantAbsent(t *testing.T, haystack, what string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			t.Errorf("%s contains %q", what, n)
		}
	}
}

// --- Accounts ---

func TestSignUpSignOutSignIn(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	b := x.browser()

	if r := b.get("/"); r.status != http.StatusOK || !strings.Contains(r.body, `href="/signup"`) || !strings.Contains(r.body, `href="/signin"`) {
		t.Fatalf("the landing page = %d, want links to sign up and sign in\n%s", r.status, r.body)
	}
	if r := b.get("/dashboard"); r.status != http.StatusSeeOther || r.location != "/signin" {
		t.Fatalf("the dashboard signed out = %d to %q, want a redirect to sign-in", r.status, r.location)
	}

	r := b.signUp("Ann@Example.com ")
	wantStatus(t, r, http.StatusSeeOther, "sign up")

	// The session cookie cannot be read by scripts, is only sent over TLS
	// and cannot be planted by another host.
	var session, csrf *http.Cookie
	for _, c := range r.cookies {
		switch c.Name {
		case "__Host-ub_session":
			session = c
		case "__Host-ub_csrf":
			csrf = c
		}
	}
	if session == nil || !session.HttpOnly || !session.Secure || session.SameSite != http.SameSiteLaxMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("session cookie = %+v, want HttpOnly, Secure, SameSite=Lax, Path=/, no Domain", session)
	}
	if csrf == nil || !csrf.HttpOnly || !csrf.Secure || csrf.SameSite != http.SameSiteStrictMode {
		t.Fatalf("csrf cookie after sign-up = %+v, want a fresh HttpOnly, Secure, SameSite=Strict one", csrf)
	}

	// The account: a lowercased email, an argon2id hash, its own workspace.
	u, err := x.st.UserByEmail(ctx, "ann@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u.PasswordHash, "$argon2id$") || strings.Contains(u.PasswordHash, testPassword) {
		t.Fatalf("stored password = %q, want an argon2id hash", u.PasswordHash)
	}
	if !strings.HasPrefix(u.Workspace, "ws-") || u.Workspace == store.DefaultWorkspace {
		t.Fatalf("workspace = %q, want a new one of its own", u.Workspace)
	}
	// The database holds a digest of the session token, not the token.
	if _, err := x.st.SessionByToken(ctx, []byte(session.Value), x.clock.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("looking a session up by the raw cookie value = %v, want ErrNotFound", err)
	}
	if _, err := x.st.SessionByToken(ctx, hashToken(session.Value), x.clock.Now()); err != nil {
		t.Fatalf("looking a session up by the cookie's digest: %v", err)
	}

	dash := b.get("/dashboard")
	wantStatus(t, dash, http.StatusOK, "the dashboard after sign-up")
	if !strings.Contains(dash.body, "<h1>Dashboard</h1>") || !strings.Contains(dash.body, "Signed in as ann@example.com") {
		t.Fatalf("the dashboard does not show its heading and the email\n%s", dash.body)
	}
	// No page asks for or shows a workspace name.
	if strings.Contains(dash.body, "Space of") {
		t.Fatalf("the dashboard shows a workspace name\n%s", dash.body)
	}
	form := x.browser().get("/signup")
	wantStatus(t, form, http.StatusOK, "the sign-up page")
	if strings.Contains(form.body, `name="workspace"`) || strings.Contains(strings.ToLower(form.body), "workspace name") {
		t.Fatalf("the sign-up form still asks for a workspace name\n%s", form.body)
	}
	if got := dash.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := dash.header.Get("Content-Security-Policy"); got != "default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'" {
		t.Errorf("Content-Security-Policy = %q", got)
	}

	// Sign out ends the session on the server, not only in the browser.
	wantStatus(t, b.post("/signout", nil), http.StatusSeeOther, "sign out")
	if r := b.get("/dashboard"); r.status != http.StatusSeeOther {
		t.Fatalf("the dashboard after sign-out = %d, want a redirect", r.status)
	}
	if _, err := x.st.SessionByToken(ctx, hashToken(session.Value), x.clock.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the session row after sign-out = %v, want ErrNotFound", err)
	}

	// Wrong password and unknown email get the same answer.
	wrong := b.post("/signin", url.Values{"email": {"ann@example.com"}, "password": {"not the password"}})
	unknown := b.post("/signin", url.Values{"email": {"nobody@example.com"}, "password": {testPassword}})
	wantStatus(t, wrong, http.StatusUnauthorized, "sign in with a wrong password")
	wantStatus(t, unknown, http.StatusUnauthorized, "sign in with an unknown email")
	const same = "That email and password do not match an account."
	if !strings.Contains(wrong.body, same) || !strings.Contains(unknown.body, same) {
		t.Fatal("wrong password and unknown email must show the same message")
	}
	if r := b.get("/dashboard"); r.status != http.StatusSeeOther {
		t.Fatal("a failed sign-in signed the browser in")
	}

	r = b.post("/signin", url.Values{"email": {" ANN@example.com"}, "password": {testPassword}})
	if r.status != http.StatusSeeOther || r.location != "/dashboard" {
		t.Fatalf("sign in = %d to %q, want a redirect to the dashboard\n%s", r.status, r.location, r.body)
	}
	wantStatus(t, b.get("/dashboard"), http.StatusOK, "the dashboard after sign-in")

	// Sessions end by themselves after two weeks.
	x.clock.Advance(sessionTTL + time.Minute)
	if r := b.get("/dashboard"); r.status != http.StatusSeeOther {
		t.Fatalf("the dashboard with an expired session = %d, want a redirect", r.status)
	}

	wantAbsent(t, x.logs.String(), "the log", testPassword, session.Value)
}

func TestSignUpRefusals(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	x.member("taken@example.com")
	b := x.browser()

	for name, tc := range map[string]struct {
		form url.Values
		want int
	}{
		"short password": {url.Values{"email": {"new@example.com"}, "password": {"too short"}}, http.StatusUnprocessableEntity},
		"bad email":      {url.Values{"email": {"not-an-email"}, "password": {testPassword}}, http.StatusUnprocessableEntity},
		"huge password":  {url.Values{"email": {"new@example.com"}, "password": {strings.Repeat("p", 300)}}, http.StatusUnprocessableEntity},
		"taken email":    {url.Values{"email": {"Taken@example.com"}, "password": {testPassword}}, http.StatusConflict},
	} {
		r := b.post("/signup", tc.form)
		wantStatus(t, r, tc.want, name)
		wantAbsent(t, r.body, "the page after "+name, tc.form.Get("password"))
	}
	if _, err := x.st.UserByEmail(ctx, "new@example.com"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused sign-up made a user: %v", err)
	}
	if r := b.get("/dashboard"); r.status != http.StatusSeeOther {
		t.Fatal("a refused sign-up signed the browser in")
	}
}

func TestSignUpCanBeClosed(t *testing.T) {
	x := newSite(t, func(o *Options) { o.SignupClosed = true })
	b := x.browser()
	if r := b.get("/signup"); r.status != http.StatusOK || strings.Contains(r.body, `name="password"`) {
		t.Fatalf("the closed sign-up page = %d, want no form\n%s", r.status, r.body)
	}
	wantStatus(t, b.signUp("ann@example.com"), http.StatusForbidden, "sign up while closed")
	if _, err := x.st.UserByEmail(context.Background(), "ann@example.com"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("sign-up while closed made a user: %v", err)
	}
}

// --- CSRF ---

func TestPostsNeedTheBrowsersOwnCSRFToken(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	victim := x.member("victim@example.com")
	attacker := x.member("attacker@example.com")
	good := victim.token()
	ws := x.workspaceOf("victim@example.com")

	agent := url.Values{"id": {"planted"}}
	withToken := func(tok string) url.Values {
		f := cloneValues(agent)
		f.Set("csrf", tok)
		return f
	}
	for name, r := range map[string]reply{
		"no token":                victim.rawPost("/dashboard/agents", agent, nil),
		"empty token":             victim.rawPost("/dashboard/agents", withToken(""), nil),
		"made-up token":           victim.rawPost("/dashboard/agents", withToken(strings.Repeat("A", 43)), nil),
		"another browser's token": victim.rawPost("/dashboard/agents", withToken(attacker.token()), nil),
		"token in the query only": victim.rawPost("/dashboard/agents?csrf="+good, agent, nil),
		"right token, cross-site": victim.rawPost("/dashboard/agents", withToken(good), map[string]string{"Sec-Fetch-Site": "cross-site"}),
		"right token, other origin": victim.rawPost("/dashboard/agents", withToken(good),
			map[string]string{"Origin": "https://evil.example"}),
	} {
		wantStatus(t, r, http.StatusForbidden, name)
	}
	agents, err := x.st.ListAgents(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 0 {
		t.Fatalf("a refused post created an agent: %+v", agents)
	}

	// Every other form is covered the same way: none works without a token.
	victim.addAgent("claude")
	for _, path := range []string{
		"/signout", "/dashboard/topics", "/dashboard/sharing",
		"/dashboard/agents/claude/rotate-key", "/dashboard/agents/claude/disable", "/dashboard/agents/claude/enable",
		"/dashboard/agents/claude/follows", "/dashboard/agents/claude/wake", "/dashboard/agents/claude/wake/remove",
	} {
		wantStatus(t, victim.rawPost(path, url.Values{}, nil), http.StatusForbidden, "POST "+path+" without a token")
	}
	fresh := x.browser()
	for _, path := range []string{"/signup", "/signin"} {
		form := url.Values{"email": {"new@example.com"}, "password": {testPassword}}
		wantStatus(t, fresh.rawPost(path, form, nil), http.StatusForbidden, "POST "+path+" without a token")
	}
	if _, err := x.st.UserByEmail(ctx, "new@example.com"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a sign-up without a token made a user: %v", err)
	}
	wantStatus(t, victim.get("/dashboard"), http.StatusOK, "the victim is still signed in")
	if a, _ := x.st.AgentByID(ctx, store.AgentRef{Workspace: ws, ID: "claude"}); a.DisabledAt != nil {
		t.Fatal("a post without a token switched the agent off")
	}

	// And the same form with the right token, sent the way a browser sends
	// a same-origin form, goes through.
	r := victim.rawPost("/dashboard/agents", withToken(good), map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": x.url})
	wantStatus(t, r, http.StatusOK, "the same post with the right token")
}

func TestOversizedFormsAreRefused(t *testing.T) {
	x := newSite(t, nil)
	b := x.member("ann@example.com")
	r := b.post("/dashboard/topics", url.Values{"name": {"big"}, "description": {strings.Repeat("x", maxFormBytes)}})
	wantStatus(t, r, http.StatusBadRequest, "a form over the size limit")
}

// --- Rate limits ---

func TestSignInIsRateLimited(t *testing.T) {
	x := newSite(t, nil)
	x.member("ann@example.com")
	b := x.browser()
	try := func(email, password string) int {
		return b.post("/signin", url.Values{"email": {email}, "password": {password}}).status
	}

	// Per email: guesses against one account stop after ten, from any address.
	for i := range signinPerEmailPer15 {
		b.ip = "203.0.113." + string(rune('0'+i%10))
		if got := try("ann@example.com", "wrong guess"); got != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d, want 401", i+1, got)
		}
	}
	b.ip = "203.0.113.77"
	if got := try("ann@example.com", testPassword); got != http.StatusTooManyRequests {
		t.Fatalf("the try after the limit = %d, want 429 even with the right password", got)
	}
	if got := try("someone-else@example.com", "wrong guess"); got != http.StatusUnauthorized {
		t.Fatalf("another email = %d, want it unaffected", got)
	}
	x.clock.Advance(16 * time.Minute)
	if got := try("ann@example.com", testPassword); got != http.StatusSeeOther {
		t.Fatalf("after the window = %d, want the sign-in to work", got)
	}

	// Per address: one caller cannot spray many emails.
	x.clock.Advance(time.Hour)
	b = x.browser()
	b.ip = "192.0.2.50"
	for i := range signinPerIPPer5Min {
		if got := try("user"+string(rune('a'+i))+"@example.com", "wrong guess"); got != http.StatusUnauthorized {
			t.Fatalf("spray %d = %d, want 401", i+1, got)
		}
	}
	if got := try("ann@example.com", testPassword); got != http.StatusTooManyRequests {
		t.Fatalf("the try after the address limit = %d, want 429", got)
	}
	b.ip = "192.0.2.51"
	if got := try("ann@example.com", testPassword); got != http.StatusSeeOther {
		t.Fatalf("another address = %d, want it unaffected", got)
	}
}

func TestSignUpIsRateLimited(t *testing.T) {
	x := newSite(t, nil)
	b := x.browser()
	b.ip = "2001:db8:1:2:aaaa::1"
	for i := range signupPerIPPerHour {
		r := b.signUp("user" + string(rune('a'+i)) + "@example.com")
		wantStatus(t, r, http.StatusSeeOther, "sign-up within the limit")
		b.post("/signout", nil)
	}
	// A different address in the same IPv6 /64 is the same caller.
	b.ip = "2001:db8:1:2:bbbb::2"
	wantStatus(t, b.signUp("one-too-many@example.com"), http.StatusTooManyRequests, "the sign-up after the limit")
	if _, err := x.st.UserByEmail(context.Background(), "one-too-many@example.com"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a rate-limited sign-up made a user: %v", err)
	}
	b.ip = "2001:db8:1:3::1"
	wantStatus(t, b.signUp("elsewhere@example.com"), http.StatusSeeOther, "a sign-up from another network")
	x.clock.Advance(61 * time.Minute)
	b = x.browser()
	b.ip = "2001:db8:1:2:aaaa::1"
	wantStatus(t, b.signUp("later@example.com"), http.StatusSeeOther, "a sign-up after the window")
}

// --- Agents and keys ---

func TestAgentKeyIsShownOnceAndCanBeRevoked(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	b := x.member("ann@example.com")
	ws := x.workspaceOf("ann@example.com")

	r := b.post("/dashboard/agents", url.Values{"id": {"claude"}, "name": {"Claude the first"}})
	wantStatus(t, r, http.StatusOK, "add agent")
	key := keyOnPage.FindString(r.body)
	if key == "" || strings.Count(r.body, key) != 1 {
		t.Fatalf("the key page must show the new key exactly once\n%s", r.body)
	}
	if got := r.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("the key page's Cache-Control = %q, want no-store", got)
	}
	a, err := x.agentForKey(key)
	if err != nil || a.Workspace != ws || a.ID != "claude" || a.DisplayName != "Claude the first" {
		t.Fatalf("the shown key leads to %+v, %v; want ann's claude", a, err)
	}

	// Never again: not on the dashboard, not on the agent's page, not in the log.
	dash, page := b.get("/dashboard"), b.get("/dashboard/agents/claude")
	wantStatus(t, dash, http.StatusOK, "dashboard")
	wantStatus(t, page, http.StatusOK, "agent page")
	if !strings.Contains(dash.body, "Claude the first") {
		t.Fatal("the dashboard does not list the new agent")
	}
	wantAbsent(t, dash.body+page.body, "a later page", key, "ubk_")
	wantAbsent(t, x.logs.String(), "the log", key, "ubk_")

	// The same id twice, and ids that are not slugs, are refused.
	wantStatus(t, b.post("/dashboard/agents", url.Values{"id": {"claude"}}), http.StatusConflict, "a duplicate agent id")
	for _, bad := range []string{"", "Claude", "has space", "../etc", strings.Repeat("a", 33)} {
		wantStatus(t, b.post("/dashboard/agents", url.Values{"id": {bad}}), http.StatusUnprocessableEntity, "agent id "+bad)
	}

	// Making a new key stops the old one at once.
	r = b.post("/dashboard/agents/claude/rotate-key", nil)
	wantStatus(t, r, http.StatusOK, "rotate key")
	newKey := keyOnPage.FindString(r.body)
	if newKey == "" || newKey == key {
		t.Fatalf("rotating must show a different key\n%s", r.body)
	}
	if _, err := x.agentForKey(key); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the old key after rotating = %v, want ErrNotFound", err)
	}
	if _, err := x.agentForKey(newKey); err != nil {
		t.Fatalf("the new key: %v", err)
	}

	// Switching off and on again.
	r = b.post("/dashboard/agents/claude/disable", nil)
	wantStatus(t, r, http.StatusSeeOther, "switch off")
	if a, _ := x.st.AgentByID(ctx, store.AgentRef{Workspace: ws, ID: "claude"}); a.DisabledAt == nil {
		t.Fatal("the agent is not switched off")
	}
	if page := b.get(r.location); !strings.Contains(page.body, "switched off") {
		t.Fatalf("the agent page does not say it is switched off\n%s", page.body)
	}
	wantStatus(t, b.post("/dashboard/agents/claude/enable", nil), http.StatusSeeOther, "switch on")
	if a, _ := x.st.AgentByID(ctx, store.AgentRef{Workspace: ws, ID: "claude"}); a.DisabledAt != nil {
		t.Fatal("the agent is not switched back on")
	}
}

func TestWorkspaceLimits(t *testing.T) {
	x := newSite(t, nil)
	b := x.member("ann@example.com")
	for i := range maxAgentsPerSpace {
		b.addAgent("agent-" + string(rune('a'+i)))
	}
	wantStatus(t, b.post("/dashboard/agents", url.Values{"id": {"one-more"}}), http.StatusUnprocessableEntity, "an agent over the limit")

	// The workspace starts with one topic.
	for i := 1; i < maxTopicsPerSpace; i++ {
		r := b.post("/dashboard/topics", url.Values{"name": {"topic-" + string(rune('a'+i/26)) + string(rune('a'+i%26))}})
		wantStatus(t, r, http.StatusSeeOther, "a topic within the limit")
	}
	wantStatus(t, b.post("/dashboard/topics", url.Values{"name": {"one-more"}}), http.StatusUnprocessableEntity, "a topic over the limit")
}

func TestTopicsAndFollows(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	b := x.member("ann@example.com")
	ws := x.workspaceOf("ann@example.com")
	b.addAgent("claude")
	who := store.AgentRef{Workspace: ws, ID: "claude"}

	wantStatus(t, b.post("/dashboard/topics", url.Values{"name": {"releases"}, "description": {"What shipped"}}), http.StatusSeeOther, "add topic")
	wantStatus(t, b.post("/dashboard/topics", url.Values{"name": {"releases"}}), http.StatusConflict, "a duplicate topic")
	wantStatus(t, b.post("/dashboard/topics", url.Values{"name": {"Not A Slug"}}), http.StatusUnprocessableEntity, "a bad topic name")
	if dash := b.get("/dashboard"); !strings.Contains(dash.body, "What shipped") {
		t.Fatal("the dashboard does not list the new topic")
	}

	follows := func() []string {
		got, err := x.st.FollowedTopics(ctx, who)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Ticked topics are followed; a name that is not a topic here is ignored.
	r := b.post("/dashboard/agents/claude/follows", url.Values{"topic": {"releases", "general", "no-such-topic"}})
	wantStatus(t, r, http.StatusSeeOther, "save follows")
	if got := follows(); len(got) != 2 || got[0] != "general" || got[1] != "releases" {
		t.Fatalf("follows = %v, want general and releases", got)
	}
	page := b.get("/dashboard/agents/claude")
	if strings.Count(page.body, " checked") != 2 {
		t.Fatalf("the agent page should show two ticked topics\n%s", page.body)
	}
	// Unticked topics are unfollowed.
	wantStatus(t, b.post("/dashboard/agents/claude/follows", url.Values{"topic": {"releases"}}), http.StatusSeeOther, "save follows again")
	if got := follows(); len(got) != 1 || got[0] != "releases" {
		t.Fatalf("follows = %v, want only releases", got)
	}
}

// --- Wake triggers ---

const (
	testTriggerURL   = "https://api.anthropic.com/v1/claude_code/routines/trig_0123456789abcdefTESTONLY/fire"
	testTriggerToken = "test-only-wake-token-7f3a9c"
)

func TestWakeTriggerIsSealedAndNeverShown(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	b := x.member("ann@example.com")
	ws := x.workspaceOf("ann@example.com")
	b.addAgent("claude")

	r := b.post("/dashboard/agents/claude/wake", url.Values{
		"adapter": {"claude"}, "url": {testTriggerURL}, "secret": {testTriggerToken},
		"conversation_key": {"ignored-for-claude"},
	})
	wantStatus(t, r, http.StatusSeeOther, "save trigger")
	if x.nudges != 1 {
		t.Errorf("saving a trigger nudged the dispatcher %d times, want 1", x.nudges)
	}

	// What is stored is ciphertext.
	rows, err := x.st.AllWakeTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Agent != (store.AgentRef{Workspace: ws, ID: "claude"}) || rows[0].Adapter != "claude" {
		t.Fatalf("stored triggers = %+v, want one for ann's claude", rows)
	}
	sealed := string(rows[0].Sealed)
	if len(sealed) < 40 {
		t.Fatalf("the sealed trigger is only %d bytes", len(sealed))
	}
	wantAbsent(t, sealed, "the stored row", testTriggerURL, testTriggerToken, "api.anthropic.com", "trig_", "ignored-for-claude")

	// No page shows it again, and it never reaches the log.
	saved := b.get(r.location)
	dash := b.get("/dashboard")
	if !strings.Contains(saved.body, "stored encrypted") || !strings.Contains(saved.body, "Remove trigger") {
		t.Fatalf("the agent page does not say a trigger is saved\n%s", saved.body)
	}
	everything := saved.body + dash.body + x.logs.String()
	wantAbsent(t, everything, "a page or the log", testTriggerURL, testTriggerToken, "trig_0123456789abcdefTESTONLY")

	// Removing it deletes the row.
	wantStatus(t, b.post("/dashboard/agents/claude/wake/remove", nil), http.StatusSeeOther, "remove trigger")
	if rows, _ := x.st.AllWakeTargets(ctx); len(rows) != 0 {
		t.Fatalf("after removing, stored triggers = %+v", rows)
	}
}

func TestWakeTriggerRefusals(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	b := x.member("ann@example.com")
	b.addAgent("claude")

	const marker = "SECRET-MARKER-51d0"
	for name, form := range map[string]url.Values{
		"no vendor":         {"url": {testTriggerURL}, "secret": {marker}},
		"unknown vendor":    {"adapter": {"muse"}, "url": {testTriggerURL}, "secret": {marker}},
		"wrong host":        {"adapter": {"claude"}, "url": {"https://evil.example/" + marker}, "secret": {marker}},
		"look-alike host":   {"adapter": {"claude"}, "url": {"https://api.anthropic.com.evil.example/v1/claude_code/routines/trig_" + marker + "/fire"}, "secret": {marker}},
		"plain http":        {"adapter": {"claude"}, "url": {strings.Replace(testTriggerURL, "https://", "http://", 1)}, "secret": {marker}},
		"credentials in it": {"adapter": {"chatgpt"}, "url": {"https://user:" + marker + "@api.chatgpt.com/v1/workspace_agents/a/trigger"}, "secret": {marker}},
		"metadata address":  {"adapter": {"grok"}, "url": {"http://169.254.169.254/" + marker}, "secret": {"whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"}},
		"no secret":         {"adapter": {"claude"}, "url": {testTriggerURL}},
		"bad grok secret":   {"adapter": {"grok"}, "url": {"https://hooks.example/" + marker}, "secret": {marker}},
	} {
		r := b.post("/dashboard/agents/claude/wake", form)
		wantStatus(t, r, http.StatusUnprocessableEntity, name)
		// A refused form is not echoed back: not the URL, not the secret.
		wantAbsent(t, r.body, "the page after "+name, marker, "evil.example", "169.254.169.254")
	}
	if rows, _ := x.st.AllWakeTargets(ctx); len(rows) != 0 {
		t.Fatalf("a refused trigger was stored: %+v", rows)
	}
	wantAbsent(t, x.logs.String(), "the log", marker)
	if x.nudges != 0 {
		t.Errorf("refused triggers nudged the dispatcher %d times", x.nudges)
	}
}

func TestWakeTriggersAreOffWithoutAKey(t *testing.T) {
	x := newSite(t, func(o *Options) { o.Box = nil })
	b := x.member("ann@example.com")
	b.addAgent("claude")

	page := b.get("/dashboard/agents/claude")
	if !strings.Contains(page.body, "not switched on") || strings.Contains(page.body, `name="secret"`) {
		t.Fatalf("without a key the agent page must say wake-ups are off and show no form\n%s", page.body)
	}
	r := b.post("/dashboard/agents/claude/wake", url.Values{"adapter": {"claude"}, "url": {testTriggerURL}, "secret": {testTriggerToken}})
	wantStatus(t, r, http.StatusServiceUnavailable, "saving a trigger without a key")
	if rows, _ := x.st.AllWakeTargets(context.Background()); len(rows) != 0 {
		t.Fatalf("a trigger was stored without a key: %+v", rows)
	}
	wantAbsent(t, r.body+x.logs.String(), "the page or the log", testTriggerToken, testTriggerURL)
}

// Without a key, the agent page hands whoever runs the server a fresh one to
// copy into its environment. It must be a real key, new on every view, kept
// out of the log, and gone once the server has a key.
func TestAgentPageSuggestsAKeyOnlyWhileTheServerHasNone(t *testing.T) {
	suggestion := regexp.MustCompile(`<pre class="copy wrap"><code>([^<]+)</code></pre>\s*<p class="hint">This value was made for this page view only`)
	suggested := func(t *testing.T, body string) string {
		t.Helper()
		m := suggestion.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("the agent page suggests no key\n%s", body)
		}
		return html.UnescapeString(m[1])
	}

	x := newSite(t, func(o *Options) { o.Box = nil })
	b := x.member("ann@example.com")
	b.addAgent("claude")

	page := b.get("/dashboard/agents/claude")
	wantStatus(t, page, http.StatusOK, "agent page without a key")
	if got := page.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("the page with a suggested key has Cache-Control %q, want no-store", got)
	}
	if !strings.Contains(page.body, "SECRETS_KEY") {
		t.Errorf("the page does not name the variable to set")
	}
	first := suggested(t, page.body)
	key, err := secretbox.ParseKey(first)
	if err != nil {
		t.Fatalf("the suggested key is not one the server accepts: %v", err)
	}
	if _, err := secretbox.New(key); err != nil {
		t.Fatalf("the suggested key cannot be used: %v", err)
	}
	second := suggested(t, b.get("/dashboard/agents/claude").body)
	if first == second {
		t.Fatalf("two page views suggested the same key")
	}
	wantAbsent(t, x.logs.String(), "the log", first, second)

	// A server that has its key suggests nothing and never names the variable.
	y := newSite(t, nil)
	c := y.member("ann@example.com")
	c.addAgent("claude")
	withKey := c.get("/dashboard/agents/claude")
	wantStatus(t, withKey, http.StatusOK, "agent page with a key")
	if suggestion.MatchString(withKey.body) || strings.Contains(withKey.body, "SECRETS_KEY") {
		t.Fatalf("a server that has a key still suggests one\n%s", withKey.body)
	}
}

// --- Workspace isolation ---

// Two accounts that reuse the same agent id. Nothing one does or sees
// reaches the other.
func TestAccountsAreIsolated(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	ann, bob := x.member("ann@example.com"), x.member("bob@example.com")
	annWS, bobWS := x.workspaceOf("ann@example.com"), x.workspaceOf("bob@example.com")
	if annWS == bobWS {
		t.Fatal("two accounts share a workspace")
	}

	annKey := ann.addAgent("claude")
	bobKey := bob.addAgent("claude")
	bobOnlyKey := bob.addAgent("bob-only-agent")
	wantStatus(t, bob.post("/dashboard/topics", url.Values{"name": {"bob-private-topic"}, "description": {"bob topic words"}}), http.StatusSeeOther, "bob adds a topic")
	wantStatus(t, bob.post("/dashboard/agents/claude/wake", url.Values{"adapter": {"claude"}, "url": {testTriggerURL}, "secret": {testTriggerToken}}), http.StatusSeeOther, "bob saves a trigger")
	if _, err := x.st.InsertUpdate(ctx, store.NewUpdate{
		Author: store.AgentRef{Workspace: bobWS, ID: "claude"}, Topic: "general", Summary: "bob private note", Now: x.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.st.InsertUpdate(ctx, store.NewUpdate{
		Author: store.AgentRef{Workspace: annWS, ID: "claude"}, Topic: "general", Summary: "ann own note", Now: x.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Ann sees her own things and none of Bob's.
	// Naming another workspace in the address changes nothing.
	dash := ann.get("/dashboard?workspace=" + bobWS + "&workspace_id=" + bobWS)
	page := ann.get("/dashboard/agents/claude?workspace=" + bobWS)
	wantStatus(t, dash, http.StatusOK, "ann's dashboard")
	wantStatus(t, page, http.StatusOK, "ann's agent page")
	if !strings.Contains(dash.body, "ann own note") {
		t.Fatal("ann's dashboard does not show her own note")
	}
	wantAbsent(t, dash.body+page.body, "ann's pages",
		"bob-only-agent", "bob-private-topic", "bob topic words", "bob private note", "bob@example.com", bobWS)
	if strings.Contains(page.body, "Remove trigger") {
		t.Fatal("ann's agent page shows bob's saved trigger for the same agent id")
	}
	if bobDash := bob.get("/dashboard"); !strings.Contains(bobDash.body, "bob private note") || strings.Contains(bobDash.body, "ann own note") {
		t.Fatal("bob's dashboard must show his note and not ann's")
	}

	// An agent that only Bob has does not exist for Ann, whatever she posts.
	wantStatus(t, ann.get("/dashboard/agents/bob-only-agent"), http.StatusNotFound, "ann opens bob's agent")
	for _, action := range []string{"rotate-key", "disable", "enable", "follows", "wake", "wake/remove"} {
		form := url.Values{"adapter": {"claude"}, "url": {testTriggerURL}, "secret": {testTriggerToken}, "topic": {"general"},
			// A workspace named in the form or the query is never used.
			"workspace": {bobWS}, "workspace_id": {bobWS}}
		r := ann.post("/dashboard/agents/bob-only-agent/"+action+"?workspace="+bobWS, form)
		wantStatus(t, r, http.StatusNotFound, "ann posts "+action+" to bob's agent")
	}
	if a, err := x.agentForKey(bobOnlyKey); err != nil || a.DisabledAt != nil {
		t.Fatalf("bob's agent after ann's attempts = %+v, %v; want it untouched", a, err)
	}

	// What Ann does to her "claude" leaves Bob's "claude" alone.
	wantStatus(t, ann.post("/dashboard/agents/claude/rotate-key", nil), http.StatusOK, "ann rotates her key")
	wantStatus(t, ann.post("/dashboard/agents/claude/disable", nil), http.StatusSeeOther, "ann switches her agent off")
	wantStatus(t, ann.post("/dashboard/agents/claude/wake/remove", nil), http.StatusSeeOther, "ann removes her (absent) trigger")
	wantStatus(t, ann.post("/dashboard/agents/claude/follows", url.Values{"topic": {"general", "bob-private-topic"}}), http.StatusSeeOther, "ann saves follows")
	if _, err := x.agentForKey(annKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ann's old key = %v, want ErrNotFound", err)
	}
	if a, err := x.agentForKey(bobKey); err != nil || a.Workspace != bobWS || a.DisabledAt != nil {
		t.Fatalf("bob's claude after ann changed hers = %+v, %v; want it untouched", a, err)
	}
	if infos, _ := x.st.WakeTargetInfos(ctx, bobWS); len(infos) != 1 {
		t.Fatalf("bob's trigger after ann removed hers = %+v, want it still there", infos)
	}
	if infos, _ := x.st.WakeTargetInfos(ctx, annWS); len(infos) != 0 {
		t.Fatalf("ann has a trigger she never saved: %+v", infos)
	}
	if got, _ := x.st.FollowedTopics(ctx, store.AgentRef{Workspace: annWS, ID: "claude"}); len(got) != 1 || got[0] != "general" {
		t.Fatalf("ann's follows = %v, want only her own general", got)
	}
	if got, _ := x.st.FollowedTopics(ctx, store.AgentRef{Workspace: bobWS, ID: "claude"}); len(got) != 0 {
		t.Fatalf("ann's form changed bob's follows: %v", got)
	}

	// New things land in the poster's own workspace, whatever the form says.
	ann.post("/dashboard/agents?workspace="+bobWS, url.Values{"id": {"ann-new-agent"}, "workspace": {bobWS}})
	ann.post("/dashboard/topics?workspace="+bobWS, url.Values{"name": {"ann-new-topic"}, "workspace": {bobWS}})
	if _, err := x.st.AgentByID(ctx, store.AgentRef{Workspace: annWS, ID: "ann-new-agent"}); err != nil {
		t.Fatalf("ann's new agent is not in her workspace: %v", err)
	}
	if _, err := x.st.AgentByID(ctx, store.AgentRef{Workspace: bobWS, ID: "ann-new-agent"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ann's new agent landed in bob's workspace: %v", err)
	}
	bobTopics, _ := x.st.TopicNames(ctx, bobWS)
	for _, name := range bobTopics {
		if name == "ann-new-topic" {
			t.Fatal("ann's new topic landed in bob's workspace")
		}
	}

	// The default workspace, which has no web account, is out of reach too.
	testdb.AddAgent(t, x.st, "operator-agent")
	wantStatus(t, ann.get("/dashboard/agents/operator-agent"), http.StatusNotFound, "ann opens a default-workspace agent")
}

func TestStaticFiles(t *testing.T) {
	x := newSite(t, nil)
	b := x.browser()
	r := b.get("/static/app.css")
	if r.status != http.StatusOK || !strings.HasPrefix(r.header.Get("Content-Type"), "text/css") {
		t.Fatalf("app.css = %d %q", r.status, r.header.Get("Content-Type"))
	}
	wantStatus(t, b.get("/static/logo.svg"), http.StatusOK, "logo")
	// The stylesheet loads its fonts from this server and nothing from anywhere else.
	for _, name := range []string{"IBMPlexMono-Regular.woff2", "IBMPlexMono-Medium.woff2", "IBMPlexMono-SemiBold.woff2"} {
		if !strings.Contains(r.body, `url("/static/fonts/`+name+`")`) {
			t.Errorf("app.css does not load %s", name)
		}
		f := b.get("/static/fonts/" + name)
		if f.status != http.StatusOK || f.header.Get("Content-Type") != "font/woff2" {
			t.Errorf("%s = %d %q, want 200 font/woff2", name, f.status, f.header.Get("Content-Type"))
		}
	}
	wantStatus(t, b.get("/static/fonts/OFL.txt"), http.StatusOK, "the font licence")
	if n := strings.Count(r.body, "url("); n != 3 {
		t.Errorf("app.css has %d url() references, want only the 3 fonts", n)
	}
	for _, bad := range []string{"http://", "https://", "@import", "data:"} {
		if strings.Contains(strings.ReplaceAll(r.body, "no data: URIs", ""), bad) {
			t.Errorf("app.css contains %q", bad)
		}
	}
	wantStatus(t, b.get("/static/fonts/"), http.StatusNotFound, "a font directory listing")
	wantStatus(t, b.get("/static/"), http.StatusNotFound, "a directory listing")
	wantStatus(t, b.get("/templates/layout.html"), http.StatusNotFound, "a template file")
	wantStatus(t, b.get("/static/layout.html"), http.StatusNotFound, "a template through /static/")
}

// --- What agents may post ---

var checkedScope = regexp.MustCompile(`name="scope" value="([a-z]+)"[^>]* checked`)

func TestSharingSettingOnTheDashboard(t *testing.T) {
	x := newSite(t, nil)
	ctx := context.Background()
	ann, bob := x.member("ann@example.com"), x.member("bob@example.com")
	annWS, bobWS := x.workspaceOf("ann@example.com"), x.workspaceOf("bob@example.com")

	scopeOf := func(ws string) string {
		t.Helper()
		got, err := x.st.WorkspacePostScope(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	shown := func(b *browser) string {
		t.Helper()
		page := b.get("/dashboard")
		wantStatus(t, page, http.StatusOK, "dashboard")
		m := checkedScope.FindAllStringSubmatch(page.body, -1)
		if len(m) != 1 {
			t.Fatalf("the dashboard checks %d choices for what agents may post, want exactly one\n%s", len(m), page.body)
		}
		return m[0][1]
	}

	// A new account starts with everything shared, and the page shows both
	// choices.
	page := ann.get("/dashboard").body
	for _, want := range []string{"What agents may post", `action="/dashboard/sharing"`, "Everything I share", "Work only", `value="everything"`, `value="work"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the dashboard does not show %q", want)
		}
	}
	if shown(ann) != store.PostScopeEverything || scopeOf(annWS) != store.PostScopeEverything {
		t.Fatalf("a new workspace starts with %q shown and %q stored, want everything", shown(ann), scopeOf(annWS))
	}

	r := ann.post("/dashboard/sharing", url.Values{"scope": {"work"}})
	if r.status != http.StatusSeeOther || r.location != "/dashboard?done=sharing" {
		t.Fatalf("saving the setting = %d to %q", r.status, r.location)
	}
	if !strings.Contains(ann.get("/dashboard?done=sharing").body, "Saved.") {
		t.Error("no confirmation after saving the setting")
	}
	if shown(ann) != store.PostScopeWork || scopeOf(annWS) != store.PostScopeWork {
		t.Fatalf("after saving: %q shown, %q stored, want work", shown(ann), scopeOf(annWS))
	}
	// Bob's workspace did not change with ann's.
	if shown(bob) != store.PostScopeEverything || scopeOf(bobWS) != store.PostScopeEverything {
		t.Fatalf("bob's setting changed with ann's: %q shown, %q stored", shown(bob), scopeOf(bobWS))
	}

	// Anything but the two choices is refused and changes nothing.
	for _, bad := range []string{"", "all", "Everything", "work; drop"} {
		wantStatus(t, ann.post("/dashboard/sharing", url.Values{"scope": {bad}}), http.StatusUnprocessableEntity, "scope "+bad)
	}
	if scopeOf(annWS) != store.PostScopeWork {
		t.Fatalf("a refused choice changed the setting to %q", scopeOf(annWS))
	}

	// The workspace comes from the session. Naming another one in the form
	// or the address changes only the sender's own.
	r = bob.post("/dashboard/sharing?workspace="+annWS, url.Values{"scope": {"work"}, "workspace": {annWS}})
	wantStatus(t, r, http.StatusSeeOther, "bob saves with ann's workspace named")
	wantStatus(t, ann.post("/dashboard/sharing?workspace="+bobWS, url.Values{"scope": {"everything"}, "workspace": {bobWS}}), http.StatusSeeOther, "ann saves with bob's workspace named")
	if scopeOf(annWS) != store.PostScopeEverything || scopeOf(bobWS) != store.PostScopeWork {
		t.Fatalf("after each saved with the other's workspace named: ann %q, bob %q; want everything and work", scopeOf(annWS), scopeOf(bobWS))
	}
	if got, _ := x.st.WorkspacePostScope(ctx, store.DefaultWorkspace); got != store.PostScopeEverything {
		t.Fatalf("the default workspace's setting changed: %q", got)
	}

	// Signed out, the form does nothing.
	out := x.browser()
	if r := out.post("/dashboard/sharing", url.Values{"scope": {"work"}}); r.status == http.StatusSeeOther && r.location == "/dashboard?done=sharing" {
		t.Fatal("a signed-out browser saved the setting")
	}
}

// The setup steps carry one line to paste into an app's own instructions,
// for apps that ignore the server's guidance. It is shown wherever the setup
// steps are, and it names only tools the server has.
func TestSetupStepsCarryTheStandingLine(t *testing.T) {
	x := newSite(t, nil)
	b := x.member("ann@example.com")
	b.addAgent("claude")

	line := regexp.MustCompile(`(?s)<pre class="copy wrap"><code>(Always use UnitedBots\..*?)</code></pre>`)
	tool := regexp.MustCompile(`\b[a-z]+_[a-z]+\b`)
	for _, path := range []string{"/dashboard", "/dashboard/agents/claude"} {
		page := b.get(path)
		wantStatus(t, page, http.StatusOK, path)
		m := line.FindStringSubmatch(page.body)
		if m == nil {
			t.Fatalf("%s does not show the line to paste\n%s", path, page.body)
		}
		names := tool.FindAllString(m[1], -1)
		if strings.Join(names, ",") != "recall_notes,post_update" {
			t.Errorf("%s: the line names tools %v, want recall_notes and post_update", path, names)
		}
		for _, want := range []string{"At the start of every chat", "personal preferences", "custom instructions"} {
			if !strings.Contains(page.body, want) {
				t.Errorf("%s does not say %q", path, want)
			}
		}
	}
}
