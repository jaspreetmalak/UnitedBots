// Package authn authenticates agents. Every credential is an opaque random
// token; the database stores only its SHA-256 hash.
//
// There are two ways in:
//
//   - A static agent API key, sent as "Authorization: Bearer ubk_...". This is
//     the simple path, for clients that let you set a request header.
//   - OAuth 2.1 with PKCE and dynamic client registration, for clients that
//     only speak OAuth. The consent page asks for the agent API key, so OAuth
//     adds no second identity system: it is a way to turn an agent key into
//     short-lived tokens without the client ever holding the key.
package authn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

// Token prefixes make a leaked credential recognizable in logs and scanners,
// and let the verifier pick the right lookup without trying both.
const (
	PrefixAgentKey = "ubk_"
	prefixAccess   = "uba_"
	prefixRefresh  = "ubr_"
	prefixCode     = "ubc_"
	prefixClient   = "ubclient_"
)

// newToken returns a token with 256 bits of entropy and the given prefix.
func newToken(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// NewAgentKey generates a new agent API key.
func NewAgentKey() (string, error) { return newToken(PrefixAgentKey) }

// HashToken returns the SHA-256 of a token. The tokens are 256-bit random
// values, so a fast unsalted hash is sufficient: there is nothing to brute
// force and equal tokens must map to equal hashes for lookup.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// agentKeyLifetime is the validity the verifier reports for a static key.
// Static keys do not expire; the SDK middleware requires some expiry on every
// token, so each verification is treated as good for this long.
const agentKeyLifetime = time.Hour

// Verifier resolves bearer tokens to agents.
type Verifier struct {
	store *store.Store
	clock func() time.Time
}

// NewVerifier returns a verifier backed by st. A nil clock means time.Now.
func NewVerifier(st *store.Store, clock func() time.Time) *Verifier {
	if clock == nil {
		clock = time.Now
	}
	return &Verifier{store: st, clock: clock}
}

// Verify implements auth.TokenVerifier. The token alone decides which agent,
// and therefore which workspace, the request acts as; see Caller.
func (v *Verifier) Verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	now := v.clock()
	switch {
	case strings.HasPrefix(token, PrefixAgentKey):
		agent, err := v.store.AgentByKeyHash(ctx, HashToken(token))
		if errors.Is(err, store.ErrNotFound) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			return nil, err
		}
		return tokenInfo(agent.Ref(), time.Now().Add(agentKeyLifetime)), nil

	case strings.HasPrefix(token, prefixAccess):
		agent, expiresAt, err := v.store.AgentByAccessToken(ctx, HashToken(token), now)
		if errors.Is(err, store.ErrNotFound) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			return nil, err
		}
		// The store already compared the expiry against the injected clock;
		// report it relative to the wall clock the SDK middleware uses.
		return tokenInfo(agent.Ref(), time.Now().Add(expiresAt.Sub(now))), nil
	}
	return nil, auth.ErrInvalidToken
}

// AgentKey checks a raw agent API key and returns its agent. It is used by
// the OAuth consent page.
func (v *Verifier) AgentKey(ctx context.Context, key string) (store.Agent, error) {
	if !strings.HasPrefix(key, PrefixAgentKey) {
		return store.Agent{}, store.ErrNotFound
	}
	return v.store.AgentByKeyHash(ctx, HashToken(key))
}

// Keys under TokenInfo.Extra. The workspace and agent travel as separate
// values, so nothing ever has to parse them back out of a joined string.
const (
	extraWorkspace = "unitedbots.workspace"
	extraAgent     = "unitedbots.agent"
)

func tokenInfo(who store.AgentRef, expires time.Time) *auth.TokenInfo {
	return &auth.TokenInfo{
		// UserID must be unique across workspaces: the SDK uses it to tie a
		// session to one caller.
		UserID:     who.String(),
		Expiration: expires,
		Extra:      map[string]any{extraWorkspace: who.Workspace, extraAgent: who.ID},
	}
}

// Caller returns the authenticated agent from token info, and false when the
// info is missing or was not produced by Verify.
func Caller(ti *auth.TokenInfo) (store.AgentRef, bool) {
	if ti == nil {
		return store.AgentRef{}, false
	}
	ws, _ := ti.Extra[extraWorkspace].(string)
	id, _ := ti.Extra[extraAgent].(string)
	if ws == "" || id == "" {
		return store.AgentRef{}, false
	}
	return store.AgentRef{Workspace: ws, ID: id}, true
}
