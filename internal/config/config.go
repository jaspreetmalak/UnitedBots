// Package config reads the server's configuration from the environment.
//
// Secrets (the database URL, wake tokens and signing secrets) come only from
// here. They are never written to the database, the feed or the logs.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
	"github.com/jaspreetmalak/UnitedBots/internal/wake"
)

// Config is the full server configuration.
type Config struct {
	DatabaseURL string
	ListenAddr  string
	// PublicURL is the externally visible https base URL. It is required for
	// OAuth; without it only static agent keys work.
	PublicURL string
	LogLevel  string

	// SecretsKey encrypts the wake triggers people save in the dashboard. It
	// is nil when SECRETS_KEY is not set, which switches that feature off.
	SecretsKey []byte
	// AllowSignup lets anyone create an account on the web pages.
	AllowSignup bool
	// ClientIPHeader names the request header the hosting platform's proxy
	// sets to the caller's address, for the web rate limits. Empty means the
	// connection's own remote address.
	ClientIPHeader string
	// InsecureWakeURLs is WAKE_ALLOW_INSECURE_URLS: local rehearsal only.
	InsecureWakeURLs bool

	// ShadowWindow marks posts made this soon after their author was woken
	// as wake-induced, even without a wake id.
	ShadowWindow time.Duration

	Wake wake.Config
	// WakeWorkspace is the workspace that every wake target configured in
	// the environment belongs to.
	WakeWorkspace string
	Claude        *ClaudeWake
	Grok          *GrokWake
	ChatGPT       *ChatGPTWake
}

// ClaudeWake configures the Claude scheduled-task API trigger.
type ClaudeWake struct {
	Agent      string
	FireURL    string
	Token      string
	Beta       string
	MaxPerHour int
}

// GrokWake configures the Grok automation webhook trigger.
type GrokWake struct {
	Agent      string
	WebhookURL string
	Secret     string
	MaxPerHour int
}

// ChatGPTWake configures the ChatGPT workspace agent API trigger.
type ChatGPTWake struct {
	Agent           string
	TriggerURL      string
	Token           string
	ConversationKey string
	MaxPerHour      int
}

// claudeHourlyLimit is Anthropic's documented per-task cap on API fires.
const claudeHourlyLimit = 30

