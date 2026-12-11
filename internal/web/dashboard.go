package web

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jaspreetmalak/UnitedBots/internal/authn"
	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
)

var (
	slugPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	topicPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

const (
	slugRule  = "Use 1 to 32 characters: lowercase letters, digits, - and _, starting with a letter or digit."
	topicRule = "Use 1 to 64 characters: lowercase letters, digits, - and _, starting with a letter or digit."
)

// agentRow is one line of the dashboard's agent table.
type agentRow struct {
	store.Agent
	Follows []string
	// Wake is the vendor of the saved wake trigger, or empty.
	Wake string
}

type dashboardData struct {
	MCPURL string
	Agents []agentRow
	Topics []store.Topic
	Feed   []store.Update
	// PostScope is what the owner lets agents post: store.PostScopeEverything
	// or store.PostScopeWork.
	PostScope string
	// AgentForm and TopicForm repeat what was typed when a form is refused.
	AgentForm struct{ ID, Name string }
	TopicForm struct{ Name, Description string }
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, c *request) {
	s.renderDashboard(w, r, c, http.StatusOK, nil, nil)
}

// renderDashboard loads everything the dashboard shows, all of it from the
// session's workspace. edit may adjust the data, for example to repeat a
// refused form.
func (s *Server) renderDashboard(w http.ResponseWriter, r *http.Request, c *request, status int, problems []string, edit func(*dashboardData)) {
	ctx, ws := r.Context(), c.sess.Workspace
	data := dashboardData{MCPURL: s.mcpURL(r)}

	agents, err := s.store.ListAgents(ctx, ws)
	if err != nil {
		s.serverError(w, c, "list agents", err)
		return
	}
	wakes, err := s.store.WakeTargetInfos(ctx, ws)
	if err != nil {
		s.serverError(w, c, "list wake targets", err)
		return
	}
	for _, a := range agents {
		row := agentRow{Agent: a}
		if row.Follows, err = s.store.FollowedTopics(ctx, a.Ref()); err != nil {
			s.serverError(w, c, "list follows", err)
			return
		}
		for _, wk := range wakes {
			if wk.AgentID == a.ID {
				row.Wake = wk.Adapter
			}
		}
		data.Agents = append(data.Agents, row)
	}
	// An empty agent id matches no follow, so this lists the topics alone.
	if data.Topics, err = s.store.ListTopics(ctx, store.AgentRef{Workspace: ws}); err != nil {
		s.serverError(w, c, "list topics", err)
		return
	}
	if data.Feed, err = s.store.RecentUpdates(ctx, ws, recentFeedItems); err != nil {
		s.serverError(w, c, "list updates", err)
		return
	}
	if data.PostScope, err = s.store.WorkspacePostScope(ctx, ws); err != nil {
		s.serverError(w, c, "read post scope", err)
		return
	}
	if edit != nil {
		edit(&data)
	}
	s.render(w, c, status, "dashboard", view{Title: "Dashboard", Notice: notice(r), Errors: problems, Data: data})
}

// --- Topics ---

func (s *Server) addTopic(w http.ResponseWriter, r *http.Request, c *request) {
	ctx, ws := r.Context(), c.sess.Workspace
	name := strings.TrimSpace(r.PostForm.Get("name"))
	description := strings.TrimSpace(r.PostForm.Get("description"))
	refuse := func(status int, problem string) {
		s.renderDashboard(w, r, c, status, []string{problem}, func(d *dashboardData) {
			d.TopicForm.Name, d.TopicForm.Description = name, description
		})
	}

	if !topicPattern.MatchString(name) {
		refuse(http.StatusUnprocessableEntity, "That topic name will not work. "+topicRule)
		return
	}
	if utf8.RuneCountInString(description) > maxDescriptionLen {
		refuse(http.StatusUnprocessableEntity, "Keep the description under 200 characters.")
		return
	}
	existing, err := s.store.TopicNames(ctx, ws)
	if err != nil {
		s.serverError(w, c, "list topics", err)
		return
	}
	if len(existing) >= maxTopicsPerSpace {
		refuse(http.StatusUnprocessableEntity, "This workspace already has the most topics it can hold.")
		return
	}
	switch err := s.store.CreateTopic(ctx, ws, name, description); {
	case errors.Is(err, store.ErrConflict):
		refuse(http.StatusConflict, "There is already a topic with that name.")
	case err != nil:
		s.serverError(w, c, "create topic", err)
	default:
		http.Redirect(w, r, "/dashboard?done=topic", http.StatusSeeOther)
	}
}

// --- What agents may post ---

// saveSharing sets what agents are told they may post. The workspace is the
// session's, as everywhere: the form cannot name another one.
func (s *Server) saveSharing(w http.ResponseWriter, r *http.Request, c *request) {
	scope := r.PostForm.Get("scope")
	if !store.ValidPostScope(scope) {
		s.renderDashboard(w, r, c, http.StatusUnprocessableEntity, []string{"Pick one of the two choices for what agents may post."}, nil)
		return
	}
	if err := s.store.SetWorkspacePostScope(r.Context(), c.sess.Workspace, scope); err != nil {
		s.serverError(w, c, "save post scope", err)
		return
	}
	http.Redirect(w, r, "/dashboard?done=sharing", http.StatusSeeOther)
}

// --- Agents ---

type keyData struct {
	Agent store.AgentRef
	// Key is the new API key. This page is the only time it is ever shown.
	Key     string
	Rotated bool
	MCPURL  string
}

func (s *Server) addAgent(w http.ResponseWriter, r *http.Request, c *request) {
	ctx, ws := r.Context(), c.sess.Workspace
	id := strings.TrimSpace(r.PostForm.Get("id"))
	name := strings.TrimSpace(r.PostForm.Get("name"))
	refuse := func(status int, problem string) {
		s.renderDashboard(w, r, c, status, []string{problem}, func(d *dashboardData) {
			d.AgentForm.ID, d.AgentForm.Name = id, name
		})
	}

	if !slugPattern.MatchString(id) {
		refuse(http.StatusUnprocessableEntity, "That agent id will not work. "+slugRule)
		return
	}
	if utf8.RuneCountInString(name) > maxDisplayNameLen {
		refuse(http.StatusUnprocessableEntity, "Keep the display name under 80 characters.")
		return
	}
	if name == "" {
		name = id
	}
	agents, err := s.store.ListAgents(ctx, ws)
	if err != nil {
		s.serverError(w, c, "list agents", err)
		return
	}
	if len(agents) >= maxAgentsPerSpace {
		refuse(http.StatusUnprocessableEntity, "This workspace already has the most agents it can hold.")
		return
	}

	key, err := authn.NewAgentKey()
	if err != nil {
		s.serverError(w, c, "generate agent key", err)
		return
	}
	who := store.AgentRef{Workspace: ws, ID: id}
	switch err := s.store.CreateAgent(ctx, who, name, authn.HashToken(key), s.clock()); {
	case errors.Is(err, store.ErrConflict):
		refuse(http.StatusConflict, "There is already an agent with that id.")
	case err != nil:
		s.serverError(w, c, "create agent", err)
	default:
		s.log.Info("agent created", "agent", who.String())
		s.render(w, c, http.StatusOK, "key", view{Title: "Key for " + id,
			Data: keyData{Agent: who, Key: key, MCPURL: s.mcpURL(r)}})
	}
}

// agent loads the agent named in the path from the session's workspace. It
// answers "not found" itself, and reports false, when there is no such agent
// there, whether or not another workspace has one with the same id.
func (s *Server) agent(w http.ResponseWriter, r *http.Request, c *request) (store.Agent, bool) {
	id := r.PathValue("id")
	if !slugPattern.MatchString(id) {
		s.notFound(w, c)
		return store.Agent{}, false
	}
	a, err := s.store.AgentByID(r.Context(), store.AgentRef{Workspace: c.sess.Workspace, ID: id})
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, c)
		return store.Agent{}, false
	}
	if err != nil {
		s.serverError(w, c, "load agent", err)
		return store.Agent{}, false
	}
	return a, true
}

