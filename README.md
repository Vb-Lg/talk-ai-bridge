# talk-ai-bridge

A single Go binary that connects **Nextcloud Talk bots** to **any OpenAI- or
Anthropic-compatible LLM API**.

Nextcloud Talk speaks Activity Streams over signed webhooks; LLMs speak
`/chat/completions` or `/v1/messages`. This bridge transcodes between the two:
it verifies the webhook signature, extracts the question, replays a little
conversation memory, calls the model and posts the answer back as the bot
through the signed OCS API.

```
 Nextcloud Talk                    talk-ai-bridge                     LLM API
 ──────────────                    ─────────────                     ───────
 message with @bot  ──POST──▶  /webhook                              
                    HMAC-SHA256   │ verify signature (constant time)
                    random+body   │ decode Activity Streams
                                  │ strip mention / prefix
                                  │ enqueue ──▶ worker ──POST──▶  /chat/completions
                                  │                       ◀──       or /v1/messages
                                  │ append to room memory
                    ◀──POST──     │ split into ≤32k chunks
                 /bot/{token}/    │ sign with X-Nextcloud-Talk-Bot-*
                    message       ◀──
```

No cgo, no third-party modules: `CGO_ENABLED=0 go build` yields one static
file you can drop on any server.

---

## Quick start

```bash
# 1. build
make build                     # -> bin/ntbot

# 2. create the shared secret (Talk requires 40-128 chars)
export NC_TALK_BOT_SECRET="$(openssl rand -hex 32)"

# 3. run the bridge
export AI_PROVIDER=openai
export AI_MODEL=gpt-4o-mini
export AI_API_KEY=sk-...
export NC_TALK_BOT_NAME=AI
./bin/ntbot serve -listen :8080
```

```bash
# 4. register the bot on the Nextcloud server
./bin/ntbot install -url https://bridge.example.com -secret "$NC_TALK_BOT_SECRET" -name AI
```

This prints the command to run as the web server user, for example:

```bash
./occ talk:bot:install --feature webhook --feature response \
  --name "AI" "<secret>" "https://bridge.example.com/webhook"
```

Then open the conversation → **settings → Bots** → add the bot, and mention it:

> @AI summarise the last three messages

Verify connectivity before touching Nextcloud at all:

```bash
./bin/ntbot check      # validate configuration, print it with secrets masked
./bin/ntbot ping       # send "Reply with the single word: pong" to the model
```

---

## Configuration

Every flag has an environment variable with the same meaning; flags win over
the environment, the environment wins over the built-in default.

| Flag | Environment | Default | Meaning |
|---|---|---|---|
| `-listen` | `LISTEN` | `:8080` | HTTP listen address |
| `-secret` | `NC_TALK_BOT_SECRET` | – | Bot secret from `occ talk:bot:install` (**required**, 40-128 chars) |
| `-bot-name` | `NC_TALK_BOT_NAME` | – | Display name used for `@name` mention detection |
| `-bot-id` | `NC_TALK_BOT_ID` | – | Optional `bots/bot-<sha1>` for exact mention matching |
| `-talk-url` | `NC_TALK_BASE_URL` | from webhook | Pin the Nextcloud URL; empty means use the `X-Nextcloud-Talk-Backend` header |
| `-provider` | `AI_PROVIDER` | `openai` | `openai` or `anthropic` wire format |
| `-model` | `AI_MODEL` | – | Model name (**required**) |
| `-api-key` | `AI_API_KEY` | – | Provider key; not required for local servers |
| `-base-url` | `AI_BASE_URL` | provider default | Any compatible endpoint |
| `-system-prompt` | `AI_SYSTEM_PROMPT` | chat assistant prompt | Prepended to every request |
| `-temperature` | `AI_TEMPERATURE` | `0.7` | Sampling temperature |
| `-max-tokens` | `AI_MAX_TOKENS` | `1024` | Answer budget (`0` = provider default) |
| `-trigger` | `BOT_TRIGGER` | `mention` | `mention`, `all` or `prefix` |
| `-prefix` | `BOT_PREFIX` | `!ai` | Command prefix for `-trigger prefix` |
| `-context-scope` | `BOT_CONTEXT_SCOPE` | `room` | `room` = shared memory, `user` = per speaker |
| `-context-turns` | `BOT_CONTEXT_TURNS` | `12` | Remembered turns per conversation (`0` = stateless) |
| `-context-ttl` | `BOT_CONTEXT_TTL` | `1h` | Idle time before a conversation is forgotten |
| `-ack-reaction` | `BOT_ACK_REACTION` | – | Emoji added while thinking, removed afterwards |
| `-greeting` | `BOT_GREETING` | – | Message posted when the bot joins a conversation |
| `-workers` | `BOT_WORKERS` | `4` | Answers generated in parallel |
| `-timeout` | `AI_TIMEOUT` | `90s` | Per-request LLM timeout |
| `-max-input-chars` | `BOT_MAX_INPUT_CHARS` | `12000` | Prompt budget in characters |
| `-max-reply-chars` | `BOT_MAX_REPLY_CHARS` | `30000` | Chunk size; Talk rejects more than 32000 |
| `-log-level` | `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-log-format` | `LOG_FORMAT` | `json` | `json` or `text` |

