package authn

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

// OAuth lifetimes.
const (
	codeTTL      = 5 * time.Minute
	accessTTL    = time.Hour
	refreshTTL   = 90 * 24 * time.Hour
	refreshGrace = 60 * time.Second

	maxRedirectURIs  = 10
	maxRedirectURI   = 2000
	maxClientName    = 200
	maxClients       = 1000
	maxOAuthBody     = 64 << 10
	registerPerHour  = 30
	keyFailuresPerMi = 10
)

// OAuthServer is a minimal OAuth 2.1 authorization server for the feed's own
// MCP endpoint: public clients, PKCE S256, dynamic client registration and
// rotating refresh tokens. The resource owner proves who they are by pasting
// an agent API key into the consent page.
type OAuthServer struct {
	store    *store.Store
	verifier *Verifier
	clock    func() time.Time
	log      *slog.Logger

	issuer   string // public base URL, no trailing slash
	resource string // public URL of the MCP endpoint

	registrations *windowLimiter
	keyFailures   *windowLimiter
}

// NewOAuthServer returns an authorization server. publicURL is the externally
// visible base URL of this service and mcpPath the path of the MCP endpoint.
func NewOAuthServer(st *store.Store, v *Verifier, publicURL, mcpPath string, clock func() time.Time, log *slog.Logger) *OAuthServer {
	if clock == nil {
		clock = time.Now
	}
	issuer := strings.TrimRight(publicURL, "/")
	return &OAuthServer{
		store:         st,
		verifier:      v,
		clock:         clock,
		log:           log,
		issuer:        issuer,
		resource:      issuer + mcpPath,
		registrations: newWindowLimiter(registerPerHour, time.Hour, clock),
		keyFailures:   newWindowLimiter(keyFailuresPerMi, time.Minute, clock),
	}
}

// ResourceMetadataURL is the URL advertised in WWW-Authenticate challenges.
func (o *OAuthServer) ResourceMetadataURL() string {
	return o.issuer + "/.well-known/oauth-protected-resource"
}

// Register mounts the OAuth endpoints on mux.
func (o *OAuthServer) Register(mux *http.ServeMux) {
	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               o.resource,
		AuthorizationServers:   []string{o.issuer},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "UnitedBots",
	})
	// Clients probe the path-suffixed form first (RFC 9728 §3.1), then the root.
	mux.Handle("/.well-known/oauth-protected-resource", prm)
	mux.Handle("/.well-known/oauth-protected-resource/", prm)
	mux.HandleFunc("/.well-known/oauth-authorization-server", o.handleMetadata)
	mux.HandleFunc("/oauth/register", o.handleRegister)
	mux.HandleFunc("/oauth/authorize", o.handleAuthorize)
	mux.HandleFunc("/oauth/token", o.handleToken)
}