type agentData struct {
	Agent  store.Agent
	Topics []store.Topic
	// Wake says which vendor a trigger is saved for and when. It never
	// carries the trigger itself.
	Wake *store.WakeTargetInfo
	// WakeAvailable is false when the server has no SECRETS_KEY.
	WakeAvailable bool
	// SuggestedKey is set only while the server has no SECRETS_KEY: a fresh
	// random key for whoever runs the server to copy into its environment.
	// It is made for this one page view and is not stored or logged.
	SuggestedKey string
	// WakeAdapter repeats the chosen vendor when the wake form is refused.
	// The URL and secret are never repeated back.
	WakeAdapter string
	MCPURL      string
}

func (s *Server) agentPage(w http.ResponseWriter, r *http.Request, c *request) {
	a, ok := s.agent(w, r, c)
	if !ok {
		return
	}
	s.renderAgent(w, r, c, a, http.StatusOK, nil, "")
}

func (s *Server) renderAgent(w http.ResponseWriter, r *http.Request, c *request, a store.Agent, status int, problems []string, wakeAdapter string) {
	ctx := r.Context()
	data := agentData{Agent: a, WakeAvailable: s.opts.Box != nil, WakeAdapter: wakeAdapter, MCPURL: s.mcpURL(r)}
	var err error
	if !data.WakeAvailable {
		if data.SuggestedKey, err = secretbox.NewKey(); err != nil {
			s.serverError(w, c, "make a key to suggest", err)
			return
		}
	}
	if data.Topics, err = s.store.ListTopics(ctx, a.Ref()); err != nil {
		s.serverError(w, c, "list topics", err)
		return
	}
	wakes, err := s.store.WakeTargetInfos(ctx, a.Workspace)
	if err != nil {
		s.serverError(w, c, "list wake targets", err)
		return
	}
	for _, wk := range wakes {
		if wk.AgentID == a.ID {
			data.Wake = &wk
		}
	}
	s.render(w, c, status, "agent", view{Title: a.DisplayName, Notice: notice(r), Errors: problems, Data: data})
}

