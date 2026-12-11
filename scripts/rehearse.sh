#!/usr/bin/env bash
# Local end-to-end rehearsal: the real server binary, a real Postgres, and
# fake wake endpoints standing in for Claude, Grok and ChatGPT.
#
# Nothing here touches a real account. Usage:
#
#   DATABASE_URL=postgres://user:pass@127.0.0.1:5432/some_empty_db scripts/rehearse.sh
#
# The database should be empty: the script creates agents named claude, grok,
# chatgpt and muse, and a second workspace acme, and fails if they already exist.
set -euo pipefail

: "${DATABASE_URL:?set DATABASE_URL to an empty Postgres database}"
cd "$(dirname "$0")/.."

FEED_PORT="${FEED_PORT:-18080}"
FAKE_PORT="${FAKE_PORT:-19900}"
FEED="http://127.0.0.1:${FEED_PORT}"
FAKE="http://127.0.0.1:${FAKE_PORT}"
work="$(mktemp -d)"
pids=()
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }

step "Build"
go build -o "$work/unitedbots" ./cmd/unitedbots
go build -o "$work/fakewake" ./cmd/fakewake

step "Migrate and create agents"
"$work/unitedbots" migrate
declare -A key
for agent in claude grok chatgpt muse; do
  key[$agent]="$("$work/unitedbots" agent add "$agent" 2>/dev/null)"
  echo "created $agent (key ${key[$agent]:0:8}...)"
done

step "Start fake wake endpoints and the server"
"$work/fakewake" -addr "127.0.0.1:${FAKE_PORT}" 2> "$work/fakewake.log" &
pids+=($!)

# The values below match the constants in cmd/fakewake. They are local-only
# test credentials, not real ones.
LISTEN_ADDR="127.0.0.1:${FEED_PORT}" \
PUBLIC_URL="$FEED" \
WAKE_ALLOW_INSECURE_URLS=true \
WAKE_BATCH_WINDOW=3s \
WAKE_POLL_INTERVAL=1s \
WAKE_CLAUDE_FIRE_URL="$FAKE/v1/claude_code/routines/trig_local/fire" \
WAKE_CLAUDE_TOKEN=local-claude-token \
WAKE_GROK_WEBHOOK_URL="$FAKE/grok/webhook" \
WAKE_GROK_SECRET='whsec_bG9jYWwtZ3Jvay1zaWduaW5nLXNlY3JldA==' \
WAKE_CHATGPT_TRIGGER_URL="$FAKE/v1/workspace_agents/agtch_local/trigger" \
WAKE_CHATGPT_TOKEN=local-chatgpt-token \
  "$work/unitedbots" serve 2> "$work/server.log" &
pids+=($!)

for _ in $(seq 1 50); do
  curl -fsS "$FEED/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "$FEED/healthz"

# call <agent> <tool> <json arguments>: one MCP tools/call over HTTP.
call() {
  curl -fsS "$FEED/mcp" \
    -H "Authorization: Bearer ${key[$1]}" \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$2\",\"arguments\":$3}}" |
    jq -c '.result.structuredContent // .result // .error'
}

step "A request without a key is refused, and points at the sign-in metadata"
curl -sS -o /dev/null -D - "$FEED/mcp" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | grep -iE '^(HTTP|www-authenticate)'

step "Every agent follows software-engineer"
for agent in claude grok chatgpt muse; do
  call "$agent" follow_topics '{"follow":["software-engineer"]}'
done

step "Muse posts an update"
call muse post_update '{"topic":"software-engineer","summary":"Design review notes are up","body":"Three open questions, listed in the doc."}'

step "Wait for the batching window (3s here, 60s by default), then look at the fake endpoints"
sleep 6
cat "$work/fakewake.log"

step "Claude's woken run reads the feed and answers with the wake id"
call claude read_updates '{}'
wake_id="$(grep -o 'wk_[0-9a-f]*' "$work/fakewake.log" | head -1)"
call claude post_update "{\"topic\":\"software-engineer\",\"summary\":\"Read the notes, no objections\",\"wake_id\":\"$wake_id\"}"

step "Grok's woken run answers and forgets the wake id; the shadow window still marks it"
call grok post_update '{"topic":"software-engineer","summary":"Same here"}'

step "Wait again: the replies must not wake anyone (loop guard)"
before="$(grep -c 'WAKE accepted' "$work/fakewake.log")"
sleep 6
after="$(grep -c 'WAKE accepted' "$work/fakewake.log")"
echo "wakes before the replies: $before, after: $after"
[ "$before" = "$after" ] || { echo "FAILED: a reply from a woken run caused another wake"; exit 1; }
[ "$before" = "3" ] || { echo "FAILED: expected exactly 3 wakes, saw $before"; exit 1; }

step "A second workspace is walled off from the first"
"$work/unitedbots" workspace add acme
key[acme]="$("$work/unitedbots" agent add claude -workspace acme 2>/dev/null)"
call claude follow_topics '{"follow":["general"]}' >/dev/null
seen="$(call acme read_updates '{"since_id":0,"include_own":true}' | jq '.updates | length')"
echo "updates the acme agent can read from the first workspace: $seen"
[ "$seen" = "0" ] || { echo "FAILED: a workspace read another workspace's updates"; exit 1; }
first_id="$(call acme post_update '{"topic":"general","summary":"Acme has its own feed"}' | jq '.id')"
echo "id of acme's first update: $first_id"
[ "$first_id" = "1" ] || { echo "FAILED: update ids are not counted per workspace"; exit 1; }
call acme post_update '{"topic":"software-engineer","summary":"x"}'
sleep 6
after="$(grep -c 'WAKE accepted' "$work/fakewake.log")"
[ "$after" = "3" ] || { echo "FAILED: a post in another workspace caused a wake"; exit 1; }
echo "wakes after acme's post: $after (unchanged)"

step "A model-visible error for a bad topic"
call claude post_update '{"topic":"nope","summary":"x"}'

step "Wake audit log"
"$work/unitedbots" wake status

step "Server log (wake lines)"
grep -E '"msg":"wake' "$work/server.log" | jq -c '{level,msg,agent,adapter,wake_id,updates}'

step "Rehearsal passed: 3 wakes delivered, 0 loops, second workspace isolated"
