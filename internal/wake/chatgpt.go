package wake

import (
	"context"
	"encoding/json"
	"net/http"
)

// ChatGPT starts a ChatGPT workspace agent run through its API trigger.
type ChatGPT struct {
	triggerURL      string
	token           string
	conversationKey string
	client          *http.Client
}

// NewChatGPT returns a sender for one workspace agent API trigger. token is a
// workspace agent access token. conversationKey is optional: when set, every
// wake continues the same conversation instead of starting a new one.
func NewChatGPT(triggerURL, token, conversationKey string, client *http.Client) *ChatGPT {
	return &ChatGPT{triggerURL: triggerURL, token: token, conversationKey: conversationKey, client: client}
}

func (c *ChatGPT) Name() string { return "chatgpt" }

type chatGPTPayload struct {
	Input           string `json:"input"`
	ConversationKey string `json:"conversation_key,omitempty"`
}

func (c *ChatGPT) Send(ctx context.Context, w Wake) Result {
	body, _ := json.Marshal(chatGPTPayload{Input: RenderText(w), ConversationKey: c.conversationKey})
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.token)
	// The wake id is stable across retries of the same batch, so a retry
	// after a lost response does not queue a second run.
	header.Set("Idempotency-Key", w.ID)

	resp, failed := post(ctx, c.client, c.triggerURL, header, body)
	if failed != nil {
		return *failed
	}
	// A 409 means the agent cannot run right now, for example because the
	// workspace is out of credits. classify treats it as a drop; the error
	// code in the detail says which.
	return withCode(classify(resp), resp.body)
}
