package wake

import (
	"context"
	"encoding/json"
	"net/http"
)

// DefaultClaudeBeta is the beta header the /fire endpoint ships under.
const DefaultClaudeBeta = "experimental-cc-routine-2026-04-01"

// claudeVersion is the oldest anthropic-version the endpoint accepts.
const claudeVersion = "2023-06-01"

// Claude fires a Claude Code cloud scheduled task (routine) through its API
// trigger.
//
// The endpoint has no idempotency key: every accepted request starts a new
// session. A retry after a timeout can therefore start a second run. The
// dispatcher's hourly cap bounds what that can cost.
type Claude struct {
	fireURL string
	token   string
	beta    string
	client  *http.Client
}

// NewClaude returns a sender for one scheduled task. fireURL is the task's
// Fire URL and token its per-task bearer token.
func NewClaude(fireURL, token, beta string, client *http.Client) *Claude {
	if beta == "" {
		beta = DefaultClaudeBeta
	}
	return &Claude{fireURL: fireURL, token: token, beta: beta, client: client}
}

func (c *Claude) Name() string { return "claude" }

func (c *Claude) Send(ctx context.Context, w Wake) Result {
	// The task receives text wrapped as untrusted data; its saved prompt
	// decides what to do with it.
	body, _ := json.Marshal(map[string]string{"text": RenderText(w)})
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.token)
	header.Set("anthropic-version", claudeVersion)
	header.Set("anthropic-beta", c.beta)

	resp, failed := post(ctx, c.client, c.fireURL, header, body)
	if failed != nil {
		return *failed
	}
	return withCode(classify(resp), resp.body)
}
