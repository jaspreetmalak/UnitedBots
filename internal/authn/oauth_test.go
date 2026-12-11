package authn

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

const (
	testIssuer   = "https://feed.example.test"
	testRedirect = "https://client.example.test/callback"
	testVerifier = "a-pkce-code-verifier-that-is-at-least-43-characters-long"
)

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type oauthRig struct {
	t        *testing.T
	st       *store.Store
	clock    *testdb.Clock
	verifier *Verifier
	srv      *httptest.Server
	client   *http.Client
	key      string // claude's API key
}

func newOAuthRig(t *testing.T) *oauthRig {
	t.Helper()
	st := testdb.New(t)
	clock := testdb.NewClock()
	v := NewVerifier(st, clock.Now)
	o := NewOAuthServer(st, v, testIssuer+"/", "/mcp", clock.Now, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	o.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &oauthRig{
		t: t, st: st, clock: clock, verifier: v, srv: srv,
		key: testdb.AddAgent(t, st, "claude"),
		// Redirects are the result under test, so never follow them.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (r *oauthRig) getJSON(path string, out any) *http.Response {
	r.t.Helper()
	resp, err := r.client.Get(r.srv.URL + path)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			r.t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp
}

func (r *oauthRig) register(redirects ...string) string {
	r.t.Helper()
	body, _ := json.Marshal(map[string]any{"client_name": "Test client", "redirect_uris": redirects})
	resp, err := r.client.Post(r.srv.URL+"/oauth/register", "application/json", strings.NewReader(string(body)))
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		r.t.Fatalf("register: HTTP %d", resp.StatusCode)
	}
	var out struct {
		ClientID string `json:"client_id"`
		Method   string `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		r.t.Fatal(err)
	}
	if !strings.HasPrefix(out.ClientID, prefixClient) || out.Method != "none" {
		r.t.Fatalf("registration response = %+v", out)
	}
	return out.ClientID
}

func authorizeForm(clientID, redirect string) url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {"state-123"},
		"code_challenge":        {challengeFor(testVerifier)},
		"code_challenge_method": {"S256"},
		"resource":              {testIssuer + "/mcp"},
	}
}

// approve posts the consent form and returns the redirect target.
func (r *oauthRig) approve(form url.Values, key string) (*http.Response, *url.URL) {
	r.t.Helper()
	form = cloneValues(form)
	form.Set("agent_key", key)
	form.Set("action", "approve")
	resp, err := r.client.PostForm(r.srv.URL+"/oauth/authorize", form)
	if err != nil {
		r.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return resp, nil
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		r.t.Fatal(err)
	}
	return resp, loc
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
}

func (r *oauthRig) token(form url.Values) (int, tokenResponse) {
	r.t.Helper()
	resp, err := r.client.PostForm(r.srv.URL+"/oauth/token", form)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		r.t.Fatalf("decode token response: %v", err)
	}
	return resp.StatusCode, out
}

// code runs registration and consent and returns the client id and a fresh code.
func (r *oauthRig) code() (clientID, code string) {
	r.t.Helper()
	clientID = r.register(testRedirect)
	_, loc := r.approve(authorizeForm(clientID, testRedirect), r.key)
	if loc == nil || loc.Query().Get("code") == "" {
		r.t.Fatal("consent did not produce a code")
	}
	return clientID, loc.Query().Get("code")
}

func codeGrant(clientID, code, verifier string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"redirect_uri":  {testRedirect},
		"code_verifier": {verifier},
	}
}

func (r *oauthRig) verify(token string) (*auth.TokenInfo, error) {
	return r.verifier.Verify(context.Background(), token, nil)
}

func TestMetadataDocuments(t *testing.T) {
	r := newOAuthRig(t)

	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		if resp := r.getJSON(path, &prm); resp.StatusCode != 200 {
			t.Fatalf("%s: HTTP %d", path, resp.StatusCode)
		}
		if prm.Resource != testIssuer+"/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != testIssuer {
			t.Fatalf("%s = %+v", path, prm)
		}
	}

	var as map[string]any
	r.getJSON("/.well-known/oauth-authorization-server", &as)
	want := map[string]string{
		"issuer":                 testIssuer,
		"authorization_endpoint": testIssuer + "/oauth/authorize",
		"token_endpoint":         testIssuer + "/oauth/token",
		"registration_endpoint":  testIssuer + "/oauth/register",
	}
	for k, v := range want {
		if as[k] != v {
			t.Errorf("%s = %v, want %s", k, as[k], v)
		}
	}
	if methods, _ := as["code_challenge_methods_supported"].([]any); len(methods) != 1 || methods[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v, want only S256", as["code_challenge_methods_supported"])
	}
}

func TestAuthorizationCodeFlow(t *testing.T) {
	r := newOAuthRig(t)
	clientID := r.register(testRedirect)
	form := authorizeForm(clientID, testRedirect)

	// The consent page renders, names the client, and cannot be framed.
	resp, err := r.client.Get(r.srv.URL + "/oauth/authorize?" + form.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "Test client") || !strings.Contains(string(page), "client.example.test") {
		t.Fatalf("consent page: HTTP %d\n%s", resp.StatusCode, page)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("consent page is missing its anti-framing headers")
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("consent page should not be cached")
	}

	_, loc := r.approve(form, r.key)
	if loc == nil {
		t.Fatal("approval did not redirect")
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != testRedirect {
		t.Fatalf("redirected to %s, want %s", got, testRedirect)
	}
	if loc.Query().Get("state") != "state-123" {
		t.Fatalf("state was not returned: %s", loc.RawQuery)
	}
	code := loc.Query().Get("code")

	status, tok := r.token(codeGrant(clientID, code, testVerifier))
	if status != 200 || tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 ||
		!strings.HasPrefix(tok.AccessToken, prefixAccess) || !strings.HasPrefix(tok.RefreshToken, prefixRefresh) {
		t.Fatalf("token response: HTTP %d %+v", status, tok)
	}

	info, err := r.verify(tok.AccessToken)
	if err != nil || info.UserID != "default/claude" {
		t.Fatalf("access token verify = %+v, %v; want agent claude", info, err)
	}
	if info.Expiration.Before(time.Now().Add(50*time.Minute)) || info.Expiration.After(time.Now().Add(70*time.Minute)) {
		t.Fatalf("access token expiry = %v, want about an hour out", info.Expiration)
	}

	// The code is single-use.
	if status, tok := r.token(codeGrant(clientID, code, testVerifier)); status != 400 || tok.Error != "invalid_grant" {
		t.Fatalf("second redemption: HTTP %d %+v, want invalid_grant", status, tok)
	}

	// The access token dies after its hour.
	r.clock.Advance(time.Hour + time.Second)
	if _, err := r.verify(tok.AccessToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expired access token verify err = %v, want ErrInvalidToken", err)
	}
}

func TestCodeExchangeRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r *oauthRig, clientID string, form url.Values)
	}{
		{"wrong PKCE verifier", func(_ *oauthRig, _ string, f url.Values) {
			f.Set("code_verifier", "a-different-verifier-that-is-also-at-least-43-chars")
		}},
		{"missing PKCE verifier", func(_ *oauthRig, _ string, f url.Values) { f.Del("code_verifier") }},
		{"different redirect_uri", func(_ *oauthRig, _ string, f url.Values) {
			f.Set("redirect_uri", "https://client.example.test/other")
		}},
		{"another client's id", func(r *oauthRig, _ string, f url.Values) {
			f.Set("client_id", r.register("https://attacker.example.test/cb"))
		}},
		{"expired code", func(r *oauthRig, _ string, _ url.Values) { r.clock.Advance(5*time.Minute + time.Second) }},
		{"garbage code", func(_ *oauthRig, _ string, f url.Values) { f.Set("code", "ubc_not-a-real-code") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newOAuthRig(t)
			clientID, code := r.code()
			form := codeGrant(clientID, code, testVerifier)
			tc.mutate(r, clientID, form)
			status, tok := r.token(form)
			if status != 400 || tok.Error != "invalid_grant" || tok.AccessToken != "" {
				t.Fatalf("HTTP %d %+v, want invalid_grant and no token", status, tok)
			}
			// A failed attempt burns the code: the right request no longer works either.
			if tc.name != "garbage code" {
				if status, _ := r.token(codeGrant(clientID, code, testVerifier)); status != 400 {
					t.Fatalf("code survived a failed redemption: HTTP %d", status)
				}
			}
		})
	}
}

func TestConsentRejections(t *testing.T) {
	r := newOAuthRig(t)
	clientID := r.register(testRedirect)

	t.Run("wrong key shows the form again and issues nothing", func(t *testing.T) {
		resp, loc := r.approve(authorizeForm(clientID, testRedirect), "ubk_wrong")
		if resp.StatusCode != http.StatusUnauthorized || loc != nil {
			t.Fatalf("HTTP %d, redirect=%v", resp.StatusCode, loc)
		}
	})
	t.Run("an access token is not an agent key", func(t *testing.T) {
		resp, _ := r.approve(authorizeForm(clientID, testRedirect), "uba_something")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
	})
	t.Run("disabled agent", func(t *testing.T) {
		key := testdb.AddAgent(t, r.st, "muted")
		if err := r.st.SetAgentDisabled(context.Background(), testdb.Ref("muted"), true, r.clock.Now()); err != nil {
			t.Fatal(err)
		}
		resp, _ := r.approve(authorizeForm(clientID, testRedirect), key)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
	})
	t.Run("deny redirects with access_denied", func(t *testing.T) {
		form := authorizeForm(clientID, testRedirect)
		form.Set("action", "deny")
		resp, err := r.client.PostForm(r.srv.URL+"/oauth/authorize", form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || loc.Query().Get("error") != "access_denied" || loc.Query().Get("code") != "" {
			t.Fatalf("HTTP %d Location=%s", resp.StatusCode, resp.Header.Get("Location"))
		}
	})
	t.Run("unregistered redirect_uri is never redirected to", func(t *testing.T) {
		resp, loc := r.approve(authorizeForm(clientID, "https://attacker.example.test/cb"), r.key)
		if resp.StatusCode != http.StatusBadRequest || loc != nil || resp.Header.Get("Location") != "" {
			t.Fatalf("HTTP %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
		}
	})
	t.Run("unknown client", func(t *testing.T) {
		resp, _ := r.approve(authorizeForm("ubclient_unknown", testRedirect), r.key)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
	})
	t.Run("PKCE is mandatory", func(t *testing.T) {
		for _, mutate := range []func(url.Values){
			func(f url.Values) { f.Del("code_challenge") },
			func(f url.Values) { f.Set("code_challenge_method", "plain") },
		} {
			form := authorizeForm(clientID, testRedirect)
			mutate(form)
			_, loc := r.approve(form, r.key)
			if loc == nil || loc.Query().Get("error") != "invalid_request" || loc.Query().Get("code") != "" {
				t.Fatalf("redirect = %v, want invalid_request", loc)
			}
		}
	})
	t.Run("a token for another resource is refused", func(t *testing.T) {
		form := authorizeForm(clientID, testRedirect)
		form.Set("resource", "https://other.example.test/mcp")
		_, loc := r.approve(form, r.key)
		if loc == nil || loc.Query().Get("error") != "invalid_target" {
			t.Fatalf("redirect = %v, want invalid_target", loc)
		}
	})
}

func TestWrongKeyLockout(t *testing.T) {
	r := newOAuthRig(t)
	clientID := r.register(testRedirect)
	form := authorizeForm(clientID, testRedirect)

	for range keyFailuresPerMi {
		if resp, _ := r.approve(form, "ubk_wrong"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
	}
	// Even the right key is refused while the limiter is tripped.
	if resp, loc := r.approve(form, r.key); resp.StatusCode != http.StatusTooManyRequests || loc != nil {
		t.Fatalf("HTTP %d, want 429 during lockout", resp.StatusCode)
	}
	r.clock.Advance(time.Minute)
	if _, loc := r.approve(form, r.key); loc == nil || loc.Query().Get("code") == "" {
		t.Fatal("the right key should work again after the window")
	}
}

func TestRefreshRotation(t *testing.T) {
	r := newOAuthRig(t)
	clientID, code := r.code()
	_, first := r.token(codeGrant(clientID, code, testVerifier))

	refresh := func(token, client string) (int, tokenResponse) {
		return r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}})
	}

	status, second := refresh(first.RefreshToken, clientID)
	if status != 200 || second.AccessToken == first.AccessToken || second.RefreshToken == first.RefreshToken {
		t.Fatalf("refresh: HTTP %d %+v", status, second)
	}
	if info, err := r.verify(second.AccessToken); err != nil || info.UserID != "default/claude" {
		t.Fatalf("refreshed access token: %+v, %v", info, err)
	}

	// Inside the grace period the old refresh token still works, for a
	// client that never saw the first response.
	r.clock.Advance(30 * time.Second)
	if status, _ := refresh(first.RefreshToken, clientID); status != 200 {
		t.Fatalf("retry inside the grace period: HTTP %d", status)
	}
	// After it, the old token is dead and the new one lives on.
	r.clock.Advance(31 * time.Second)
	if status, tok := refresh(first.RefreshToken, clientID); status != 400 || tok.Error != "invalid_grant" {
		t.Fatalf("old refresh token after the grace period: HTTP %d %+v", status, tok)
	}
	if status, _ := refresh(second.RefreshToken, clientID); status != 200 {
		t.Fatalf("current refresh token: HTTP %d", status)
	}

	// A refresh token is bound to the client it was issued to.
	other := r.register("https://other.example.test/cb")
	_, third := refresh(second.RefreshToken, clientID)
	if status, _ := refresh(third.RefreshToken, other); status != 400 {
		t.Fatalf("refresh with another client's id: HTTP %d", status)
	}
}

func TestKeyRotationAndDisableRevokeTokens(t *testing.T) {
	r := newOAuthRig(t)
	ctx := context.Background()
	clientID, code := r.code()
	_, tok := r.token(codeGrant(clientID, code, testVerifier))

	if err := r.st.SetAgentDisabled(ctx, testdb.Ref("claude"), true, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(tok.AccessToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("disabled agent's access token: %v", err)
	}
	if _, err := r.verify(r.key); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("disabled agent's key: %v", err)
	}
	if status, _ := r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {tok.RefreshToken}}); status != 400 {
		t.Fatalf("disabled agent's refresh: HTTP %d", status)
	}
	if err := r.st.SetAgentDisabled(ctx, testdb.Ref("claude"), false, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(tok.AccessToken); err != nil {
		t.Fatalf("re-enabled agent's access token: %v", err)
	}

	newKey, _ := NewAgentKey()
	if err := r.st.SetAgentKey(ctx, testdb.Ref("claude"), HashToken(newKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(tok.AccessToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("access token after key rotation: %v", err)
	}
	if _, err := r.verify(r.key); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("old key after rotation: %v", err)
	}
	if info, err := r.verify(newKey); err != nil || info.UserID != "default/claude" {
		t.Fatalf("new key: %+v, %v", info, err)
	}
}

func TestVerifierRejectsUnknownTokens(t *testing.T) {
	r := newOAuthRig(t)
	for _, token := range []string{"", "ubk_", "ubk_nope", "uba_nope", "ubr_nope", "Bearer x", strings.TrimPrefix(r.key, PrefixAgentKey)} {
		if _, err := r.verify(token); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("token %q: err = %v, want ErrInvalidToken", token, err)
		}
	}
	// A refresh token cannot be used as an access token.
	clientID, code := r.code()
	_, tok := r.token(codeGrant(clientID, code, testVerifier))
	if _, err := r.verify(tok.RefreshToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("refresh token accepted as a bearer token: %v", err)
	}
}

func TestRegistrationValidation(t *testing.T) {
	r := newOAuthRig(t)
	post := func(body string) int {
		resp, err := r.client.Post(r.srv.URL+"/oauth/register", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	bad := []string{
		`not json`,
		`{"redirect_uris":[]}`,
		`{"redirect_uris":["http://client.example.test/cb"]}`,
		`{"redirect_uris":["javascript:alert(1)"]}`,
		`{"redirect_uris":["https://client.example.test/cb#frag"]}`,
		`{"redirect_uris":["https://user:pw@client.example.test/cb"]}`,
		`{"redirect_uris":["/relative"]}`,
	}
	for _, body := range bad {
		if status := post(body); status != http.StatusBadRequest {
			t.Errorf("register %s: HTTP %d, want 400", body, status)
		}
	}
	for _, body := range []string{
		`{"redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`,
		`{"redirect_uris":["http://localhost:1234/callback","http://127.0.0.1/callback"]}`,
	} {
		if status := post(body); status != http.StatusCreated {
			t.Errorf("register %s: HTTP %d, want 201", body, status)
		}
	}
}

func TestRegistrationRateLimit(t *testing.T) {
	r := newOAuthRig(t)
	for range registerPerHour {
		r.register(testRedirect)
	}
	resp, err := r.client.Post(r.srv.URL+"/oauth/register", "application/json",
		strings.NewReader(`{"redirect_uris":["`+testRedirect+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("HTTP %d, want 429 once the hourly registration budget is spent", resp.StatusCode)
	}
	r.clock.Advance(time.Hour)
	r.register(testRedirect)
}

func TestPruneRemovesExpiredRows(t *testing.T) {
	r := newOAuthRig(t)
	ctx := context.Background()
	r.register("https://abandoned.example.test/cb") // never authorized
	clientID, code := r.code()
	_, tok := r.token(codeGrant(clientID, code, testVerifier))

	r.clock.Advance(25 * time.Hour)
	if err := r.st.PruneOAuth(ctx, r.clock.Now(), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.st.CountOAuthClients(ctx); n != 1 {
		t.Fatalf("%d client(s) left, want only the one that holds tokens", n)
	}
	// The live refresh token survived the prune.
	if status, _ := r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {tok.RefreshToken}}); status != 200 {
		t.Fatalf("refresh after prune: HTTP %d", status)
	}
}

func TestRedirectAllowed(t *testing.T) {
	registered := []string{"https://claude.ai/api/mcp/auth_callback", "http://localhost/callback", "http://127.0.0.1:9000/cb"}
	cases := map[string]bool{
		"https://claude.ai/api/mcp/auth_callback":         true,
		"https://claude.ai/api/mcp/auth_callback?x=1":     false,
		"https://claude.ai.evil.example/api/mcp/callback": false,
		"https://claude.ai:8443/api/mcp/auth_callback":    false, // only loopback ignores the port
		"http://localhost:51234/callback":                 true,  // ephemeral port on loopback
		"http://localhost:51234/other":                    false,
		"http://127.0.0.1:1/cb":                           true,
		"http://127.0.0.1:1/cb?x=1":                       false,
		"http://[::1]:1/cb":                               false, // a different loopback host than registered
		"http://localhost.evil.example:51234/callback":    false,
		"http://user@localhost:51234/callback":            false,
		"https://localhost:51234/callback":                false,
	}
	for requested, want := range cases {
		if got := redirectAllowed(registered, requested); got != want {
			t.Errorf("redirectAllowed(%q) = %v, want %v", requested, got, want)
		}
	}
}

func TestPKCE(t *testing.T) {
	// The example from RFC 7636 appendix B.
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !pkceMatches(verifier, challenge) {
		t.Fatal("the RFC 7636 example does not verify")
	}
	if pkceMatches(verifier+"x", challenge) || pkceMatches("short", challenge) || pkceMatches("", "") {
		t.Fatal("a wrong, short or empty verifier must not verify")
	}
}

func TestTokensAreHashedAtRest(t *testing.T) {
	key, err := NewAgentKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, PrefixAgentKey) || len(key) < 40 {
		t.Fatalf("unexpected key shape (%d chars)", len(key))
	}
	other, _ := NewAgentKey()
	if key == other {
		t.Fatal("two keys are identical")
	}
	if h := HashToken(key); len(h) != sha256.Size || strings.Contains(string(h), key) {
		t.Fatal("HashToken should return a SHA-256 digest")
	}
}