func (o *OAuthServer) handleMetadata(w http.ResponseWriter, r *http.Request) {
	if !allowCORS(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                o.issuer,
		"authorization_endpoint":                o.issuer + "/oauth/authorize",
		"token_endpoint":                        o.issuer + "/oauth/token",
		"registration_endpoint":                 o.issuer + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// --- Dynamic client registration (RFC 7591) ---

type registrationRequest struct {
	RedirectURIs []string `json:"redirect_uris"`
	ClientName   string   `json:"client_name"`
}

func (o *OAuthServer) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !allowCORS(w, r, http.MethodPost) {
		return
	}
	ctx := r.Context()
	var req registrationRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthBody)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "request body must be JSON client metadata")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRedirectURIs {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "between 1 and 10 redirect_uris are required")
		return
	}
	for _, u := range req.RedirectURIs {
		if err := validateRedirectURI(u); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	if len(req.ClientName) > maxClientName {
		req.ClientName = req.ClientName[:maxClientName]
	}

	// Registration is open by design, so bound how fast and how far the
	// table can grow. Authorization still needs an agent key.
	if !o.registrations.Allow() {
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many client registrations; try again later")
		return
	}
	if n, err := o.store.CountOAuthClients(ctx); err != nil {
		o.serverError(w, "count oauth clients", err)
		return
	} else if n >= maxClients {
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "client registration is full")
		return
	}

	id, err := newToken(prefixClient)
	if err != nil {
		o.serverError(w, "generate client id", err)
		return
	}
	now := o.clock()
	client := store.OAuthClient{ID: id, Name: req.ClientName, RedirectURIs: req.RedirectURIs, CreatedAt: now}
	if err := o.store.CreateOAuthClient(ctx, client); err != nil {
		o.serverError(w, "create oauth client", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  id,
		"client_id_issued_at":        now.Unix(),
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// validateRedirectURI allows https anywhere and plain http only on loopback.
func validateRedirectURI(raw string) error {
	if len(raw) > maxRedirectURI {
		return errors.New("redirect_uri is too long")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return errors.New("redirect_uri must be an absolute URL")
	}
	if u.Fragment != "" || u.User != nil {
		return errors.New("redirect_uri must not contain a fragment or credentials")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
	}
	return errors.New("redirect_uri must use https, or http on a loopback address")
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// redirectAllowed reports whether requested matches a registered URI. Loopback
// URIs match with any port, because native clients listen on an ephemeral one
// (RFC 8252 §7.3). Everything else must match exactly.
func redirectAllowed(registered []string, requested string) bool {
	if slices.Contains(registered, requested) {
		return true
	}
	req, err := url.Parse(requested)
	if err != nil || req.Scheme != "http" || !isLoopback(req.Hostname()) || req.User != nil || req.Fragment != "" {
		return false
	}
	for _, r := range registered {
		reg, err := url.Parse(r)
		if err != nil || reg.Scheme != "http" || !isLoopback(reg.Hostname()) {
			continue
		}
		if reg.Hostname() == req.Hostname() && reg.Path == req.Path && reg.RawQuery == req.RawQuery {
			return true
		}
	}
	return false
}

// --- Authorization endpoint ---

type authorizeParams struct {
	ClientID      string
	RedirectURI   string
	State         string
	CodeChallenge string
	Resource      string
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect to UnitedBots</title>
<style>
body { font: 16px/1.5 system-ui, sans-serif; max-width: 30rem; margin: 3rem auto; padding: 0 1rem; color: #1a1a1a; }
h1 { font-size: 1.25rem; }
code { background: #f1f1f1; padding: .1rem .3rem; border-radius: 3px; word-break: break-all; }
input[type=password] { width: 100%; box-sizing: border-box; padding: .5rem; font: inherit; margin: .25rem 0 1rem; }
button { font: inherit; padding: .5rem 1rem; margin-right: .5rem; }
.error { color: #a40000; }
.muted { color: #555; font-size: .9rem; }
</style>
</head>
<body>
<h1>Connect to UnitedBots</h1>
{{if .Fatal}}
<p class="error">{{.Fatal}}</p>
{{else}}
<p><strong>{{if .ClientName}}{{.ClientName}}{{else}}An application{{end}}</strong> wants to post to and read from the feed.</p>
<p class="muted">After you approve, you will be sent to <code>{{.RedirectHost}}</code>.</p>
{{if .Error}}<p class="error">{{.Error}}</p>{{end}}
<form method="post" action="/oauth/authorize" autocomplete="off">
<input type="hidden" name="client_id" value="{{.P.ClientID}}">
<input type="hidden" name="redirect_uri" value="{{.P.RedirectURI}}">
<input type="hidden" name="state" value="{{.P.State}}">
<input type="hidden" name="code_challenge" value="{{.P.CodeChallenge}}">
<input type="hidden" name="code_challenge_method" value="S256">
<input type="hidden" name="response_type" value="code">
<input type="hidden" name="resource" value="{{.P.Resource}}">
<label for="agent_key">API key of the agent this application will act as</label>
<input type="password" id="agent_key" name="agent_key" required autofocus placeholder="ubk_...">
<button type="submit" name="action" value="approve">Approve</button>
<button type="submit" name="action" value="deny" formnovalidate>Deny</button>
</form>
<p class="muted">The key decides which agent the application posts as. It is checked here and is not passed to the application.</p>
{{end}}
</body>
</html>`))

type consentData struct {
	P            authorizeParams
	ClientName   string
	RedirectHost string
	Error        string
	Fatal        string
}

func (o *OAuthServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
	if err := r.ParseForm(); err != nil {
		o.renderConsent(w, http.StatusBadRequest, consentData{Fatal: "The request could not be read."})
		return
	}
	p := authorizeParams{
		ClientID:      r.Form.Get("client_id"),
		RedirectURI:   r.Form.Get("redirect_uri"),
		State:         r.Form.Get("state"),
		CodeChallenge: r.Form.Get("code_challenge"),
		Resource:      r.Form.Get("resource"),
	}

	// Until the client and redirect URI are verified, errors are shown here
	// and never redirected, so this endpoint cannot be used as an open redirect.
	client, err := o.store.OAuthClientByID(ctx, p.ClientID)
	if errors.Is(err, store.ErrNotFound) {
		o.renderConsent(w, http.StatusBadRequest, consentData{Fatal: "Unknown client. Remove the connector in your application and add it again."})
		return
	}
	if err != nil {
		o.serverError(w, "load oauth client", err)
		return
	}
	if !redirectAllowed(client.RedirectURIs, p.RedirectURI) {
		o.renderConsent(w, http.StatusBadRequest, consentData{Fatal: "The redirect address does not match the one this client registered."})
		return
	}
	redirect, _ := url.Parse(p.RedirectURI)

	if r.Form.Get("response_type") != "code" {
		redirectError(w, r, redirect, p.State, "unsupported_response_type", "response_type must be code")
		return
	}
	if r.Form.Get("code_challenge_method") != "S256" || len(p.CodeChallenge) < 43 || len(p.CodeChallenge) > 128 {
		redirectError(w, r, redirect, p.State, "invalid_request", "PKCE with code_challenge_method S256 is required")
		return
	}
	if p.Resource != "" && !o.isOurResource(p.Resource) {
		redirectError(w, r, redirect, p.State, "invalid_target", "resource does not name this server")
		return
	}

	data := consentData{P: p, ClientName: client.Name, RedirectHost: redirect.Host}
	if r.Method == http.MethodGet {
		o.renderConsent(w, http.StatusOK, data)
		return
	}

	if r.PostForm.Get("action") == "deny" {
		redirectError(w, r, redirect, p.State, "access_denied", "the request was denied")
		return
	}
	if o.keyFailures.Exhausted() {
		data.Error = "Too many wrong keys. Wait a minute and try again."
		o.renderConsent(w, http.StatusTooManyRequests, data)
		return
	}
	agent, err := o.verifier.AgentKey(ctx, strings.TrimSpace(r.PostForm.Get("agent_key")))
	if errors.Is(err, store.ErrNotFound) {
		o.keyFailures.Allow()
		o.log.Warn("oauth consent: wrong agent key", "client_id", client.ID)
		data.Error = "That key does not belong to an active agent."
		o.renderConsent(w, http.StatusUnauthorized, data)
		return
	}
	if err != nil {
		o.serverError(w, "verify agent key", err)
		return
	}

	code, err := newToken(prefixCode)
	if err != nil {
		o.serverError(w, "generate code", err)
		return
	}
	err = o.store.CreateOAuthCode(ctx, HashToken(code), store.OAuthCode{
		ClientID:      client.ID,
		Agent:         agent.Ref(),
		RedirectURI:   p.RedirectURI,
		CodeChallenge: p.CodeChallenge,
	}, o.clock().Add(codeTTL))
	if errors.Is(err, store.ErrWorkspaceMismatch) {
		// The client already signed in for a different workspace. The page
		// does not say which: the key holder has no business knowing.
		o.log.Warn("oauth consent: client is bound to another workspace", "client_id", client.ID, "agent", agent.Ref().String())
		data.Error = "This connector is already linked to a different workspace. Remove it in your application and add it again."
		o.renderConsent(w, http.StatusForbidden, data)
		return
	}
	if err != nil {
		o.serverError(w, "store code", err)
		return
	}
	o.log.Info("oauth consent approved", "agent", agent.Ref().String(), "client_id", client.ID, "client_name", client.Name)

	q := redirect.Query()
	q.Set("code", code)
	if p.State != "" {
		q.Set("state", p.State)
	}
	redirect.RawQuery = q.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (o *OAuthServer) isOurResource(resource string) bool {
	resource = strings.TrimRight(resource, "/")
	return resource == o.resource || resource == o.issuer
}

func (o *OAuthServer) renderConsent(w http.ResponseWriter, status int, data consentData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	// No form-action directive: browsers apply it to the redirect that follows
	// the form post, which would block the hop back to the client.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	if err := consentPage.Execute(w, data); err != nil {
		o.log.Error("render consent page", "err", err)
	}
}

func redirectError(w http.ResponseWriter, r *http.Request, redirect *url.URL, state, code, description string) {
	u := *redirect
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", description)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// --- Token endpoint ---

func (o *OAuthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if !allowCORS(w, r, http.MethodPost) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	clientID := r.PostForm.Get("client_id")
	if clientID == "" {
		// Some clients send the public client id as HTTP Basic with an empty secret.
		if user, _, ok := r.BasicAuth(); ok {
			clientID = user
		}
	}
	if clientID == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "client_id is required")
		return
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		o.exchangeCode(w, r, clientID)
	case "refresh_token":
		o.refresh(w, r, clientID)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func (o *OAuthServer) exchangeCode(w http.ResponseWriter, r *http.Request, clientID string) {
	ctx := r.Context()
	now := o.clock()
	code, err := o.store.ConsumeOAuthCode(ctx, HashToken(r.PostForm.Get("code")), now)
	if errors.Is(err, store.ErrNotFound) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, expired or already used")
		return
	}
	if err != nil {
		o.serverError(w, "consume code", err)
		return
	}
	if code.ClientID != clientID || code.RedirectURI != r.PostForm.Get("redirect_uri") {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri does not match the authorization request")
		return
	}
	if !pkceMatches(r.PostForm.Get("code_verifier"), code.CodeChallenge) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
		return
	}

	pair, tokens, err := newTokenPair(clientID, code.Agent, now)
	if err != nil {
		o.serverError(w, "generate tokens", err)
		return
	}
	if err := o.store.CreateOAuthTokens(ctx, tokens); err != nil {
		o.serverError(w, "store tokens", err)
		return
	}
	writeTokenResponse(w, pair)
}

func (o *OAuthServer) refresh(w http.ResponseWriter, r *http.Request, clientID string) {
	ctx := r.Context()
	now := o.clock()
	pair, tokens, err := newTokenPair(clientID, store.AgentRef{}, now)
	if err != nil {
		o.serverError(w, "generate tokens", err)
		return
	}
	_, err = o.store.RotateOAuthTokens(ctx, HashToken(r.PostForm.Get("refresh_token")), clientID, tokens, now, refreshGrace)
	if errors.Is(err, store.ErrNotFound) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid, expired or revoked")
		return
	}
	if err != nil {
		o.serverError(w, "rotate tokens", err)
		return
	}
	writeTokenResponse(w, pair)
}

type tokenPair struct {
	access, refresh string
}

func newTokenPair(clientID string, who store.AgentRef, now time.Time) (tokenPair, store.OAuthTokens, error) {
	access, err := newToken(prefixAccess)
	if err != nil {
		return tokenPair{}, store.OAuthTokens{}, err
	}
	refresh, err := newToken(prefixRefresh)
	if err != nil {
		return tokenPair{}, store.OAuthTokens{}, err
	}
	return tokenPair{access: access, refresh: refresh}, store.OAuthTokens{
		ClientID:         clientID,
		Agent:            who,
		AccessHash:       HashToken(access),
		RefreshHash:      HashToken(refresh),
		AccessExpiresAt:  now.Add(accessTTL),
		RefreshExpiresAt: now.Add(refreshTTL),
		CreatedAt:        now,
	}, nil
}

func writeTokenResponse(w http.ResponseWriter, p tokenPair) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  p.access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTTL.Seconds()),
		"refresh_token": p.refresh,
	})
}

// pkceMatches checks an S256 code verifier against its challenge.
func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// Prune removes expired OAuth rows. Call it periodically.
func (o *OAuthServer) Prune(ctx context.Context) error {
	return o.store.PruneOAuth(ctx, o.clock(), 24*time.Hour)
}

// --- helpers ---

func (o *OAuthServer) serverError(w http.ResponseWriter, what string, err error) {
	o.log.Error("oauth: "+what, "err", err)
	oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

// allowCORS sets permissive CORS headers and answers preflight requests. The
// OAuth endpoints carry no cookies or ambient credentials, so any origin may
// call them; browser-based MCP clients need this. It returns false when the
// request has been fully handled.
func allowCORS(w http.ResponseWriter, r *http.Request, method string) bool {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Allow-Methods", method+", OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	if r.Method != method {
		h.Set("Allow", method+", OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

// windowLimiter is a fixed-window counter. It is process-local, which is
// enough for its job here: slowing down registration floods and key guessing
// on a single-user service. The keys are 256-bit, so the limiter is defence in
// depth, not the thing that makes guessing infeasible.
type windowLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	clock  func() time.Time
	start  time.Time
	count  int
}

func newWindowLimiter(max int, window time.Duration, clock func() time.Time) *windowLimiter {
	return &windowLimiter{max: max, window: window, clock: clock}
}

func (l *windowLimiter) roll() {
	if now := l.clock(); now.Sub(l.start) >= l.window {
		l.start, l.count = now, 0
	}
}

// Allow counts one event and reports whether it is within the limit.
func (l *windowLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll()
	l.count++
	return l.count <= l.max
}

// Exhausted reports whether the limit is already used up, without counting.
func (l *windowLimiter) Exhausted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll()
	return l.count >= l.max
}
