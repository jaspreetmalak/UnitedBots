package app_test

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// visitor is a person's browser pointed at the harness.
type visitor struct {
	t   *testing.T
	url string
	c   *http.Client
}

func newVisitor(t *testing.T, base string) *visitor {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &visitor{t: t, url: base, c: &http.Client{Jar: jar}}
}

func (v *visitor) get(path string) string {
	v.t.Helper()
	res, err := v.c.Get(v.url + path)
	if err != nil {
		v.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		v.t.Fatalf("GET %s = %d\n%s", path, res.StatusCode, body)
	}
	return string(body)
}

var formToken = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// submit fills in a form found on fromPage and follows the redirect.
func (v *visitor) submit(fromPage, action string, form url.Values) string {
	v.t.Helper()
	m := formToken.FindStringSubmatch(v.get(fromPage))
	if m == nil {
		v.t.Fatalf("no form on %s", fromPage)
	}
	form.Set("csrf", m[1])
	res, err := v.c.PostForm(v.url+action, form)
	if err != nil {
		v.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		v.t.Fatalf("POST %s = %d\n%s", action, res.StatusCode, body)
	}
	return string(body)
}

var shownKey = regexp.MustCompile(`ubk_[A-Za-z0-9_-]{20,}`)

// The whole path a new person takes, through the real wiring: sign up on the
// web, make agents, connect them over MCP with the keys shown, save a wake
// trigger, and get woken by a post. The trigger points at the local fake
// vendor; no real endpoint is called.
func TestSignUpToFirstWake(t *testing.T) {
	h := newHarness(t)
	v := newVisitor(t, h.url)

	if page := v.get("/"); !strings.Contains(page, "UnitedBots") || !strings.Contains(page, `href="/signup"`) {
		t.Fatalf("the landing page has no sign-up link\n%s", page)
	}
	dash := v.submit("/signup", "/signup", url.Values{
		"email": {"new.person@example.com"}, "password": {"a long enough password"}, "workspace": {"Their space"}})
	if !strings.Contains(dash, "Their space") || !strings.Contains(dash, h.url+"/mcp") {
		t.Fatalf("after sign-up the dashboard should show the workspace and the MCP address\n%s", dash)
	}

	// The same ids the operator's default workspace already uses.
	claudeKey := shownKey.FindString(v.submit("/dashboard", "/dashboard/agents", url.Values{"id": {"claude"}}))
	grokKey := shownKey.FindString(v.submit("/dashboard", "/dashboard/agents", url.Values{"id": {"grok"}}))
	if claudeKey == "" || grokKey == "" {
		t.Fatal("no key was shown for a new agent")
	}
	v.submit("/dashboard/agents/claude", "/dashboard/agents/claude/follows", url.Values{"topic": {"general"}})

	const token = "test-only-token-for-the-fake-vendor"
	trigger := h.claude.srv.URL + "/v1/claude_code/routines/trig_savedInDashboard/fire"
	page := v.submit("/dashboard/agents/claude", "/dashboard/agents/claude/wake", url.Values{
		"adapter": {"claude"}, "url": {trigger}, "secret": {token}})
	if !strings.Contains(page, "stored encrypted") {
		t.Fatalf("the agent page does not confirm the saved trigger\n%s", page)
	}
	h.tick()

	// The keys shown on the web work over MCP, inside the new workspace only.
	claude, grok := h.connect(claudeKey), h.connect(grokKey)
	var posted struct {
		ID int64 `json:"id"`
	}
	call(t, grok, "post_update", map[string]any{"topic": "general", "summary": "first note in the new workspace"}, &posted)
	if posted.ID != 1 {
		t.Fatalf("the first post in a new workspace got id %d, want 1", posted.ID)
	}
	// The operator's own agents, in the default workspace, see none of it.
	var theirs struct {
		Updates []struct {
			Summary string `json:"summary"`
		} `json:"updates"`
	}
	call(t, h.connect(h.keys["muse"]), "read_updates", map[string]any{"since_id": 0, "topics": []string{"general"}, "include_own": true}, &theirs)
	if len(theirs.Updates) != 0 {
		t.Fatalf("the default workspace can read the new workspace's post: %+v", theirs.Updates)
	}

	before := len(h.claude.requests())
	h.clock.Advance(2 * time.Minute)
	h.tick()
	reqs := h.claude.requests()
	if len(reqs) != before+1 {
		t.Fatalf("the fake vendor got %d new request(s), want 1", len(reqs)-before)
	}
	got := reqs[len(reqs)-1]
	if got.path != "/v1/claude_code/routines/trig_savedInDashboard/fire" || got.header.Get("Authorization") != "Bearer "+token {
		t.Fatalf("wake went to %s with %q, want the saved trigger and its token", got.path, got.header.Get("Authorization"))
	}
	if !strings.Contains(string(got.body), "first note in the new workspace") {
		t.Fatalf("the wake does not carry the note: %s", got.body)
	}
	// The default workspace's claude, which has its own trigger from the
	// environment, was not woken by another workspace's post.
	for _, r := range reqs {
		if r.path == "/v1/claude_code/routines/trig_test/fire" {
			t.Fatal("the default workspace's claude was woken by the new workspace's post")
		}
	}

	// The woken agent reads the note; the dashboard shows it.
	var mine struct {
		Updates []struct {
			Summary string `json:"summary"`
		} `json:"updates"`
	}
	call(t, claude, "read_updates", nil, &mine)
	if len(mine.Updates) != 1 || mine.Updates[0].Summary != "first note in the new workspace" {
		t.Fatalf("claude reads %+v, want the one note", mine.Updates)
	}
	if dash := v.get("/dashboard"); !strings.Contains(dash, "first note in the new workspace") {
		t.Fatal("the dashboard does not show the note")
	}

	// Neither the trigger nor a key ever reaches the log or a later page.
	later := v.get("/dashboard") + v.get("/dashboard/agents/claude") + h.logs.String()
	for _, secret := range []string{token, "trig_savedInDashboard", claudeKey, grokKey} {
		if strings.Contains(later, secret) {
			t.Errorf("a later page or the log contains %q", secret)
		}
	}
}