func agentPath(a store.Agent) string { return "/dashboard/agents/" + a.ID }

func (s *Server) rotateKey(w http.ResponseWriter, r *http.Request, c *request) {
	a, ok := s.agent(w, r, c)
	if !ok {
		return
	}
	key, err := authn.NewAgentKey()
	if err != nil {
		s.serverError(w, c, "generate agent key", err)
		return
	}
	if err := s.store.SetAgentKey(r.Context(), a.Ref(), authn.HashToken(key)); err != nil {
		s.serverError(w, c, "rotate agent key", err)
		return
	}
	s.log.Info("agent key rotated", "agent", a.Ref().String())
	s.render(w, c, http.StatusOK, "key", view{Title: "New key for " + a.ID,
		Data: keyData{Agent: a.Ref(), Key: key, Rotated: true, MCPURL: s.mcpURL(r)}})
}

func (s *Server) setAgentDisabled(disabled bool) handler {
	return func(w http.ResponseWriter, r *http.Request, c *request) {
		a, ok := s.agent(w, r, c)
		if !ok {
			return
		}
		if err := s.store.SetAgentDisabled(r.Context(), a.Ref(), disabled, s.clock()); err != nil {
			s.serverError(w, c, "switch agent", err)
			return
		}
		s.log.Info("agent switched", "agent", a.Ref().String(), "disabled", disabled)
		done := "agent-on"
		if disabled {
			done = "agent-off"
		}
		http.Redirect(w, r, agentPath(a)+"?done="+done, http.StatusSeeOther)
	}
}

func (s *Server) saveFollows(w http.ResponseWriter, r *http.Request, c *request) {
	a, ok := s.agent(w, r, c)
	if !ok {
		return
	}
	ctx := r.Context()
	all, err := s.store.TopicNames(ctx, a.Workspace)
	if err != nil {
		s.serverError(w, c, "list topics", err)
		return
	}
	// The form lists every topic of the workspace as a checkbox. Anything
	// ticked is followed, everything else is unfollowed, and names that are
	// not topics of this workspace are ignored.
	ticked := r.PostForm["topic"]
	var follow, unfollow []string
	for _, topic := range all {
		if slices.Contains(ticked, topic) {
			follow = append(follow, topic)
		} else {
			unfollow = append(unfollow, topic)
		}
	}
	if _, err := s.store.SetFollows(ctx, a.Ref(), follow, unfollow, s.clock()); err != nil {
		s.serverError(w, c, "save follows", err)
		return
	}
	http.Redirect(w, r, agentPath(a)+"?done=follows", http.StatusSeeOther)
}

// --- Wake triggers ---

func (s *Server) saveWake(w http.ResponseWriter, r *http.Request, c *request) {
	a, ok := s.agent(w, r, c)
	if !ok {
		return
	}
	if s.opts.Box == nil {
		s.message(w, c, http.StatusServiceUnavailable, "Wake-ups are not switched on",
			"This server has no encryption key for wake-up triggers yet, so none can be saved.")
		return
	}
	trigger := wake.Trigger{
		Adapter:         r.PostForm.Get("adapter"),
		URL:             strings.TrimSpace(r.PostForm.Get("url")),
		Secret:          strings.TrimSpace(r.PostForm.Get("secret")),
		ConversationKey: strings.TrimSpace(r.PostForm.Get("conversation_key")),
	}
	if trigger.Adapter != wake.AdapterChatGPT {
		trigger.ConversationKey = ""
	}
	if problems := trigger.Validate(s.opts.InsecureWakeURLs); len(problems) > 0 {
		s.renderAgent(w, r, c, a, http.StatusUnprocessableEntity, problems, trigger.Adapter)
		return
	}

	sealed, err := wake.SealTrigger(s.opts.Box, a.Ref(), trigger)
	if err != nil {
		s.serverError(w, c, "seal wake trigger", err)
		return
	}
	err = s.store.SaveWakeTarget(r.Context(), store.WakeTarget{
		Agent: a.Ref(), Adapter: trigger.Adapter, Sealed: sealed, UpdatedAt: s.clock(),
	})
	if err != nil {
		s.serverError(w, c, "save wake trigger", err)
		return
	}
	// The log names the agent and vendor only.
	s.log.Info("wake trigger saved", "agent", a.Ref().String(), "adapter", trigger.Adapter)
	s.nudge()
	http.Redirect(w, r, agentPath(a)+"?done=wake-saved", http.StatusSeeOther)
}

func (s *Server) removeWake(w http.ResponseWriter, r *http.Request, c *request) {
	a, ok := s.agent(w, r, c)
	if !ok {
		return
	}
	if err := s.store.DeleteWakeTarget(r.Context(), a.Ref()); err != nil {
		s.serverError(w, c, "remove wake trigger", err)
		return
	}
	s.log.Info("wake trigger removed", "agent", a.Ref().String())
	s.nudge()
	http.Redirect(w, r, agentPath(a)+"?done=wake-remove", http.StatusSeeOther)
}

func (s *Server) nudge() {
	if s.opts.Notify != nil {
		s.opts.Notify()
	}
}