### Trigger modes

| Mode | Answers when | Good for |
|---|---|---|
| `mention` | the bot is picked from the mention menu (`{mention-…}` rich object) or `@BotName` is typed | busy rooms |
| `all` | every message in a conversation the bot is in | dedicated assistant rooms, 1:1 chats |
| `prefix` | the message starts with `!ai` (a mention before the prefix is tolerated) | commands, avoiding accidental invocations |

The mention text is removed before the prompt is sent, so the model does not see
`@AI` as part of the question.

Mention matching ignores case, spaces and punctuation, so `DeepSeek Flash`,
`deepseek-flash` and a typed `@deepseek-flash` all match. The bridge also learns
its own display name from the `Join` activity. If neither `NC_TALK_BOT_NAME` nor
`NC_TALK_BOT_ID` is set it answers mentions of any bot and warns at startup;
a bot mention that does not match a configured name is logged as
`bot mention did not match this bot` with both spellings.

### Providers

Any endpoint implementing one of the two wire formats works. `AI_BASE_URL` may
end with or without `/v1`; the version segment is never duplicated.

| Upstream | Settings |
|---|---|
| OpenAI | `AI_PROVIDER=openai`, `AI_MODEL=gpt-4o-mini`, `AI_API_KEY=sk-…` |
| Anthropic | `AI_PROVIDER=anthropic`, `AI_MODEL=claude-sonnet-4-5`, `AI_API_KEY=sk-ant-…` |
| DeepSeek | `AI_PROVIDER=openai`, `AI_BASE_URL=https://api.deepseek.com/v1` |
| OpenRouter | `AI_PROVIDER=openai`, `AI_BASE_URL=https://openrouter.ai/api/v1` |
| Ollama | `AI_PROVIDER=openai`, `AI_BASE_URL=http://127.0.0.1:11434/v1`, `AI_MODEL=llama3.1`, no key |
| vLLM / TGI / LM Studio | `AI_PROVIDER=openai`, `AI_BASE_URL=http://host:8000/v1` |
| Any Anthropic proxy | `AI_PROVIDER=anthropic`, `AI_BASE_URL=https://gateway.example.com` |

A key is mandatory only when the base URL points at a hosted vendor API; local
servers work without one, by design.

---

## How the transcoding works

**Inbound** — Talk POSTs an Activity Streams object. The body is signed with
`HMAC-SHA256(secret, X-Nextcloud-Talk-Random + body)`; the bridge compares it in
constant time and rejects anything else with `401`.

The interesting part of the payload is `object.content`, which is *a JSON string
inside the JSON*:

```json
{"message":"hi {mention-call1} !","parameters":{"mention-call1":{"type":"call","name":"world"}}}
```

Placeholders are expanded from `parameters`, and unknown ones are dropped so the
model never sees raw `{mention-…}` tokens.

**Outbound** — the answer goes to
`POST /ocs/v2.php/apps/spreed/api/v1/bot/{token}/message` with
`X-Nextcloud-Talk-Bot-Random`, `X-Nextcloud-Talk-Bot-Signature` and
`OCS-APIRequest: true`, `replyTo` set to the triggering message id.

The webhook is acknowledged with `200` immediately; the answer is never returned
in the HTTP response, so a slow model cannot make Talk time out.

Details, payload tables and signature formulas: [docs/protocol.md](docs/protocol.md).

### Behaviour worth knowing

- **Threading.** The first chunk of an answer is posted as a reply to the
  question. Long answers are split at paragraph, line or space boundaries under
  `-max-reply-chars`; every chunk is a separate message.
- **Memory.** Talk webhooks are stateless, so the bridge keeps recent turns in
  RAM (`-context-turns`, `-context-ttl`). In `room` scope every participant
  shares one thread and each prompt is prefixed with the speaker's name; in
  `user` scope each speaker has a private thread. Memory is per process — run
  exactly one replica, and expect it to be empty after a restart.
- **Loop protection.** Activities from `Application` actors are ignored, a
  configured `-bot-id`'s own messages are ignored, and message ids are deduped
  for 10 minutes so a retried webhook cannot produce two answers.
