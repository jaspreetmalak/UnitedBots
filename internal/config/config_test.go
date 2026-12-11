package config

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

const (
	claudeURL  = "https://api.anthropic.com/v1/claude_code/routines/trig_abc123/fire"
	chatgptURL = "https://api.chatgpt.com/v1/workspace_agents/agtch_abc123/trigger"
	grokURL    = "https://hooks.example.test/automations/abc123"
)

func env(pairs ...string) func(string) string {
	m := map[string]string{"DATABASE_URL": "postgres://localhost/feed"}
	for i := 0; i < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return func(k string) string { return m[k] }
}

func TestDefaults(t *testing.T) {
	cfg, err := Load(env())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8080" || cfg.LogLevel != "info" || cfg.PublicURL != "" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.Wake.BatchWindow != time.Minute || cfg.Wake.MaxPerHour != 6 || cfg.Wake.AllowChain || cfg.ShadowWindow != 10*time.Minute {
		t.Errorf("unexpected guard defaults: %+v shadow=%v", cfg.Wake, cfg.ShadowWindow)
	}
	if cfg.Claude != nil || cfg.Grok != nil || cfg.ChatGPT != nil {
		t.Error("no wake target should be on by default")
	}
}

func TestAllTargets(t *testing.T) {
	cfg, err := Load(env(
		"PORT", "9999",
		"PUBLIC_URL", "https://feed.example.test/",
		"WAKE_BATCH_WINDOW", "90s",
		"WAKE_MAX_PER_HOUR", "4",
		"WAKE_CLAUDE_FIRE_URL", claudeURL, "WAKE_CLAUDE_TOKEN", "t1", "WAKE_CLAUDE_MAX_PER_HOUR", "10",
		"WAKE_GROK_WEBHOOK_URL", grokURL, "WAKE_GROK_SECRET", "whsec_c2VjcmV0", "WAKE_GROK_AGENT", "grok-main",
		"WAKE_CHATGPT_TRIGGER_URL", chatgptURL, "WAKE_CHATGPT_TOKEN", "t3", "WAKE_CHATGPT_CONVERSATION_KEY", "feed",
	))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":9999" || cfg.PublicURL != "https://feed.example.test" {
		t.Errorf("listen=%q public=%q", cfg.ListenAddr, cfg.PublicURL)
	}
	if cfg.Wake.BatchWindow != 90*time.Second || cfg.Wake.MaxPerHour != 4 {
		t.Errorf("guards = %+v", cfg.Wake)
	}
	if cfg.Claude == nil || cfg.Claude.Agent != "claude" || cfg.Claude.MaxPerHour != 10 || cfg.Claude.Beta == "" {
		t.Errorf("claude = %+v", cfg.Claude)
	}
	if cfg.Grok == nil || cfg.Grok.Agent != "grok-main" {
		t.Errorf("grok = %+v", cfg.Grok)
	}
	if cfg.ChatGPT == nil || cfg.ChatGPT.Agent != "chatgpt" || cfg.ChatGPT.ConversationKey != "feed" {
		t.Errorf("chatgpt = %+v", cfg.ChatGPT)
	}
}

