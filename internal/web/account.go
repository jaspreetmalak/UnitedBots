package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

type landingData struct {
	MCPURL       string
	SignupClosed bool
}

func (s *Server) landing(w http.ResponseWriter, r *http.Request, c *request) {
	s.render(w, c, http.StatusOK, "landing", view{
		Title: "UnitedBots: a shared feed for your AI agents",
		Data:  landingData{MCPURL: s.mcpURL(r), SignupClosed: s.opts.SignupClosed},
	})
}

type accountForm struct {
	Email         string
	WorkspaceName string
	SignupClosed  bool
}

// --- Sign-up ---

func (s *Server) signupForm(w http.ResponseWriter, r *http.Request, c *request) {
	if c.sess != nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	s.render(w, c, http.StatusOK, "signup", view{Title: "Create your account", Data: accountForm{SignupClosed: s.opts.SignupClosed}})
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request, c *request) {
	if s.opts.SignupClosed {
		s.message(w, c, http.StatusForbidden, "Sign-up is closed", "New accounts are not being accepted on this server right now.")
		return
	}
	// Both counters are always charged, so a refused request still counts.
	okIP, okAll := s.signupByIP.Allow(s.clientIP(r)), s.signupAll.Allow("all")
	if !okIP || !okAll {
		s.message(w, c, http.StatusTooManyRequests, "Too many sign-ups", "Wait a while and try again.")
		return
	}

	form := accountForm{
		Email:         normalizeEmail(r.PostForm.Get("email")),
		WorkspaceName: strings.TrimSpace(r.PostForm.Get("workspace")),
	}
	password := r.PostForm.Get("password")

	var problems []string
	if !validEmail(form.Email) {
		problems = append(problems, "Enter a valid email address.")
	}
	if utf8.RuneCountInString(password) < minPasswordLength {
		problems = append(problems, "Choose a password of at least 10 characters.")
	}
	if len(password) > maxPasswordBytes {
		problems = append(problems, "That password is too long.")
	}
	if utf8.RuneCountInString(form.WorkspaceName) > maxWorkspaceNameLn {
		problems = append(problems, "Keep the workspace name under 80 characters.")
	}
	if len(problems) > 0 {
		s.render(w, c, http.StatusUnprocessableEntity, "signup", view{Title: "Create your account", Errors: problems, Data: form})
		return
	}
	if form.WorkspaceName == "" {
		form.WorkspaceName = "My workspace"
	}

	hash, err := s.hash(r.Context(), password)
	if err != nil {
		s.serverError(w, c, "hash password", err)
		return
	}
	user, err := s.createAccount(r.Context(), form, hash)
	if errors.Is(err, store.ErrEmailTaken) {
		s.render(w, c, http.StatusConflict, "signup", view{Title: "Create your account",
			Errors: []string{"That email already has an account. Sign in instead."}, Data: form})
		return
	}
	if err != nil {
		s.serverError(w, c, "create account", err)
		return
	}
	if err := s.startSession(r.Context(), w, user); err != nil {
		s.serverError(w, c, "start session", err)
		return
	}
	s.log.Info("account created", "user", user.ID, "workspace", user.Workspace)
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

// createAccount makes the user and a workspace with a fresh random id. The
// id is random so that it says nothing about the owner and cannot be chosen
// to collide with or imitate another workspace.
func (s *Server) createAccount(ctx context.Context, form accountForm, passwordHash string) (store.User, error) {
	for range 3 {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return store.User{}, err
		}
		user, err := s.store.SignUp(ctx, store.NewAccount{
			Email:         form.Email,
			PasswordHash:  passwordHash,
			WorkspaceID:   "ws-" + hex.EncodeToString(raw),
			WorkspaceName: form.WorkspaceName,
			Now:           s.clock(),
		})
		if errors.Is(err, store.ErrConflict) {
			continue // the random id was taken; pick another
		}
		return user, err
	}
	return store.User{}, errors.New("could not pick a free workspace id")
}

