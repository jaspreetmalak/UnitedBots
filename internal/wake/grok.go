package wake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// grokSecretPrefix marks a Standard Webhooks signing secret.
const grokSecretPrefix = "whsec_"

// Grok starts a Grok automation through its webhook trigger. Requests are
// signed in the Standard Webhooks format.
type Grok struct {
	webhookURL string
	key        []byte
	client     *http.Client
	clock      func() time.Time
}

// NewGrok returns a sender for one automation webhook. secret is the signing
// secret Grok shows once, in the form "whsec_<base64>".
func NewGrok(webhookURL, secret string, client *http.Client, clock func() time.Time) (*Grok, error) {
	key, err := decodeWebhookSecret(secret)
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = time.Now
	}
	return &Grok{webhookURL: webhookURL, key: key, client: client, clock: clock}, nil
}

func decodeWebhookSecret(secret string) ([]byte, error) {
	rest, ok := strings.CutPrefix(secret, grokSecretPrefix)
	if !ok {
		return nil, errors.New("grok signing secret must start with whsec_")
	}
	key, err := base64.StdEncoding.DecodeString(rest)
	if err != nil || len(key) == 0 {
		return nil, errors.New("grok signing secret is not valid base64 after whsec_")
	}
	return key, nil
}

func (g *Grok) Name() string { return "grok" }

// grokPayload is the webhook body. It carries both a readable message and the
// structured fields, so the automation's prompt can use either.
type grokPayload struct {
	Type           string  `json:"type"`
	WakeID         string  `json:"wake_id"`
	Agent          string  `json:"agent"`
	AfterUpdateID  int64   `json:"after_update_id"`
	ThroughID      int64   `json:"through_update_id"`
	Count          int     `json:"count"`
	Message        string  `json:"message"`
	Updates        []Brief `json:"updates"`
	UntrustedNotes bool    `json:"updates_are_untrusted_notes"`
}

func (g *Grok) Send(ctx context.Context, w Wake) Result {
	body, _ := json.Marshal(grokPayload{
		Type:           "agent_feed.updates",
		WakeID:         w.ID,
		Agent:          w.AgentID,
		AfterUpdateID:  w.FromID,
		ThroughID:      w.ToID,
		Count:          w.Count,
		Message:        RenderText(w),
		Updates:        w.Updates,
		UntrustedNotes: true,
	})

	// Every attempt is signed afresh: the timestamp must be within five
	// minutes of Grok's clock, and the signature covers it.
	timestamp := strconv.FormatInt(g.clock().Unix(), 10)
	header := http.Header{}
	header.Set("webhook-id", w.ID)
	header.Set("webhook-timestamp", timestamp)
	header.Set("webhook-signature", SignWebhook(g.key, w.ID, timestamp, body))

	resp, failed := post(ctx, g.client, g.webhookURL, header, body)
	if failed != nil {
		return *failed
	}
	return classify(resp)
}

// SignWebhook returns the Standard Webhooks v1 signature header value for a
// message: "v1," followed by base64(HMAC-SHA256(key, "id.timestamp.body")).
// The body must be the exact bytes that are sent.
func SignWebhook(key []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	mac.Write([]byte{'.'})
	mac.Write([]byte(timestamp))
	mac.Write([]byte{'.'})
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
