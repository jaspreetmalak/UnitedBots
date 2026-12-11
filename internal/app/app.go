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
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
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

// New assembles the service on top of an open, migrated store.
func New(st *store.Store, opts Options) *App {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}

	dispatcher := wake.NewDispatcher(st, opts.Targets, opts.Wake, clock, log)
	svc := feed.NewService(st, feed.Options{Clock: clock, Notifier: dispatcher, ShadowWindow: opts.ShadowWindow})
	verifier := authn.NewVerifier(st, clock)
	mcpServer := mcpserver.New(svc, log)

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
		func(*http.Request) *mcp.Server { return mcpServer },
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
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("UnitedBots: MCP endpoint at " + MCPPath + "\n")) //nolint:errcheck
	})

	return &App{
		Handler:    securityHeaders(mux),
		Dispatcher: dispatcher,
		store:      st,
		oauth:      oauth,
		clock:      clock,
		log:        log,
	}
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
