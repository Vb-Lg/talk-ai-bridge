# Nextcloud Talk bot protocol, as implemented here

A condensed reference of the parts of the
[Nextcloud Talk bot API](https://nextcloud-talk.readthedocs.io/en/latest/bots/)
this bridge relies on, so the code can be read without the upstream docs open.

## Signature rule

Both directions use the same key and the same shape:

```
signature = lowercase_hex( HMAC-SHA256( secret, random || signed_string ) )
```

but **`signed_string` is not the same thing in both directions**, and the docs
only say "the request body" for one of them:

| Direction | `signed_string` | Headers |
|---|---|---|
| Talk → bridge (webhook) | the raw JSON body | `X-Nextcloud-Talk-Random`, `X-Nextcloud-Talk-Signature`, `X-Nextcloud-Talk-Backend` |
| bridge → Talk, `POST /bot/{token}/message` | the **message text** | `X-Nextcloud-Talk-Bot-Random`, `X-Nextcloud-Talk-Bot-Signature`, `OCS-APIRequest: true` |
| bridge → Talk, `POST`/`DELETE /bot/{token}/reaction/{id}` | the **emoji** | same |
| bridge → Talk, `POST /bot/ask-features` | the **conversation token** | same |

`BotController::sendMessage()` calls
`getBotOrErrorResponse($token, $message)` and forwards `$message` to
`ChecksumVerificationService::validateRequest()`, so the JSON body — with
`replyTo`, `silent`, `referenceId` — is *not* covered by the signature. Signing
the body produces a request that authenticates as no bot and answers
**401**. The official bash sample signs `${RANDOM_HEADER}${MESSAGE}`, which is
the message text, confirming the asymmetry.

Comparison is constant time (`hmac.Equal`), and the inbound body must be read
before decoding. `X-Nextcloud-Talk-Backend` carries the base URL of the sending
server; the bridge uses it when `NC_TALK_BASE_URL` is empty, which lets one
instance serve several Nextcloud servers.

The shared secret is constrained by Talk to **40-128 characters**; generate one
with `openssl rand -hex 32`.

## Activity Streams payloads

`type` decides what arrived:

| `type` | Meaning | Handled |
|---|---|---|
| `Create` | chat message | answered if a trigger matches |
| `Join` | bot added to a conversation | optional greeting |
| `Leave` | bot removed | ignored |
| `Like` | reaction added | ignored |
| `Undo` | reaction removed | ignored |

A chat message:

```json
{
  "type": "Create",
  "actor":  {"type": "Person", "id": "users/ada-lovelace", "name": "Ada Lovelace"},
  "object": {
    "type": "Note",
    "id": "1567",
    "name": "message",
    "content": "{\"message\":\"hi {mention-call1} !\",\"parameters\":{\"mention-call1\":{\"type\":\"call\",\"id\":\"n3xtc10ud\",\"name\":\"world\"}}}",
    "mediaType": "text/markdown"
  },
  "target": {"type": "Collection", "id": "n3xtc10ud", "name": "world"}
}
```

| Field | Use in this bridge |
|---|---|
| `actor.id` | history key in `user` scope; `bots/` prefix means "ignore" |
| `actor.name` | speaker label prepended in `room` scope |
| `object.id` | `replyTo` of the answer; dedupe key |
| `object.content` | nested JSON: `message` + `parameters` |
| `target.id` | conversation token for the reply endpoint |
| `target.name` | conversation name, included in the system prompt |

### `object.content` is double encoded

`content` is a *string containing JSON*. Decoding it yields:

```json
{
  "message": "hi {mention-call1} !",
  "parameters": {"mention-call1": {"type": "call", "id": "n3xtc10ud", "name": "world"}}
}
```

Placeholders are expanded from `parameters`, prefixing `@` for `user`, `bot` and
`guest` targets. Unknown placeholders are dropped rather than sent to the model.

### `parameters` is an empty list, not an empty object

Talk builds `content` with PHP's `json_encode`, and a PHP array without elements
encodes as `[]`. A message that mentions nobody therefore looks like this:

```json
{"message":"hello","parameters":[]}
```

A decoder that requires an object map (`map[string]Parameter`) fails on that,
loses the `message` field and leaves an empty prompt. This bridge accepts both
`[]` and `{}`, and only trusts a content that really has a `message` key;
anything else is passed through as text instead of being parsed away.

Mentions are detected in two ways, because clients differ:

1. a rich-object parameter whose `id` is `bots/bot-<sha1>` or whose `name` is the
   configured bot name (mention picked from the menu), or
2. the literal `@BotName` in the expanded text (mention typed by hand).

## Endpoints used

Base: `/ocs/v2.php/apps/spreed/api/v1`

| Call | Method | Path | Body |
|---|---|---|---|
| Post message | `POST` | `/bot/{token}/message` | `message`, optional `replyTo`, `silent`, `referenceId` |
| Add reaction | `POST` | `/bot/{token}/reaction/{messageId}` | `{"reaction":"👀"}` |
| Remove reaction | `DELETE` | `/bot/{token}/reaction/{messageId}` | `{"reaction":"👀"}` |

Answers arrive wrapped in an OCS envelope; the bridge accepts a call when the
HTTP status is 2xx **and** `ocs.meta.statuscode` is below 400, otherwise it
raises the OCS message as the error text.

| Status | Meaning |
|---|---|
| `201` | message created |
| `400` | invalid `replyTo` or empty message (the bridge retries once without the quote) |
| `401` | signature over the message text did not match, or the bot lacks the `response` feature |
| `404` | conversation or message not found |
| `413` | message above 32000 characters — hence chunking |
| `429` | too many `401`s, so the bot is rate limited |

## Bot features

`occ talk:bot:install` takes one `--feature` flag per capability:

| Flag | Value | Meaning |
|---|---|---|
| `webhook` | 1 | the bot receives posted messages |
| `response` | 2 | the bot may post messages and reactions |
| `event` | 4 | invoked through a PHP event instead of a webhook |
| `reaction` | 8 | the bot also receives reaction activities |

This bridge needs `webhook` + `response`. Add `reaction` only if you set
`-ack-reaction`; it makes Talk deliver `Like`/`Undo` activities, which the
bridge currently ignores.

## Deliberate choices

- **Acknowledge first, answer later.** The webhook gets `200` as soon as the
  message is queued. Talk's request timeout must not be tied to model latency,
  and the bot API has no way to answer inside the response.
- **No language detection.** The prompt is sent as written; the system prompt
  asks the model to answer in the user's language.
- **No streaming.** Bot messages cannot be edited, so a partial answer would be
  stuck in the chat. Chunking is the only way to exceed 32000 characters.
- **In-memory memory.** Persisting history would require a state file with its
  own failure modes; the TTL plus turn limit keeps a restart's cost at "the bot
  forgets the last few minutes".