// --- Sign-in and sign-out ---

func (s *Server) signinForm(w http.ResponseWriter, r *http.Request, c *request) {
	if c.sess != nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	s.render(w, c, http.StatusOK, "signin", view{Title: "Sign in", Data: accountForm{}})
}

func (s *Server) signin(w http.ResponseWriter, r *http.Request, c *request) {
	form := accountForm{Email: normalizeEmail(r.PostForm.Get("email"))}
	password := r.PostForm.Get("password")

	tooMany := func() {
		s.message(w, c, http.StatusTooManyRequests, "Too many sign-in attempts", "Wait a few minutes and try again.")
	}
	fail := func() {
		s.render(w, c, http.StatusUnauthorized, "signin", view{Title: "Sign in",
			Errors: []string{"That email and password do not match an account."}, Data: form})
	}
	if !s.signinByIP.Allow(s.clientIP(r)) {
		tooMany()
		return
	}
	// Only a well-formed email gets a counter of its own, so junk input
	// cannot fill the limiter's memory.
	if !validEmail(form.Email) || len(password) > maxPasswordBytes {
		form.Email = ""
		fail()
		return
	}
	if !s.signinByEmail.Allow(form.Email) {
		tooMany()
		return
	}

	user, err := s.store.UserByEmail(r.Context(), form.Email)
	found := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, c, "look up user", err)
		return
	}
	// An unknown email is checked against a throwaway hash, so that the
	// answer takes as long as it does for a real account and the response
	// time does not reveal which emails are registered.
	hash := user.PasswordHash
	if !found {
		hash = s.throwawayHash()
	}
	ok, err := s.check(r.Context(), hash, password)
	if err != nil {
		s.serverError(w, c, "check password", err)
		return
	}
	if !found || !ok {
		fail()
		return
	}
	if user.WorkspaceDisabled {
		s.message(w, c, http.StatusForbidden, "This workspace is switched off",
			"The operator of this server has switched your workspace off. Contact them to have it switched back on.")
		return
	}

	if err := s.startSession(r.Context(), w, user); err != nil {
		s.serverError(w, c, "start session", err)
		return
	}
	s.signinByEmail.Reset(form.Email)
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (s *Server) signout(w http.ResponseWriter, r *http.Request, c *request) {
	if cookie, err := r.Cookie(s.sessionCookie); err == nil && cookie.Value != "" {
		if err := s.store.DeleteSession(r.Context(), hashToken(cookie.Value)); err != nil {
			s.serverError(w, c, "delete session", err)
			return
		}
	}
	s.setCookie(w, s.sessionCookie, "", -1, http.SameSiteLaxMode)
	s.newCSRFToken(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- Helpers ---

func normalizeEmail(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }

// validEmail accepts a bare address such as "name@example.com". It checks
// the shape only; nothing here proves the person owns the address.
func validEmail(email string) bool {
	if len(email) < 3 || len(email) > 254 {
		return false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return false
	}
	at := strings.LastIndexByte(email, '@')
	return at > 0 && strings.Contains(email[at+1:], ".")
}

// slot waits for a turn to run a password hash.
func (s *Server) slot(ctx context.Context) (release func(), err error) {
	select {
	case s.hashSlots <- struct{}{}:
		return func() { <-s.hashSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Server) hash(ctx context.Context, password string) (string, error) {
	release, err := s.slot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return HashPassword(password)
}

func (s *Server) check(ctx context.Context, hash, password string) (bool, error) {
	release, err := s.slot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	return CheckPassword(hash, password)
}

// throwawayHash is a hash of a random password nobody knows, made once.
func (s *Server) throwawayHash() string {
	s.dummyOnce.Do(func() {
		token, err := newToken()
		if err == nil {
			s.dummyHash, err = HashPassword(token)
		}
		if err != nil {
			s.log.Error("make throwaway hash", "err", err)
		}
	})
	return s.dummyHash
}
