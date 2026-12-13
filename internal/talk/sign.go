package talk

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

// Headers of the Nextcloud Talk bot protocol. Inbound webhooks are authenticated
// with the X-Nextcloud-Talk-* pair, outbound API calls with the
// X-Nextcloud-Talk-Bot-* pair. Both sign `random + body`.
const (
	HeaderRandom        = "X-Nextcloud-Talk-Random"
	HeaderSignature     = "X-Nextcloud-Talk-Signature"
	HeaderBackend       = "X-Nextcloud-Talk-Backend"
	HeaderBotRandom     = "X-Nextcloud-Talk-Bot-Random"
	HeaderBotSignature  = "X-Nextcloud-Talk-Bot-Signature"
	headerOCSAPIRequest = "OCS-APIRequest"
)

var (
	// ErrMissingSignature means the request does not look like a Talk webhook.
	ErrMissingSignature = errors.New("missing Talk signature headers")
	// ErrBadSignature means the HMAC did not match the request body.
	ErrBadSignature = errors.New("invalid Talk signature")
	// ErrEmptySecret guards against verifying with an unconfigured secret.
	ErrEmptySecret = errors.New("bot secret is not configured")
)

// Sign returns the lowercase hex HMAC-SHA256 of random||body, keyed with secret.
// This is the single signing rule of the protocol, used in both directions.
func Sign(secret, random string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(random))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks an inbound webhook signature in constant time.
// The whole raw body must be passed, exactly as it was read from the socket.
func Verify(secret string, body []byte, h http.Header) error {
	if secret == "" {
		return ErrEmptySecret
	}
	random := h.Get(HeaderRandom)
	signature := h.Get(HeaderSignature)
	if random == "" || signature == "" {
		return ErrMissingSignature
	}
	expected := Sign(secret, random, body)
	if !hmac.Equal([]byte(expected), []byte(strings.ToLower(strings.TrimSpace(signature)))) {
		return ErrBadSignature
	}
	return nil
}

// NewRandom returns a 64 character nonce in the alphabet Talk itself uses.
func NewRandom() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// BackendURL extracts the Nextcloud base URL announced by the sending server.
func BackendURL(h http.Header) string {
	return strings.TrimRight(strings.TrimSpace(h.Get(HeaderBackend)), "/")
}
