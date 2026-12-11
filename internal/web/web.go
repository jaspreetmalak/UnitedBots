// Package web serves the pages people use: the landing page, sign-up and
// sign-in, and the dashboard where a workspace's owner creates agents, hands
// out their keys, follows topics and saves wake triggers.
//
// The pages are rendered on the server and use no JavaScript. Three rules
// hold for every handler here:
//
//   - The workspace always comes from the signed-in session, never from the
//     URL or a form field. An agent id in a path is looked up inside that
//     workspace only.
//   - Every form post must carry the CSRF token that matches the browser's
//     CSRF cookie, and must not come from another site.
//   - Secrets are shown at most once (a new agent key) or never (a saved wake
//     trigger), and none is written to the log.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Options configures a Server.
type Options struct {
	// PublicURL is the externally visible base URL, used in the set-up
	// instructions. Cookies are marked Secure unless it starts with http://.
	PublicURL string
	// MCPPath is the path of the MCP endpoint, for the set-up instructions.
	MCPPath string
	// Box encrypts saved wake triggers. Nil switches that feature off.
	Box *secretbox.Box
	// InsecureWakeURLs relaxes the trigger URL checks, for local rehearsal.
	InsecureWakeURLs bool
	// SignupClosed stops new accounts from being created.
	SignupClosed bool
	// ClientIPHeader is the header a trusted proxy sets to the caller's
	// address. Empty means the connection's remote address.
	ClientIPHeader string
	// Notify is called after a wake trigger changes, so the dispatcher looks
	// again soon. May be nil.
	Notify func()
	// Clock defaults to time.Now.
	Clock  func() time.Time
	Logger *slog.Logger
}

// Server holds what the page handlers share.
type Server struct {
	store *store.Store
	opts  Options
	clock func() time.Time
	log   *slog.Logger
	pages map[string]*template.Template
	guard *http.CrossOriginProtection

	sessionCookie string
	csrfCookie    string
	secure        bool

	signupByIP    *keyedLimiter
	signupAll     *keyedLimiter
	signinByIP    *keyedLimiter
	signinByEmail *keyedLimiter

	// hashSlots bounds how many password hashes run at once: each takes
	// about 19 MiB and a noticeable slice of CPU.
	hashSlots chan struct{}
	dummyOnce sync.Once
	dummyHash string
}

// Limits. They are deliberately modest: this is a small shared service.
const (
	sessionTTL = 14 * 24 * time.Hour

	signupPerIPPerHour  = 5
	signupTotalPerHour  = 200
	signinPerIPPer5Min  = 20
	signinPerEmailPer15 = 10

	maxFormBytes      = 64 << 10
	maxAgentsPerSpace = 20
	maxTopicsPerSpace = 50
	recentFeedItems   = 30
	concurrentHashes  = 4
	minPasswordLength = 10
	maxPasswordBytes  = 256
	maxDisplayNameLen = 80
	maxDescriptionLen = 200

	// signupWorkspaceName is what the workspaces table calls a workspace made
	// by sign-up. Only "unitedbots workspace list" ever prints it.
	signupWorkspaceName = "My workspace"
)

// New returns a Server on top of an open, migrated store.
func New(st *store.Store, opts Options) *Server {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	opts.PublicURL = strings.TrimRight(opts.PublicURL, "/")

	s := &Server{
		store:     st,
		opts:      opts,
		clock:     opts.Clock,
		log:       opts.Logger,
		pages:     make(map[string]*template.Template),
		guard:     http.NewCrossOriginProtection(),
		secure:    !strings.HasPrefix(opts.PublicURL, "http://"),
		hashSlots: make(chan struct{}, concurrentHashes),

		signupByIP:    newKeyedLimiter(signupPerIPPerHour, time.Hour, opts.Clock),
		signupAll:     newKeyedLimiter(signupTotalPerHour, time.Hour, opts.Clock),
		signinByIP:    newKeyedLimiter(signinPerIPPer5Min, 5*time.Minute, opts.Clock),
		signinByEmail: newKeyedLimiter(signinPerEmailPer15, 15*time.Minute, opts.Clock),
	}
	// The __Host- prefix makes browsers refuse the cookie unless it is
	// Secure, has no Domain and Path=/, so no other host can plant one.
	s.sessionCookie, s.csrfCookie = "ub_session", "ub_csrf"
	if s.secure {
		s.sessionCookie, s.csrfCookie = "__Host-ub_session", "__Host-ub_csrf"
	}

	funcs := template.FuncMap{
		"when": func(t time.Time) string { return t.UTC().Format("Jan 2, 15:04 UTC") },
	}
	for _, name := range []string{"landing", "signup", "signin", "dashboard", "agent", "key", "message"} {
		s.pages[name] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(assets, "templates/layout.html", "templates/setup.html", "templates/"+name+".html"))
	}
	return s
}