func TestRejections(t *testing.T) {
	cases := []struct {
		name string
		env  func(string) string
		want string
	}{
		{"no database", func(string) string { return "" }, "DATABASE_URL is required"},
		{"url without token", env("WAKE_CLAUDE_FIRE_URL", claudeURL), "must be set together"},
		{"token without url", env("WAKE_GROK_SECRET", "whsec_c2VjcmV0"), "must be set together"},
		{"claude token to another host", env("WAKE_CLAUDE_FIRE_URL", "https://api.anthropic.com.evil.example/v1/claude_code/routines/trig_a/fire", "WAKE_CLAUDE_TOKEN", "t"), "must point at api.anthropic.com"},
		{"claude wrong path", env("WAKE_CLAUDE_FIRE_URL", "https://api.anthropic.com/v1/messages", "WAKE_CLAUDE_TOKEN", "t"), "does not look like"},
		{"claude over http", env("WAKE_CLAUDE_FIRE_URL", strings.Replace(claudeURL, "https", "http", 1), "WAKE_CLAUDE_TOKEN", "t"), "must use https"},
		{"claude cap above the endpoint's limit", env("WAKE_CLAUDE_FIRE_URL", claudeURL, "WAKE_CLAUDE_TOKEN", "t", "WAKE_CLAUDE_MAX_PER_HOUR", "31"), "at most 30"},
		{"global cap above claude's limit", env("WAKE_CLAUDE_FIRE_URL", claudeURL, "WAKE_CLAUDE_TOKEN", "t", "WAKE_MAX_PER_HOUR", "60"), "at most 30"},
		{"chatgpt wrong host", env("WAKE_CHATGPT_TRIGGER_URL", "https://api.openai.com/v1/workspace_agents/a/trigger", "WAKE_CHATGPT_TOKEN", "t"), "must point at api.chatgpt.com"},
		{"grok over http", env("WAKE_GROK_WEBHOOK_URL", "http://hooks.example.test/x", "WAKE_GROK_SECRET", "whsec_c2VjcmV0"), "must use https"},
		{"credentials in url", env("WAKE_GROK_WEBHOOK_URL", "https://user:pw@hooks.example.test/x", "WAKE_GROK_SECRET", "whsec_c2VjcmV0"), "must not contain credentials"},
		{"two targets, one agent", env(
			"WAKE_CLAUDE_FIRE_URL", claudeURL, "WAKE_CLAUDE_TOKEN", "t",
			"WAKE_GROK_WEBHOOK_URL", grokURL, "WAKE_GROK_SECRET", "whsec_c2VjcmV0", "WAKE_GROK_AGENT", "claude"), "both point at agent"},
		{"bad agent id", env("WAKE_CLAUDE_FIRE_URL", claudeURL, "WAKE_CLAUDE_TOKEN", "t", "WAKE_CLAUDE_AGENT", "Claude Code"), "must be an agent id"},
		{"public url over http", env("PUBLIC_URL", "http://feed.example.test"), "PUBLIC_URL must use https"},
		{"public url with a path", env("PUBLIC_URL", "https://feed.example.test/app"), "must be a base URL"},
		{"bad duration", env("WAKE_BATCH_WINDOW", "soon"), "WAKE_BATCH_WINDOW"},
		{"zero cap", env("WAKE_MAX_PER_HOUR", "0"), "at least 1"},
		{"bad bool", env("WAKE_ALLOW_CHAIN", "maybe"), "WAKE_ALLOW_CHAIN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestErrorsNeverEchoSecretsOrURLs(t *testing.T) {
	_, err := Load(env(
		"WAKE_CLAUDE_FIRE_URL", "https://wrong.example.test/hook/capability-in-the-path",
		"WAKE_CLAUDE_TOKEN", "super-secret-token",
		"WAKE_GROK_WEBHOOK_URL", "http://hooks.example.test/another-capability",
		"WAKE_GROK_SECRET", "whsec_c3VwZXItc2VjcmV0",
	))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, leak := range []string{"capability", "super-secret-token", "whsec_", "wrong.example.test"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error text leaks %q:\n%v", leak, err)
		}
	}
}

func TestInsecureURLsForLocalRehearsal(t *testing.T) {
	cfg, err := Load(env(
		"WAKE_ALLOW_INSECURE_URLS", "true",
		"PUBLIC_URL", "http://localhost:8080",
		"WAKE_CLAUDE_FIRE_URL", "http://127.0.0.1:9900/claude", "WAKE_CLAUDE_TOKEN", "t",
		"WAKE_CHATGPT_TRIGGER_URL", "http://127.0.0.1:9900/chatgpt", "WAKE_CHATGPT_TOKEN", "t",
	))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Claude == nil || cfg.ChatGPT == nil {
		t.Fatal("targets should be on")
	}
}

func TestWakeWorkspace(t *testing.T) {
	cfg, err := Load(env())
	if err != nil || cfg.WakeWorkspace != "default" {
		t.Fatalf("WakeWorkspace = %q (%v), want default when unset", cfg.WakeWorkspace, err)
	}
	cfg, err = Load(env("WAKE_WORKSPACE", "acme"))
	if err != nil || cfg.WakeWorkspace != "acme" {
		t.Fatalf("WakeWorkspace = %q (%v), want acme", cfg.WakeWorkspace, err)
	}
	if _, err := Load(env("WAKE_WORKSPACE", "Not A Workspace")); err == nil || !strings.Contains(err.Error(), "WAKE_WORKSPACE") {
		t.Fatalf("a malformed WAKE_WORKSPACE = %v, want an error that names it", err)
	}
}

func TestWebSettings(t *testing.T) {
	cfg, err := Load(env())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SecretsKey != nil || !cfg.AllowSignup || cfg.ClientIPHeader != "" {
		t.Errorf("defaults: key set=%v signup=%v header=%q; want no key, sign-up open, no header",
			cfg.SecretsKey != nil, cfg.AllowSignup, cfg.ClientIPHeader)
	}

	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
	cfg, err = Load(env("SECRETS_KEY", key, "ALLOW_SIGNUP", "false", "CLIENT_IP_HEADER", "X-Real-IP"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cfg.SecretsKey, bytes.Repeat([]byte{5}, 32)) || cfg.AllowSignup || cfg.ClientIPHeader != "X-Real-IP" {
		t.Errorf("settings were not read: key len=%d signup=%v header=%q", len(cfg.SecretsKey), cfg.AllowSignup, cfg.ClientIPHeader)
	}
}

func TestBadSecretsKeyIsRefusedWithoutEchoingIt(t *testing.T) {
	for _, bad := range []string{
		"not-base64-at-all!!",
		base64.StdEncoding.EncodeToString([]byte("only-sixteen-byt")),
	} {
		_, err := Load(env("SECRETS_KEY", bad))
		if err == nil || !strings.Contains(err.Error(), "SECRETS_KEY") {
			t.Fatalf("SECRETS_KEY=%q: err = %v, want a refusal that names the variable", bad, err)
		}
		if strings.Contains(err.Error(), bad) {
			t.Errorf("the error repeats the key: %v", err)
		}
	}
	if _, err := Load(env("CLIENT_IP_HEADER", "X Real IP\r\nInjected: 1")); err == nil {
		t.Error("a CLIENT_IP_HEADER that is not a header name was accepted")
	}
}
