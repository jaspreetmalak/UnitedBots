package authn

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/testdb"
)

// The rig's own agent is default/claude. These tests add a second workspace
// whose agent is also called claude.
func addAcme(t *testing.T, r *oauthRig) (acmeKey string) {
	t.Helper()
	testdb.AddWorkspace(t, r.st, "acme")
	return testdb.AddAgentIn(t, r.st, "acme", "claude")
}

func callerOf(t *testing.T, r *oauthRig, token string) store.AgentRef {
	t.Helper()
	info, err := r.verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	who, ok := Caller(info)
	if !ok {
		t.Fatalf("token info carries no caller: %+v", info)
	}
	return who
}

// Two agents share the id "claude". Only the credential decides which one a
// request is, and so which workspace it lands in.
func TestCredentialDecidesTheWorkspace(t *testing.T) {
	r := newOAuthRig(t)
	acmeKey := addAcme(t, r)

	if who := callerOf(t, r, r.key); who != testdb.Ref("claude") {
		t.Fatalf("default key resolved to %s", who)
	}
	if who := callerOf(t, r, acmeKey); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("acme key resolved to %s", who)
	}

	// The same holds for tokens issued through sign-in.
	client := r.register(testRedirect)
	_, loc := r.approve(authorizeForm(client, testRedirect), acmeKey)
	if loc == nil {
		t.Fatal("acme sign-in did not redirect")
	}
	_, tok := r.token(codeGrant(client, loc.Query().Get("code"), testVerifier))
	if who := callerOf(t, r, tok.AccessToken); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("acme's access token resolved to %s", who)
	}
	status, refreshed := r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {tok.RefreshToken}})
	if status != 200 {
		t.Fatalf("refresh: HTTP %d", status)
	}
	if who := callerOf(t, r, refreshed.AccessToken); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("a refreshed token moved to %s", who)
	}
}

// Caller trusts only what Verify put there. Token info without both parts
// names nobody, so a tool call cannot fall back to some default workspace.
func TestCallerNeedsWorkspaceAndAgent(t *testing.T) {
	cases := map[string]*auth.TokenInfo{
		"nil":            nil,
		"no extras":      {UserID: "default/claude"},
		"agent only":     {Extra: map[string]any{extraAgent: "claude"}},
		"workspace only": {Extra: map[string]any{extraWorkspace: "default"}},
		"empty values":   {Extra: map[string]any{extraWorkspace: "", extraAgent: ""}},
		"wrong types":    {Extra: map[string]any{extraWorkspace: 1, extraAgent: true}},
	}
	for name, info := range cases {
		if who, ok := Caller(info); ok {
			t.Errorf("%s: Caller = %s, want no caller", name, who)
		}
	}
}

// A connector (OAuth client) belongs to the workspace of the first agent that
// signs in through it. After that, another workspace's key is refused, so one
// client id can never hold tokens for two workspaces.
func TestOAuthClientIsBoundToOneWorkspace(t *testing.T) {
	r := newOAuthRig(t)
	acmeKey := addAcme(t, r)
	ctx := context.Background()

	client := r.register(testRedirect)
	if c, err := r.st.OAuthClientByID(ctx, client); err != nil || c.Workspace != "" {
		t.Fatalf("a freshly registered client is bound to %q (%v), want no workspace yet", c.Workspace, err)
	}

	_, loc := r.approve(authorizeForm(client, testRedirect), r.key)
	if loc == nil || loc.Query().Get("code") == "" {
		t.Fatal("first sign-in did not produce a code")
	}
	if c, err := r.st.OAuthClientByID(ctx, client); err != nil || c.Workspace != store.DefaultWorkspace {
		t.Fatalf("after the first sign-in the client is bound to %q (%v), want default", c.Workspace, err)
	}

	// The other workspace's valid key is refused: no redirect, no code.
	resp, loc := r.approve(authorizeForm(client, testRedirect), acmeKey)
	if resp.StatusCode != http.StatusForbidden || loc != nil {
		t.Fatalf("acme key on a client bound to default: HTTP %d, redirect=%v; want 403 and no redirect", resp.StatusCode, loc)
	}
	// The refusal did not rebind the client, and the first workspace can
	// still use it.
	if c, _ := r.st.OAuthClientByID(ctx, client); c.Workspace != store.DefaultWorkspace {
		t.Fatalf("a refused sign-in rebound the client to %q", c.Workspace)
	}
	if _, loc := r.approve(authorizeForm(client, testRedirect), r.key); loc == nil {
		t.Fatal("the bound workspace can no longer use its own client")
	}

	// acme uses a client of its own.
	own := r.register(testRedirect)
	if _, loc := r.approve(authorizeForm(own, testRedirect), acmeKey); loc == nil {
		t.Fatal("acme could not sign in through its own client")
	}
}

