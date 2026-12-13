package talk

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

const testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestSignMatchesReferenceVector(t *testing.T) {
	random := "abc123"
	body := []byte(`{"message":"hi"}`)

	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(random))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))

	if got := Sign(testSecret, random, body); got != want {
		t.Fatalf("Sign() = %s, want %s", got, want)
	}
}

func TestVerify(t *testing.T) {
	body := []byte(`{"type":"Create"}`)
	header := func(random, signature string) http.Header {
		h := http.Header{}
		h.Set(HeaderRandom, random)
		h.Set(HeaderSignature, signature)
		return h
	}

	if err := Verify(testSecret, body, header("nonce", Sign(testSecret, "nonce", body))); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	// Talk sends lowercase hex, but an uppercase variant must not break.
	if err := Verify(testSecret, body, header("nonce", strings.ToUpper(Sign(testSecret, "nonce", body)))); err != nil {
		t.Fatalf("uppercase signature rejected: %v", err)
	}

	if err := Verify(testSecret, []byte(`{"type":"Create","extra":1}`), header("nonce", Sign(testSecret, "nonce", body))); err != ErrBadSignature {
		t.Fatalf("tampered body: got %v, want %v", err, ErrBadSignature)
	}
	if err := Verify(testSecret, body, header("other", Sign(testSecret, "nonce", body))); err != ErrBadSignature {
		t.Fatalf("wrong nonce: got %v, want %v", err, ErrBadSignature)
	}
	if err := Verify(testSecret, body, header("", "")); err != ErrMissingSignature {
		t.Fatalf("missing headers: got %v, want %v", err, ErrMissingSignature)
	}
	if err := Verify("", body, header("nonce", Sign(testSecret, "nonce", body))); err != ErrEmptySecret {
		t.Fatalf("empty secret: got %v, want %v", err, ErrEmptySecret)
	}
}

func TestNewRandomIsHexAndUnique(t *testing.T) {
	a, err := NewRandom()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 64 {
		t.Fatalf("nonce length = %d, want 64", len(a))
	}
	if _, err := hex.DecodeString(a); err != nil {
		t.Fatalf("nonce is not hex: %v", err)
	}
	b, _ := NewRandom()
	if a == b {
		t.Fatal("two nonces are identical")
	}
}

func TestBackendURL(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderBackend, "https://cloud.example.com/")
	if got := BackendURL(h); got != "https://cloud.example.com" {
		t.Fatalf("BackendURL() = %q", got)
	}
	if got := BackendURL(http.Header{}); got != "" {
		t.Fatalf("missing header should yield empty string, got %q", got)
	}
}