- **Ordering.** Answers within one conversation are serialised even with several
  workers, so history and message order stay coherent; separate rooms run in
  parallel.
- **Failures are visible.** A provider error is posted into the chat as a short
  notice instead of failing silently, and the turn is not written to memory.

---

## Operations

```bash
# status
curl -s localhost:8080/healthz        # liveness
curl -s localhost:8080/readyz         # secret and model client configured
curl -s localhost:8080/stats | jq     # counters, tokens, average latency
```

### Reading `/stats`

`ignored` only counts **chat messages that were not answered**, so a healthy
`-trigger all` room normally shows `ignored: 0`. Activities that were never a
question are counted separately and are *not* part of `ignored`.

| Field | Meaning |
|---|---|
| `webhooks` | activities received (all types) |
| `queued` / `answers` / `chunks` | questions accepted, answers posted, messages posted |
| `failures` / `llm_errors` / `post_errors` | failed answers, model failures, Talk API failures |
| `prompt_tokens` / `completion_tokens` | token usage reported by the provider |
| `avg_latency_ms` | mean model latency |
| `ignored` | chat messages skipped; the sum of the four fields below |
| `ignored_not_addressed` | trigger did not match (`mention` needs a mention, `prefix` needs the prefix) |
| `ignored_empty` | nothing left after removing the mention, e.g. an attachment-only message |
| `ignored_duplicate` | a retried webhook for a message already handled |
| `ignored_malformed` | a message activity without a conversation token |
| `filtered_self` | posted by an application, including the bridge's own answers |
| `filtered_system` | Talk system messages: call started, user joined, conversation created, … |
| `filtered_events` | reactions, joins, leaves and unknown activity types |

Every skip is also logged with its reason, at `info` for anomalies and `debug`
for the expected `not_addressed` case:

```json
{"level":"INFO","msg":"message skipped","reason":"duplicate","token":"abc","message":"42","actor":"users/ada"}
```

Run it as a service with [deploy/ntbot.service](deploy/ntbot.service):

```bash
sudo install -m 0755 bin/ntbot /usr/local/bin/ntbot
sudo install -d -m 0750 /etc/ntbot
sudo cp .env.example /etc/ntbot/env          # then edit
sudo cp deploy/ntbot.service /etc/systemd/system/
sudo systemctl enable --now ntbot
```

Containers: `docker build -t talk-ai-bridge .` then
`docker run --env-file .env -p 8080:8080 talk-ai-bridge`.

Put the bridge behind HTTPS: Nextcloud must be able to reach the webhook URL, and
the secret travels in headers, so plain HTTP is only acceptable on a private
network. Terminate TLS at your reverse proxy and forward to `127.0.0.1:8080`.

### Troubleshooting

| Symptom | Cause |
|---|---|
| `401 invalid signature` in the log | `NC_TALK_BOT_SECRET` differs from the `occ` secret |
| The bot never answers | bot not enabled in the conversation, wrong URL, or trigger mode does not match (`mention` needs an actual `@AI` mention) |
| `400` when posting | the quoted `replyTo` message was deleted; the bridge retries once without the quote |
| `413` in logs | `-max-reply-chars` above 32000 |
| Answers lose context | `-context-turns 0`, a restart, or `-context-scope user` in a group room |
| A message you sent was not answered | the log line `msg="message skipped"` names the reason; `/stats` breaks `ignored` down by cause |
| `/stats` shows `ignored_not_addressed` | the mention did not match: the log warns `bot mention did not match this bot` with `configured_name` and `mentioned`, so set `NC_TALK_BOT_NAME` to the name used in Talk |

---

## Development

```bash
make check     # gofmt, go vet, go test -race
make test      # plain go test
make build     # static binary with version from git
make snapshot  # cross-compiled tarballs in dist/
```

Layout:

| Path | Contents |
|---|---|
| `cmd/ntbot` | CLI: `serve`, `check`, `ping`, `install`, `version` |
| `internal/config` | flags, environment, validation |
| `internal/talk` | signatures, Activity Streams, OCS client, message splitting |
| `internal/llm` | provider-independent client, OpenAI and Anthropic codecs, retries |
| `internal/bot` | HTTP server, trigger rules, queue, memory, answer pipeline |

The test suite includes an end-to-end test with a fake Nextcloud Talk that
re-verifies the bot's own signatures, plus fake OpenAI/Anthropic servers.

## Limits

- Text only: attachments, images and file shares are ignored.
- No streaming: the bot API has no message edit, so one message per chunk.
- One replica: conversation memory lives in the process.

## License

MIT — see [LICENSE](LICENSE).
