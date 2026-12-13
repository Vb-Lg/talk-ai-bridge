package talk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// APIPath is the versioned OCS prefix every bot endpoint lives under.
const APIPath = "/ocs/v2.php/apps/spreed/api/v1"

// Client posts messages and reactions back to Nextcloud Talk as the bot.
// Requests are signed with the same shared secret that authenticates webhooks,
// but signed over a different string: see do().
type Client struct {
	// BaseURL is the Nextcloud root, e.g. https://cloud.example.com. When it is
	// empty the per-request URL from the webhook is used instead, which lets a
	// single bridge serve several Nextcloud servers.
	BaseURL string
	Secret  string
	HTTP    *http.Client
	// UserAgent is optional and only used for server logs.
	UserAgent string
}

// NewClient returns a client with a sane HTTP timeout.
func NewClient(baseURL, secret string) *Client {
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		Secret:    secret,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		UserAgent: "talk-ai-bridge",
	}
}

// MessageOptions are the optional fields of a posted message.
type MessageOptions struct {
	// ReplyTo is the message id to answer in the thread.
	ReplyTo string
	// Silent suppresses notifications, useful for status messages.
	Silent bool
	// ReferenceID re-identifies a message in a later "get messages" request.
	ReferenceID string
}

// PostMessage posts one chat message into a conversation.
func (c *Client) PostMessage(ctx context.Context, backend, token, message string, opts MessageOptions) error {
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("refusing to post an empty message")
	}
	if token == "" {
		return fmt.Errorf("conversation token is missing")
	}
	body := map[string]any{"message": message}
	if opts.ReplyTo != "" {
		body["replyTo"] = opts.ReplyTo
	}
	if opts.Silent {
		body["silent"] = true
	}
	if opts.ReferenceID != "" {
		body["referenceId"] = opts.ReferenceID
	}
	path := fmt.Sprintf("%s/bot/%s/message", APIPath, token)
	// Talk signs the message text, not the JSON body of this request.
	return c.do(ctx, backend, http.MethodPost, path, message, body)
}

// AddReaction reacts to a message with a single emoji.
func (c *Client) AddReaction(ctx context.Context, backend, token, messageID, emoji string) error {
	if messageID == "" || emoji == "" {
		return fmt.Errorf("reaction needs a message id and an emoji")
	}
	path := fmt.Sprintf("%s/bot/%s/reaction/%s", APIPath, token, messageID)
	return c.do(ctx, backend, http.MethodPost, path, emoji, map[string]any{"reaction": emoji})
}

// RemoveReaction deletes a reaction previously added by the bot.
func (c *Client) RemoveReaction(ctx context.Context, backend, token, messageID, emoji string) error {
	if messageID == "" || emoji == "" {
		return fmt.Errorf("reaction needs a message id and an emoji")
	}
	path := fmt.Sprintf("%s/bot/%s/reaction/%s", APIPath, token, messageID)
	return c.do(ctx, backend, http.MethodDelete, path, emoji, map[string]any{"reaction": emoji})
}

// apiError carries the HTTP status and the OCS message of a failed call.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("talk api: status %d: %s", e.Status, e.Message)
}

// StatusCode lets callers treat expected statuses specially.
func StatusCode(err error) int {
	if e, ok := err.(*apiError); ok {
		return e.Status
	}
	return 0
}

// do sends one signed API call.
//
// The signature covers a different string per direction, which the protocol
// documentation describes loosely and which is easy to get wrong:
//
//	webhook (server -> bot): HMAC(secret, random + raw JSON body)
//	sendMessage (bot -> server): HMAC(secret, random + message text)
//	react / deleteReaction: HMAC(secret, random + emoji)
//	ask-features: HMAC(secret, random + conversation token)
//
// Talk verifies the bot-to-server direction in BotController::getBotFromHeaders
// by passing the message or reaction value to validateRequest, so signing the
// JSON body produces a valid signature for nobody and answers 401.
func (c *Client) do(ctx context.Context, backend, method, path, signed string, payload any) error {
	base := c.BaseURL
	if base == "" {
		base = strings.TrimRight(backend, "/")
	}
	if base == "" {
		return fmt.Errorf("nextcloud base url is unknown: set NC_TALK_BASE_URL or ensure the webhook sends %s", HeaderBackend)
	}
	if c.Secret == "" {
		return ErrEmptySecret
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	nonce, err := NewRandom()
	if err != nil {
		return fmt.Errorf("generate nonce: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(headerOCSAPIRequest, "true")
	req.Header.Set(HeaderBotRandom, nonce)
	req.Header.Set(HeaderBotSignature, Sign(c.Secret, nonce, []byte(signed)))
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post to talk: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read talk response: %w", err)
	}

	// OCS wraps every answer in an envelope; the HTTP status already tells us
	// most of it, but the envelope message is what makes failures debuggable.
	var env struct {
		OCS struct {
			Meta struct {
				Status     string `json:"status"`
				StatusCode int    `json:"statuscode"`
				Message    string `json:"message"`
			} `json:"meta"`
			Data json.RawMessage `json:"data"`
		} `json:"ocs"`
	}
	_ = json.Unmarshal(raw, &env)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && env.OCS.Meta.StatusCode < 400 {
		return nil
	}
	msg := strings.TrimSpace(env.OCS.Meta.Message)
	if msg == "" {
		msg = snippet(raw)
	}
	return &apiError{Status: resp.StatusCode, Message: msg}
}

func snippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
