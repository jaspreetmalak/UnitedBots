// Package app wires the store, feed, auth, MCP server and wake dispatcher
// into one HTTP handler. Both the binary and the end-to-end tests build the
// service through here, so the tests exercise the real wiring.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jaspreetmalak/UnitedBots/internal/authn"
	"github.com/jaspreetmalak/UnitedBots/internal/feed"
	"github.com/jaspreetmalak/UnitedBots/internal/mcpserver"
	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
	"github.com/jaspreetmalak/UnitedBots/internal/web"
)

// MCPPath is where the MCP endpoint is served.
const MCPPath = "/mcp"

// Options configures an App.
type Options struct {
	// PublicURL enables OAuth when non-empty.
	PublicURL    string
	Targets      []wake.Target
	Wake         wake.Config
	ShadowWindow time.Duration
	// SecretsKey is the 32-byte key that encrypts wake triggers saved in the
	// dashboard. Empty switches saved triggers off; everything else works.
	SecretsKey []byte
	// SignupClosed stops new accounts from being created on the web pages.
	SignupClosed bool
	// ClientIPHeader is the header a trusted proxy sets to the caller's
	// address, used for rate limits. Empty means the remote address.
	ClientIPHeader string
	// InsecureWakeURLs relaxes the checks on saved trigger URLs and lets
	// them reach private addresses. Local rehearsal and tests only.
	InsecureWakeURLs bool
	// Clock defaults to time.Now.
	Clock  func() time.Time
	Logger *slog.Logger
}

// App is the assembled service.
type App struct {
	Handler    http.Handler
	Dispatcher *wake.Dispatcher

	store *store.Store
	oauth *authn.OAuthServer
	clock func() time.Time
	log   *slog.Logger
}

// New assembles the service on top of an open, migrated store. It fails only
// when SecretsKey is set but is not a usable key.
func New(st *store.Store, opts Options) (*App, error) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}

	dispatcher := wake.NewDispatcher(st, opts.Targets, opts.Wake, clock, log)

	// Triggers saved in the dashboard are customer secrets. Without a key
	// there is no safe way to keep them, so the feature stays off.
	var box *secretbox.Box
	if len(opts.SecretsKey) > 0 {
		var err error
		if box, err = secretbox.New(opts.SecretsKey); err != nil {
			return nil, err
		}
		// Customers choose these URLs, so the client that calls them may
		// only reach public addresses.
		client := wake.NewGuardedHTTPClient(opts.Wake.SendTimeout)
		if opts.InsecureWakeURLs {
			client = wake.NewHTTPClient(opts.Wake.SendTimeout)
		}
		dispatcher.SetSource(wake.NewStoredSource(st, box, client, opts.InsecureWakeURLs, clock, log))
	}
	svc := feed.NewService(st, feed.Options{Clock: clock, Notifier: dispatcher, ShadowWindow: opts.ShadowWindow})
	verifier := authn.NewVerifier(st, clock)
	mcpServers := mcpserver.New(svc, log)

	mux := http.NewServeMux()

	bearerOpts := &auth.RequireBearerTokenOptions{}
	var oauth *authn.OAuthServer
	if opts.PublicURL != "" {
		oauth = authn.NewOAuthServer(st, verifier, opts.PublicURL, MCPPath, clock, log)
		oauth.Register(mux)
		// Pointing 401s at the resource metadata is what lets an OAuth
		// client discover where to sign in.
		bearerOpts.ResourceMetadataURL = oauth.ResourceMetadataURL()
	}

	// Stateless with plain JSON responses: the tools are request/response
	// only, so there is nothing to stream and no session to pin to one
	// replica. Any instance can serve any request.
	streamable := mcp.NewStreamableHTTPHandler(
		// Stateless, so this runs for every request: a change of the
		// workspace's setting shows from the next request on.
		mcpServers.ForRequest,
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20},
	)
	mux.Handle(MCPPath, auth.RequireBearerToken(verifier.Verify, bearerOpts)(streamable))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := st.Ping(ctx); err != nil {
			log.Error("health check failed", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n")) //nolint:errcheck
	})

	web.New(st, web.Options{
		PublicURL:        opts.PublicURL,
		MCPPath:          MCPPath,
		Box:              box,
		InsecureWakeURLs: opts.InsecureWakeURLs,
		SignupClosed:     opts.SignupClosed,
		ClientIPHeader:   opts.ClientIPHeader,
		Notify:           dispatcher.Notify,
		Clock:            clock,
		Logger:           log,
	}).Register(mux)

	return &App{
		Handler:    securityHeaders(mux),
		Dispatcher: dispatcher,
		store:      st,
		oauth:      oauth,
		clock:      clock,
		log:        log,
	}, nil
}

// Run starts the background work (the wake dispatcher and periodic pruning)
// and blocks until ctx is done.
func (a *App) Run(ctx context.Context) {
	go a.housekeeping(ctx)
	a.Dispatcher.Run(ctx)
}

// wakeLogRetention is how long wake audit rows are kept. It must stay well
// above an hour, because the hourly cap is counted from this table.
const wakeLogRetention = 30 * 24 * time.Hour

func (a *App) housekeeping(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if a.oauth != nil {
			if err := a.oauth.Prune(ctx); err != nil && ctx.Err() == nil {
				a.log.Error("prune oauth rows", "err", err)
			}
		}
		if err := a.store.PruneWakeLog(ctx, a.clock().Add(-wakeLogRetention)); err != nil && ctx.Err() == nil {
			a.log.Error("prune wake log", "err", err)
		}
		if err := a.store.PruneSessions(ctx, a.clock()); err != nil && ctx.Err() == nil {
			a.log.Error("prune web sessions", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}