// Register mounts the pages on mux.
func (s *Server) Register(mux *http.ServeMux) {
	static, _ := fs.Sub(assets, "static")
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // no directory listings
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		files.ServeHTTP(w, r)
	})

	mux.Handle("GET /{$}", s.page(s.landing))
	mux.Handle("GET /signup", s.page(s.signupForm))
	mux.Handle("POST /signup", s.page(s.signup))
	mux.Handle("GET /signin", s.page(s.signinForm))
	mux.Handle("POST /signin", s.page(s.signin))
	mux.Handle("POST /signout", s.page(s.signout))

	mux.Handle("GET /dashboard", s.authed(s.dashboard))
	mux.Handle("POST /dashboard/topics", s.authed(s.addTopic))
	mux.Handle("POST /dashboard/sharing", s.authed(s.saveSharing))
	mux.Handle("POST /dashboard/agents", s.authed(s.addAgent))
	mux.Handle("GET /dashboard/agents/{id}", s.authed(s.agentPage))
	mux.Handle("POST /dashboard/agents/{id}/rotate-key", s.authed(s.rotateKey))
	mux.Handle("POST /dashboard/agents/{id}/disable", s.authed(s.setAgentDisabled(true)))
	mux.Handle("POST /dashboard/agents/{id}/enable", s.authed(s.setAgentDisabled(false)))
	mux.Handle("POST /dashboard/agents/{id}/follows", s.authed(s.saveFollows))
	mux.Handle("POST /dashboard/agents/{id}/wake", s.authed(s.saveWake))
	mux.Handle("POST /dashboard/agents/{id}/wake/remove", s.authed(s.removeWake))
}

// request is what every page handler gets beside the usual two arguments.
type request struct {
	// csrf is the token to embed in forms on the page being rendered.
	csrf string
	// sess is the signed-in session, or nil.
	sess *store.Session
}

type handler func(w http.ResponseWriter, r *http.Request, c *request)

// page wraps a handler that works signed in or not. It sets the security
// headers, refuses cross-site posts, checks the CSRF token on every post and
// resolves the session cookie.
func (s *Server) page(h handler) http.Handler {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setPageHeaders(w)
		c := &request{csrf: s.csrfToken(w, r)}

		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
			if err := r.ParseForm(); err != nil {
				s.message(w, c, http.StatusBadRequest, "That form could not be read", "Go back and try again.")
				return
			}
			sent := r.PostForm.Get("csrf")
			if sent == "" || subtle.ConstantTimeCompare([]byte(sent), []byte(c.csrf)) != 1 {
				s.message(w, c, http.StatusForbidden, "This form has expired",
					"Go back, reload the page and try again. If this keeps happening, check that cookies are allowed for this site.")
				return
			}
		}

		sess, err := s.session(r)
		if err != nil {
			s.serverError(w, c, "load session", err)
			return
		}
		c.sess = sess
		h(w, r, c)
	})
	// The standard library's check rejects posts that a browser marks as
	// coming from another site. The token above also covers browsers too old
	// to send those headers.
	return s.guard.Handler(inner)
}

// authed is page for handlers that need a signed-in session.
func (s *Server) authed(h handler) http.Handler {
	return s.page(func(w http.ResponseWriter, r *http.Request, c *request) {
		if c.sess == nil {
			http.Redirect(w, r, "/signin", http.StatusSeeOther)
			return
		}
		h(w, r, c)
	})
}

func setPageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// Pages hold account data and one-time keys: never cache them.
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
}

// --- Cookies, sessions and CSRF ---

// newToken returns 256 random bits as text.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   s.secure,
		HttpOnly: true,
		SameSite: sameSite,
	})
}

// csrfToken returns the browser's CSRF token, giving it one first if it has
// none. The token lives in a cookie that scripts cannot read and that is
// never sent on a cross-site request; a form is accepted only when it
// repeats the same value, which another site has no way to learn.
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(s.csrfCookie); err == nil && len(c.Value) == 43 {
		return c.Value
	}
	return s.newCSRFToken(w)
}