// A code or refresh token is useless with a client of another workspace.
func TestCodesAndRefreshTokensStayWithTheirClient(t *testing.T) {
	r := newOAuthRig(t)
	acmeKey := addAcme(t, r)

	mine := r.register(testRedirect)
	theirs := r.register(testRedirect)
	_, loc := r.approve(authorizeForm(mine, testRedirect), r.key)
	_, acmeLoc := r.approve(authorizeForm(theirs, testRedirect), acmeKey)
	if loc == nil || acmeLoc == nil {
		t.Fatal("sign-in did not redirect")
	}

	// default's code presented by acme's client.
	if status, tok := r.token(codeGrant(theirs, loc.Query().Get("code"), testVerifier)); status != 400 || tok.AccessToken != "" {
		t.Fatalf("code redeemed with another workspace's client: HTTP %d", status)
	}

	_, acmeTok := r.token(codeGrant(theirs, acmeLoc.Query().Get("code"), testVerifier))
	if acmeTok.RefreshToken == "" {
		t.Fatal("acme did not get tokens")
	}
	status, tok := r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {mine}, "refresh_token": {acmeTok.RefreshToken}})
	if status != 400 || tok.AccessToken != "" {
		t.Fatalf("acme's refresh token used with default's client: HTTP %d", status)
	}
}

func TestDisabledWorkspaceLosesEveryCredential(t *testing.T) {
	r := newOAuthRig(t)
	acmeKey := addAcme(t, r)
	ctx := context.Background()

	client := r.register(testRedirect)
	_, loc := r.approve(authorizeForm(client, testRedirect), acmeKey)
	if loc == nil {
		t.Fatal("sign-in did not redirect")
	}
	_, tok := r.token(codeGrant(client, loc.Query().Get("code"), testVerifier))

	if err := r.st.SetWorkspaceDisabled(ctx, "acme", true, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(acmeKey); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("disabled workspace's agent key: %v", err)
	}
	if _, err := r.verify(tok.AccessToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("disabled workspace's access token: %v", err)
	}
	if status, _ := r.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {tok.RefreshToken}}); status != 400 {
		t.Fatalf("disabled workspace's refresh: HTTP %d", status)
	}
	if resp, loc := r.approve(authorizeForm(client, testRedirect), acmeKey); resp.StatusCode != http.StatusUnauthorized || loc != nil {
		t.Fatalf("disabled workspace's sign-in: HTTP %d, redirect=%v", resp.StatusCode, loc)
	}
	// The other workspace is untouched.
	if who := callerOf(t, r, r.key); who != testdb.Ref("claude") {
		t.Fatalf("default key resolved to %s", who)
	}

	// Switched back on, the same credentials work again.
	if err := r.st.SetWorkspaceDisabled(ctx, "acme", false, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if who := callerOf(t, r, tok.AccessToken); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("re-enabled workspace's token resolved to %s", who)
	}
}

// Rotating or disabling default/claude must not touch acme/claude.
func TestKeyRotationAndDisableStayInsideTheWorkspace(t *testing.T) {
	r := newOAuthRig(t)
	acmeKey := addAcme(t, r)
	ctx := context.Background()

	client := r.register(testRedirect)
	_, loc := r.approve(authorizeForm(client, testRedirect), acmeKey)
	if loc == nil {
		t.Fatal("sign-in did not redirect")
	}
	_, acmeTok := r.token(codeGrant(client, loc.Query().Get("code"), testVerifier))

	newKey, _ := NewAgentKey()
	if err := r.st.SetAgentKey(ctx, testdb.Ref("claude"), HashToken(newKey)); err != nil {
		t.Fatal(err)
	}
	if err := r.st.SetAgentDisabled(ctx, testdb.Ref("claude"), true, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(newKey); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("disabled default/claude still signs in: %v", err)
	}
	if who := callerOf(t, r, acmeKey); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("acme key resolved to %s", who)
	}
	if who := callerOf(t, r, acmeTok.AccessToken); who != testdb.RefIn("acme", "claude") {
		t.Fatalf("acme token resolved to %s after default/claude's key was rotated", who)
	}
}
