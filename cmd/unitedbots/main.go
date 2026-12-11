// Command unitedbots runs the UnitedBots server, a shared activity feed for AI agents, and its admin tasks.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/app"
	"github.com/jaspreetmalak/UnitedBots/internal/authn"
	"github.com/jaspreetmalak/UnitedBots/internal/config"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
)

const usage = `unitedbots: shared activity feed for AI agents, with event wake-ups

Usage:
  unitedbots serve                       run the server (applies migrations first)
  unitedbots migrate                     apply database migrations and exit
  unitedbots agent add <id> [-name N]    create an agent and print its API key once
  unitedbots agent rotate-key <id>       replace an agent's API key, revoke its OAuth tokens
  unitedbots agent disable <id>          block an agent from signing in or being woken
  unitedbots agent enable <id>
  unitedbots agent list
  unitedbots topic add <name> [-desc D]  add a topic
  unitedbots topic list
  unitedbots wake status                 show wake positions and recent wake attempts
  unitedbots workspace add <id> [-name N]  create a workspace, separate from every other
  unitedbots workspace disable <id>      block every agent in a workspace, and its wakes
  unitedbots workspace enable <id>
  unitedbots workspace list

The agent, topic and wake commands act on one workspace. They take
-workspace <id>, which defaults to "default".

Admin commands need only DATABASE_URL. serve reads the full configuration
from the environment; see .env.example.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "unitedbots:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "serve":
		return serve(ctx)
	case "migrate":
		return withStore(ctx, func(st *store.Store) error { return st.Migrate(ctx) })
	case "agent":
		return agentCmd(ctx, args[1:])
	case "topic":
		return topicCmd(ctx, args[1:])
	case "wake":
		return wakeCmd(ctx, args[1:])
	case "workspace":
		return workspaceCmd(ctx, args[1:])
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

// withStore opens the database for an admin command.
func withStore(ctx context.Context, fn func(*store.Store) error) error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer st.Close()
	return fn(st)
}

func serve(ctx context.Context) error {
	cfg, err := config.Load(nil)
	if err != nil {
		return fmt.Errorf("configuration:\n%w", err)
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return fmt.Errorf("LOG_LEVEL: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	targets, err := wakeTargets(cfg)
	if err != nil {
		return err
	}
	for _, t := range targets {
		log.Info("wake target enabled", "workspace", t.Workspace, "agent", t.AgentID, "adapter", t.Sender.Name())
	}
	if cfg.PublicURL == "" {
		log.Warn("PUBLIC_URL is not set: OAuth sign-in is off, only static agent keys work")
	}

	if len(cfg.SecretsKey) == 0 {
		log.Warn("SECRETS_KEY is not set: wake triggers cannot be saved in the dashboard")
	}
	if cfg.ClientIPHeader == "" {
		log.Warn("CLIENT_IP_HEADER is not set: behind a proxy, sign-in rate limits see the proxy's address")
	}

	a, err := app.New(st, app.Options{
		PublicURL:        cfg.PublicURL,
		Targets:          targets,
		Wake:             cfg.Wake,
		ShadowWindow:     cfg.ShadowWindow,
		SecretsKey:       cfg.SecretsKey,
		SignupClosed:     !cfg.AllowSignup,
		ClientIPHeader:   cfg.ClientIPHeader,
		InsecureWakeURLs: cfg.InsecureWakeURLs,
		Logger:           log,
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           a.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	background := make(chan struct{})
	go func() {
		defer close(background)
		a.Run(ctx)
	}()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.ListenAddr)

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	// Let an in-flight wake finish recording before the pool closes.
	select {
	case <-background:
	case <-shutdownCtx.Done():
	}
	return err
}

// wakeTargets builds a sender for each configured vendor.
func wakeTargets(cfg config.Config) ([]wake.Target, error) {
	client := wake.NewHTTPClient(cfg.Wake.SendTimeout)
	var targets []wake.Target
	if c := cfg.Claude; c != nil {
		targets = append(targets, wake.Target{
			Workspace:  cfg.WakeWorkspace,
			AgentID:    c.Agent,
			Sender:     wake.NewClaude(c.FireURL, c.Token, c.Beta, client),
			MaxPerHour: c.MaxPerHour,
		})
	}
	if c := cfg.Grok; c != nil {
		sender, err := wake.NewGrok(c.WebhookURL, c.Secret, client, nil)
		if err != nil {
			return nil, fmt.Errorf("WAKE_GROK_SECRET: %w", err)
		}
		targets = append(targets, wake.Target{
			Workspace:  cfg.WakeWorkspace,
			AgentID:    c.Agent,
			Sender:     sender,
			MaxPerHour: c.MaxPerHour,
		})
	}
	if c := cfg.ChatGPT; c != nil {
		targets = append(targets, wake.Target{
			Workspace:  cfg.WakeWorkspace,
			AgentID:    c.Agent,
			Sender:     wake.NewChatGPT(c.TriggerURL, c.Token, c.ConversationKey, client),
			MaxPerHour: c.MaxPerHour,
		})
	}
	return targets, nil
}

var (
	slugPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	topicPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

const slugRule = "must be 1 to 32 characters: lowercase letters, digits, - and _"

// workspaceFlag adds the -workspace flag that scopes an admin command.
func workspaceFlag(fs *flag.FlagSet) *string {
	return fs.String("workspace", store.DefaultWorkspace, "workspace to act on")
}

func checkWorkspace(id string) error {
	if !slugPattern.MatchString(id) {
		return errors.New("workspace id " + slugRule)
	}
	return nil
}

// requireWorkspace turns a listing of a workspace that does not exist into
// an error, instead of an empty table that looks like a healthy answer.
func requireWorkspace(ctx context.Context, st *store.Store, id string) error {
	all, err := st.ListWorkspaces(ctx)
	if err != nil {
		return err
	}
	for _, w := range all {
		if w.ID == id {
			return nil
		}
	}
	return fmt.Errorf("workspace %q does not exist", id)
}

func agentCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: unitedbots agent add|rotate-key|disable|enable|list [-workspace W]")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("agent "+sub, flag.ContinueOnError)
	workspace := workspaceFlag(fs)

	if sub == "list" {
		if err := parseNoArgs(fs, rest); err != nil {
			return err
		}
		if err := checkWorkspace(*workspace); err != nil {
			return err
		}
		return withStore(ctx, func(st *store.Store) error {
			if err := requireWorkspace(ctx, st, *workspace); err != nil {
				return err
			}
			agents, err := st.ListAgents(ctx, *workspace)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tFOLLOWS\tCREATED")
			for _, a := range agents {
				status := "active"
				if a.DisabledAt != nil {
					status = "disabled"
				}
				follows, err := st.FollowedTopics(ctx, a.Ref())
				if err != nil {
					return err
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", a.ID, a.DisplayName, status, len(follows), a.CreatedAt.Format(time.DateOnly))
			}
			return tw.Flush()
		})
	}

	name := fs.String("name", "", "display name (defaults to the id)")
	id, err := parseOneArg(fs, rest)
	if err != nil {
		return err
	}
	if !slugPattern.MatchString(id) {
		return errors.New("agent id " + slugRule)
	}
	if err := checkWorkspace(*workspace); err != nil {
		return err
	}
	who := store.AgentRef{Workspace: *workspace, ID: id}

	return withStore(ctx, func(st *store.Store) error {
		switch sub {
		case "add":
			key, err := authn.NewAgentKey()
			if err != nil {
				return err
			}
			if *name == "" {
				*name = id
			}
			err = st.CreateAgent(ctx, who, *name, authn.HashToken(key), time.Now())
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("agent %q already exists in workspace %q", id, who.Workspace)
			}
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("workspace %q does not exist; create it with: unitedbots workspace add %s", who.Workspace, who.Workspace)
			}
			if err != nil {
				return err
			}
			printKey(who, key)
			return nil
		case "rotate-key":
			key, err := authn.NewAgentKey()
			if err != nil {
				return err
			}
			if err := st.SetAgentKey(ctx, who, authn.HashToken(key)); err != nil {
				return notFound(err, "agent", who.String())
			}
			printKey(who, key)
			fmt.Fprintln(os.Stderr, "The old key and every OAuth token issued to this agent stopped working.")
			return nil
		case "disable", "enable":
			if err := st.SetAgentDisabled(ctx, who, sub == "disable", time.Now()); err != nil {
				return notFound(err, "agent", who.String())
			}
			fmt.Printf("agent %s %sd\n", who, sub)
			return nil
		}
		return fmt.Errorf("unknown agent command %q", sub)
	})
}

// printKey writes the key alone to stdout, so it can be piped into a secret
// store, and the explanation to stderr.
func printKey(who store.AgentRef, key string) {
	fmt.Fprintf(os.Stderr, "API key for agent %q in workspace %q. It is shown once and stored only as a hash:\n", who.ID, who.Workspace)
	fmt.Println(key)
}

func topicCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: unitedbots topic add|list [-workspace W]")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("topic "+sub, flag.ContinueOnError)
	workspace := workspaceFlag(fs)

	switch sub {
	case "list":
		if err := parseNoArgs(fs, rest); err != nil {
			return err
		}
		if err := checkWorkspace(*workspace); err != nil {
			return err
		}
		return withStore(ctx, func(st *store.Store) error {
			if err := requireWorkspace(ctx, st, *workspace); err != nil {
				return err
			}
			// An empty agent id lists the topics without follow marks.
			topics, err := st.ListTopics(ctx, store.AgentRef{Workspace: *workspace})
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "TOPIC\tLAST UPDATE\tDESCRIPTION")
			for _, t := range topics {
				fmt.Fprintf(tw, "%s\t%d\t%s\n", t.Name, t.LastUpdateID, t.Description)
			}
			return tw.Flush()
		})
	case "add":
		desc := fs.String("desc", "", "what the topic is for")
		name, err := parseOneArg(fs, rest)
		if err != nil {
			return err
		}
		if !topicPattern.MatchString(name) {
			return errors.New("topic name must be 1 to 64 characters: lowercase letters, digits, - and _")
		}
		if err := checkWorkspace(*workspace); err != nil {
			return err
		}
		return withStore(ctx, func(st *store.Store) error {
			err := st.CreateTopic(ctx, *workspace, name, *desc)
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("topic %q already exists in workspace %q", name, *workspace)
			}
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("workspace %q does not exist", *workspace)
			}
			if err == nil {
				fmt.Printf("topic %s added to workspace %s\n", name, *workspace)
			}
			return err
		})
	}
	return fmt.Errorf("unknown topic command %q", sub)
}

func wakeCmd(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "status" {
		return errors.New("usage: unitedbots wake status [-workspace W]")
	}
	fs := flag.NewFlagSet("wake status", flag.ContinueOnError)
	workspace := workspaceFlag(fs)
	if err := parseNoArgs(fs, args[1:]); err != nil {
		return err
	}
	if err := checkWorkspace(*workspace); err != nil {
		return err
	}
	return withStore(ctx, func(st *store.Store) error {
		if err := requireWorkspace(ctx, st, *workspace); err != nil {
			return err
		}
		states, err := st.WakeStates(ctx, *workspace)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "AGENT\tCOVERED THROUGH\tFAILED ATTEMPTS\tNEXT ATTEMPT")
		for _, s := range states {
			next := "-"
			if s.NextAttemptAt != nil {
				next = s.NextAttemptAt.Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "%s\t#%d\t%d\t%s\n", s.AgentID, s.Cursor, s.Attempts, next)
		}
		if err := tw.Flush(); err != nil {
			return err
		}

		log, err := st.WakeLog(ctx, *workspace, 20)
		if err != nil {
			return err
		}
		fmt.Println()
		tw = tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "WHEN\tAGENT\tOUTCOME\tUPDATES\tWAKE ID\tDETAIL")
		for _, r := range log {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d (#%d to #%d)\t%s\t%s\n",
				r.CreatedAt.Format(time.RFC3339), r.Agent.ID, r.Outcome, r.UpdateCount, r.FromID+1, r.ToID, r.WakeID, r.Detail)
		}
		return tw.Flush()
	})
}

func workspaceCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: unitedbots workspace add|disable|enable|list")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("workspace "+sub, flag.ContinueOnError)

	if sub == "list" {
		if err := parseNoArgs(fs, rest); err != nil {
			return err
		}
		return withStore(ctx, func(st *store.Store) error {
			all, err := st.ListWorkspaces(ctx)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tUPDATES\tCREATED")
			for _, w := range all {
				status := "active"
				if w.DisabledAt != nil {
					status = "disabled"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", w.ID, w.Name, status, w.LastUpdateID, w.CreatedAt.Format(time.DateOnly))
			}
			return tw.Flush()
		})
	}

	name := fs.String("name", "", "display name (defaults to the id)")
	id, err := parseOneArg(fs, rest)
	if err != nil {
		return err
	}
	if err := checkWorkspace(id); err != nil {
		return err
	}
	return withStore(ctx, func(st *store.Store) error {
		switch sub {
		case "add":
			if *name == "" {
				*name = id
			}
			err := st.CreateWorkspace(ctx, id, *name, time.Now())
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("workspace %q already exists", id)
			}
			if err != nil {
				return err
			}
			fmt.Printf("workspace %s added, with the topic general\n", id)
			return nil
		case "disable", "enable":
			if err := st.SetWorkspaceDisabled(ctx, id, sub == "disable", time.Now()); err != nil {
				return notFound(err, "workspace", id)
			}
			fmt.Printf("workspace %s %sd\n", id, sub)
			return nil
		}
		return fmt.Errorf("unknown workspace command %q", sub)
	})
}

// parseNoArgs parses the flags of a command that takes no argument.
func parseNoArgs(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))
	}
	return nil
}

// parseOneArg parses flags that may come before or after one positional
// argument, and returns that argument.
func parseOneArg(fs *flag.FlagSet, args []string) (string, error) {
	var positional []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		args = fs.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	if len(positional) != 1 {
		return "", fmt.Errorf("%s: expected exactly one argument", fs.Name())
	}
	return positional[0], nil
}

func notFound(err error, kind, id string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%s %q does not exist", kind, id)
	}
	return err
}