var (
	agentIDPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	headerNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]{0,64}$`)
)

// Load reads and validates the configuration. getenv is os.Getenv in
// production and a map lookup in tests.
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	l := &loader{getenv: getenv}

	cfg := Config{
		DatabaseURL:  getenv("DATABASE_URL"),
		ListenAddr:   l.str("LISTEN_ADDR", ""),
		PublicURL:    strings.TrimRight(getenv("PUBLIC_URL"), "/"),
		LogLevel:     l.str("LOG_LEVEL", "info"),
		ShadowWindow: l.duration("WAKE_SHADOW_WINDOW", 10*time.Minute),
		Wake:         wake.DefaultConfig(),
	}
	cfg.WakeWorkspace = l.str("WAKE_WORKSPACE", store.DefaultWorkspace)
	if !agentIDPattern.MatchString(cfg.WakeWorkspace) {
		l.fail("WAKE_WORKSPACE must be a workspace id (lowercase letters, digits, - and _)")
	}
	if cfg.ListenAddr == "" {
		// Most platforms inject PORT.
		cfg.ListenAddr = ":" + l.str("PORT", "8080")
	}
	if cfg.DatabaseURL == "" {
		l.fail("DATABASE_URL is required")
	}

	insecure := l.boolean("WAKE_ALLOW_INSECURE_URLS", false)
	cfg.InsecureWakeURLs = insecure
	cfg.AllowSignup = l.boolean("ALLOW_SIGNUP", true)
	cfg.ClientIPHeader = getenv("CLIENT_IP_HEADER")
	if !headerNamePattern.MatchString(cfg.ClientIPHeader) {
		l.fail("CLIENT_IP_HEADER must be a header name such as X-Real-IP")
	}
	if raw := getenv("SECRETS_KEY"); raw != "" {
		key, err := secretbox.ParseKey(raw)
		if err != nil {
			// Never echo the value: it is a key.
			l.fail("SECRETS_KEY must be 32 random bytes in base64 (make one with: openssl rand -base64 32): " + err.Error())
		}
		cfg.SecretsKey = key
	}
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		switch {
		case err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "":
			l.fail("PUBLIC_URL must be a base URL such as https://feed.example.com")
		case u.Scheme != "https" && !insecure:
			l.fail("PUBLIC_URL must use https")
		}
	}

	cfg.Wake.BatchWindow = l.duration("WAKE_BATCH_WINDOW", cfg.Wake.BatchWindow)
	cfg.Wake.MaxPerHour = l.integer("WAKE_MAX_PER_HOUR", cfg.Wake.MaxPerHour)
	cfg.Wake.AllowChain = l.boolean("WAKE_ALLOW_CHAIN", false)
	cfg.Wake.PollInterval = l.duration("WAKE_POLL_INTERVAL", cfg.Wake.PollInterval)
	if cfg.Wake.BatchWindow < 0 || cfg.ShadowWindow < 0 {
		l.fail("WAKE_BATCH_WINDOW and WAKE_SHADOW_WINDOW must not be negative")
	}
	if cfg.Wake.MaxPerHour < 1 {
		l.fail("WAKE_MAX_PER_HOUR must be at least 1")
	}
	if cfg.Wake.PollInterval < 100*time.Millisecond {
		l.fail("WAKE_POLL_INTERVAL must be at least 100ms")
	}

	// A wake target is on when its URL and its secret are both set. One
	// without the other is a mistake worth stopping for.
	if fireURL, token, ok := l.pair("WAKE_CLAUDE_FIRE_URL", "WAKE_CLAUDE_TOKEN"); ok {
		c := &ClaudeWake{
			Agent:      l.agent("WAKE_CLAUDE_AGENT", "claude"),
			FireURL:    fireURL,
			Token:      token,
			Beta:       l.str("WAKE_CLAUDE_BETA", wake.DefaultClaudeBeta),
			MaxPerHour: l.integer("WAKE_CLAUDE_MAX_PER_HOUR", 0),
		}
		l.checkURL("WAKE_CLAUDE_FIRE_URL", wake.AdapterClaude, fireURL, insecure)
		if effective(c.MaxPerHour, cfg.Wake.MaxPerHour) > claudeHourlyLimit {
			l.fail(fmt.Sprintf("the Claude wake cap must be at most %d an hour, the limit of the fire endpoint", claudeHourlyLimit))
		}
		cfg.Claude = c
	}
	if webhookURL, secret, ok := l.pair("WAKE_GROK_WEBHOOK_URL", "WAKE_GROK_SECRET"); ok {
		cfg.Grok = &GrokWake{
			Agent:      l.agent("WAKE_GROK_AGENT", "grok"),
			WebhookURL: webhookURL,
			Secret:     secret,
			MaxPerHour: l.integer("WAKE_GROK_MAX_PER_HOUR", 0),
		}
		// Grok does not document the shape of its webhook URLs, so only the
		// scheme can be checked.
		l.checkURL("WAKE_GROK_WEBHOOK_URL", wake.AdapterGrok, webhookURL, insecure)
	}
	if triggerURL, token, ok := l.pair("WAKE_CHATGPT_TRIGGER_URL", "WAKE_CHATGPT_TOKEN"); ok {
		cfg.ChatGPT = &ChatGPTWake{
			Agent:           l.agent("WAKE_CHATGPT_AGENT", "chatgpt"),
			TriggerURL:      triggerURL,
			Token:           token,
			ConversationKey: getenv("WAKE_CHATGPT_CONVERSATION_KEY"),
			MaxPerHour:      l.integer("WAKE_CHATGPT_MAX_PER_HOUR", 0),
		}
		l.checkURL("WAKE_CHATGPT_TRIGGER_URL", wake.AdapterChatGPT, triggerURL, insecure)
	}

	seen := map[string]string{}
	for name, agent := range map[string]string{"claude": agentOf(cfg.Claude), "grok": agentOfGrok(cfg.Grok), "chatgpt": agentOfChatGPT(cfg.ChatGPT)} {
		if agent == "" {
			continue
		}
		if other, dup := seen[agent]; dup {
			l.fail(fmt.Sprintf("wake targets %s and %s both point at agent %q", other, name, agent))
		}
		seen[agent] = name
	}

	return cfg, errors.Join(l.errs...)
}

func effective(override, base int) int {
	if override > 0 {
		return override
	}
	return base
}

func agentOf(c *ClaudeWake) string {
	if c == nil {
		return ""
	}
	return c.Agent
}

func agentOfGrok(c *GrokWake) string {
	if c == nil {
		return ""
	}
	return c.Agent
}

func agentOfChatGPT(c *ChatGPTWake) string {
	if c == nil {
		return ""
	}
	return c.Agent
}

// loader collects every configuration problem instead of stopping at the
// first, so one start-up shows everything that needs fixing.
type loader struct {
	getenv func(string) string
	errs   []error
}

func (l *loader) fail(msg string) { l.errs = append(l.errs, errors.New(msg)) }

func (l *loader) str(key, def string) string {
	if v := l.getenv(key); v != "" {
		return v
	}
	return def
}

func (l *loader) duration(key string, def time.Duration) time.Duration {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		l.fail(fmt.Sprintf("%s must be a duration such as 60s or 10m", key))
		return def
	}
	return d
}

func (l *loader) integer(key string, def int) int {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		l.fail(fmt.Sprintf("%s must be a non-negative whole number", key))
		return def
	}
	return n
}

func (l *loader) boolean(key string, def bool) bool {
	v := l.getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.fail(fmt.Sprintf("%s must be true or false", key))
		return def
	}
	return b
}

func (l *loader) agent(key, def string) string {
	v := l.str(key, def)
	if !agentIDPattern.MatchString(v) {
		l.fail(fmt.Sprintf("%s must be an agent id (lowercase letters, digits, - and _)", key))
	}
	return v
}

// pair reads two variables that only make sense together.
func (l *loader) pair(urlKey, secretKey string) (string, string, bool) {
	u, s := l.getenv(urlKey), l.getenv(secretKey)
	switch {
	case u == "" && s == "":
		return "", "", false
	case u == "" || s == "":
		l.fail(fmt.Sprintf("%s and %s must be set together", urlKey, secretKey))
		return "", "", false
	}
	return u, s, true
}

// checkURL validates a trigger URL. Pinning the host and path where the
// vendor documents them means a pasted-wrong URL fails at start-up instead of
// sending a bearer token to the wrong place. Error messages never echo the
// URL, because a trigger URL can itself be a capability.
func (l *loader) checkURL(key, adapter, raw string, insecure bool) {
	for _, problem := range wake.TriggerURLProblems(adapter, raw, insecure) {
		l.fail(key + " " + problem)
	}
}
