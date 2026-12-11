// Command fakewake is a local stand-in for the three vendors' wake endpoints.
//
// It exists so the whole wake path can be rehearsed on a laptop without
// touching a real account: point the server's WAKE_*_URL variables at it (with
// WAKE_ALLOW_INSECURE_URLS=true) and watch the wakes arrive. It checks each
// request the way the real endpoint is documented to: bearer token and
// required headers for Claude and ChatGPT, the Standard Webhooks signature
// for Grok.
//
// It is a development tool. Do not deploy it.
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Local-only credentials. They are not secrets: they only have to match what
// the server is started with in the rehearsal (see README).
const (
	ClaudeToken  = "local-claude-token"
	ChatGPTToken = "local-chatgpt-token"
	GrokSecret   = "whsec_bG9jYWwtZ3Jvay1zaWduaW5nLXNlY3JldA=="
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9900", "address to listen on")
	fail := flag.Int("fail", 0, "answer every request with this HTTP status instead of accepting it")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/claude_code/routines/{id}/fire", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		var in struct {
			Text string `json:"text"`
		}
		switch {
		case r.Header.Get("Authorization") != "Bearer "+ClaudeToken:
			reject(w, "claude", http.StatusUnauthorized, "wrong bearer token")
		case r.Header.Get("anthropic-version") == "":
			reject(w, "claude", http.StatusBadRequest, "missing anthropic-version header")
		case json.Unmarshal(body, &in) != nil || len([]rune(in.Text)) > 65536:
			reject(w, "claude", http.StatusBadRequest, "body must be JSON with text of at most 65,536 characters")
		case *fail != 0:
			reject(w, "claude", *fail, "forced failure")
		default:
			accept("claude", in.Text)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"type":"routine_fire","claude_code_session_id":"session_local","claude_code_session_url":"http://localhost/session_local"}`)
		}
	})
	mux.HandleFunc("POST /v1/workspace_agents/{id}/trigger", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		var in struct {
			Input string `json:"input"`
		}
		switch {
		case r.Header.Get("Authorization") != "Bearer "+ChatGPTToken:
			reject(w, "chatgpt", http.StatusUnauthorized, "wrong bearer token")
		case json.Unmarshal(body, &in) != nil || in.Input == "":
			reject(w, "chatgpt", http.StatusBadRequest, "body must be JSON with a non-empty input")
		case *fail != 0:
			reject(w, "chatgpt", *fail, "forced failure")
		default:
			accept("chatgpt (Idempotency-Key "+r.Header.Get("Idempotency-Key")+")", in.Input)
			w.WriteHeader(http.StatusAccepted)
		}
	})
	mux.HandleFunc("POST /grok/webhook", func(w http.ResponseWriter, r *http.Request) {
		body := read(r)
		var in struct {
			Message string `json:"message"`
		}
		switch {
		case !verifyStandardWebhook(r.Header, body, time.Now()):
			reject(w, "grok", http.StatusUnauthorized, "signature did not verify")
		case json.Unmarshal(body, &in) != nil:
			reject(w, "grok", http.StatusBadRequest, "body must be JSON")
		case *fail != 0:
			reject(w, "grok", *fail, "forced failure")
		default:
			accept("grok (signature verified, webhook-id "+r.Header.Get("webhook-id")+")", in.Message)
			w.WriteHeader(http.StatusAccepted)
		}
	})

	log.Printf("fakewake listening on http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func read(r *http.Request) []byte {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	return body
}

func accept(who, text string) {
	log.Printf("WAKE accepted for %s\n    %s", who, strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n    "))
}

func reject(w http.ResponseWriter, who string, status int, why string) {
	log.Printf("WAKE rejected for %s: HTTP %d, %s", who, status, why)
	http.Error(w, why, status)
}

// verifyStandardWebhook checks a Standard Webhooks signature: HMAC-SHA256 over
// "id.timestamp.body" with the base64 key after "whsec_", and a timestamp
// within five minutes.
func verifyStandardWebhook(h http.Header, body []byte, now time.Time) bool {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(GrokSecret, "whsec_"))
	if err != nil {
		return false
	}
	id, ts := h.Get("webhook-id"), h.Get("webhook-timestamp")
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || id == "" {
		return false
	}
	if d := now.Sub(time.Unix(secs, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, entry := range strings.Fields(h.Get("webhook-signature")) {
		if sig, ok := strings.CutPrefix(entry, "v1,"); ok {
			if got, err := base64.StdEncoding.DecodeString(sig); err == nil && hmac.Equal(got, want) {
				return true
			}
		}
	}
	return false
}