func (s *Server) newCSRFToken(w http.ResponseWriter) string {
	token, err := newToken()
	if err != nil {
		// Without randomness nothing here is safe; an empty token makes
		// every post fail, which is the right outcome.
		s.log.Error("generate csrf token", "err", err)
		return ""
	}
	s.setCookie(w, s.csrfCookie, token, int((30 * 24 * time.Hour).Seconds()), http.SameSiteStrictMode)
	return token
}

// session resolves the session cookie. It returns nil, without an error,
// when the browser is not signed in.
func (s *Server) session(r *http.Request) (*store.Session, error) {
	c, err := r.Cookie(s.sessionCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	sess, err := s.store.SessionByToken(r.Context(), hashToken(c.Value), s.clock())
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

// startSession signs the browser in as u.
func (s *Server) startSession(ctx context.Context, w http.ResponseWriter, u store.User) error {
	token, err := newToken()
	if err != nil {
		return err
	}
	now := s.clock()
	if err := s.store.CreateSession(ctx, hashToken(token), u, now, now.Add(sessionTTL)); err != nil {
		return err
	}
	// Lax, not Strict, so that following a link to the dashboard from
	// elsewhere arrives signed in. Posts are protected by the CSRF token.
	s.setCookie(w, s.sessionCookie, token, int(sessionTTL.Seconds()), http.SameSiteLaxMode)
	// A fresh CSRF token for the signed-in browser, so nothing set before
	// sign-in carries over.
	s.newCSRFToken(w)
	return nil
}

// clientIP returns the caller's address for rate limiting. An IPv6 address
// is cut to its /64, because one customer line usually owns the whole /64.
func (s *Server) clientIP(r *http.Request) string {
	raw := ""
	if s.opts.ClientIPHeader != "" {
		raw = strings.TrimSpace(r.Header.Get(s.opts.ClientIPHeader))
	}
	if raw == "" {
		raw = r.RemoteAddr
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			raw = host
		}
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return "unknown"
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// --- Rendering ---

// view is what every template gets.
type view struct {
	Title string
	CSRF  string
	// Session is nil when signed out.
	Session *store.Session
	// Notice is a one-line confirmation of what just happened.
	Notice string
	// Errors are problems with the form that was just posted.
	Errors []string
	Data   any
}

func (s *Server) render(w http.ResponseWriter, c *request, status int, name string, v view) {
	v.CSRF, v.Session = c.csrf, c.sess
	w.WriteHeader(status)
	if err := s.pages[name].Execute(w, v); err != nil {
		s.log.Error("render page", "page", name, "err", err)
	}
}

type messageData struct {
	Heading string
	Detail  string
}

// message renders a plain one-message page, for errors and dead ends.
func (s *Server) message(w http.ResponseWriter, c *request, status int, heading, detail string) {
	s.render(w, c, status, "message", view{Title: heading, Data: messageData{Heading: heading, Detail: detail}})
}

func (s *Server) serverError(w http.ResponseWriter, c *request, what string, err error) {
	s.log.Error("web: "+what, "err", err)
	s.message(w, c, http.StatusInternalServerError, "Something went wrong on our side", "Nothing was changed. Try again in a moment.")
}

func (s *Server) notFound(w http.ResponseWriter, c *request) {
	s.message(w, c, http.StatusNotFound, "Not found", "There is nothing here, or it is not part of your workspace.")
}

// notices maps the ?done= code of a redirect to the line shown on the next
// page. Only these fixed lines can appear: the code itself is never echoed.
var notices = map[string]string{
	"agent-off":   "The agent is switched off. Its key and sign-ins no longer work, and it will not be woken.",
	"agent-on":    "The agent is switched back on.",
	"follows":     "Followed topics saved.",
	"topic":       "Topic added.",
	"sharing":     "Saved. Each agent picks this up the next time it uses the feed.",
	"wake-saved":  "Wake-up trigger saved. It is stored encrypted and will not be shown again.",
	"wake-remove": "Wake-up trigger removed. This agent will no longer be woken.",
}

func notice(r *http.Request) string { return notices[r.URL.Query().Get("done")] }

// mcpURL is the address assistants connect to.
func (s *Server) mcpURL(r *http.Request) string {
	base := s.opts.PublicURL
	if base == "" {
		base = "https://" + r.Host
	}
	return base + s.opts.MCPPath
}
