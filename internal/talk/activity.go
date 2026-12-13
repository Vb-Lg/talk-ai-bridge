package talk

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Activity types of the Activity Streams payloads Talk sends to bots.
const (
	TypeCreate = "Create" // chat message
	TypeLike   = "Like"   // reaction added
	TypeUndo   = "Undo"   // reaction removed
	TypeJoin   = "Join"   // bot added to a conversation
	TypeLeave  = "Leave"  // bot removed from a conversation
)

// Payload is the Activity Streams object posted to the bot webhook.
type Payload struct {
	Type   string `json:"type"`
	Actor  Actor  `json:"actor"`
	Object Object `json:"object"`
	Target Target `json:"target"`
	// Content carries the emoji for reaction activities only.
	Content string `json:"content,omitempty"`
}

// Actor is the attendee who triggered the activity.
type Actor struct {
	Type                string `json:"type"`
	ID                  string `json:"id"`
	Name                string `json:"name"`
	TalkParticipantType string `json:"talkParticipantType,omitempty"`
}

// Object is the message (for Note) or conversation (for Collection) involved.
type Object struct {
	Type      string     `json:"type"`
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Content   string     `json:"content,omitempty"`
	MediaType string     `json:"mediaType,omitempty"`
	InReplyTo *InReplyTo `json:"inReplyTo,omitempty"`
}

// InReplyTo describes the quoted parent message, new in Talk 21.
type InReplyTo struct {
	Actor  Actor  `json:"actor"`
	Object Object `json:"object"`
}

// Target is the conversation the activity happened in.
type Target struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Message is the decoded form of Object.Content, which Talk ships as a JSON
// encoded string so placeholders can reference rich objects.
type Message struct {
	Message    string               `json:"message"`
	Parameters map[string]Parameter `json:"parameters,omitempty"`
}

// Parameter is one rich object referenced by a {placeholder} in the message.
type Parameter struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	CallType string `json:"call-type,omitempty"`
	IconURL  string `json:"icon-url,omitempty"`
}

// Parse decodes a webhook body into a Payload.
func Parse(body []byte) (*Payload, error) {
	var p Payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("decode activity: %w", err)
	}
	if p.Type == "" {
		return nil, fmt.Errorf("activity type is missing")
	}
	return &p, nil
}

// DecodeMessage decodes Object.Content. Talk may send plain text in unusual
// cases, so a non-JSON content is treated as the message itself.
func (p *Payload) DecodeMessage() Message {
	if p.Object.Content == "" {
		return Message{}
	}
	var m Message
	if err := json.Unmarshal([]byte(p.Object.Content), &m); err != nil {
		return Message{Message: p.Object.Content}
	}
	if m.Message == "" {
		m.Message = p.Object.Content
	}
	return m
}

// IsFromBot reports whether the activity was caused by an application rather
// than a human. Answering those would create infinite bot-to-bot loops.
func (p *Payload) IsFromBot() bool {
	return strings.EqualFold(p.Actor.Type, "Application") || strings.HasPrefix(p.Actor.ID, "bots/")
}

// SystemMessageName is the object.name every real chat message carries.
const SystemMessageName = "message"

// IsSystemMessage reports whether a Create activity is a Talk system message
// (call started, user joined, name changed, ...) rather than a chat message.
// Chat messages are Note objects whose name is "message"; an empty name is
// documented for messages with attachments on old servers and still counts as
// a message, but any other object type is not chat.
func (p *Payload) IsSystemMessage() bool {
	if p.Object.Type != "" && p.Object.Type != "Note" {
		return true
	}
	return p.Object.Name != "" && p.Object.Name != SystemMessageName
}

// ConversationToken is the token replies must be posted to.
func (p *Payload) ConversationToken() string {
	if p.Target.ID != "" {
		return p.Target.ID
	}
	return p.Object.ID
}

var placeholderRe = regexp.MustCompile(`\{([^{}\s]+)\}`)

// Text expands {placeholder}s into human readable text using the rich object
// parameters. Placeholders without a parameter are dropped, which keeps raw
// tokens such as {mention-call1} out of the prompt.
func (m Message) Text() string {
	out := placeholderRe.ReplaceAllStringFunc(m.Message, func(match string) string {
		key := strings.TrimSuffix(strings.TrimPrefix(match, "{"), "}")
		param, ok := m.Parameters[key]
		if !ok {
			return ""
		}
		name := strings.TrimSpace(param.Name)
		if name == "" {
			return ""
		}
		if mentionRendersAsPerson(key, param.Type) {
			return "@" + strings.TrimPrefix(name, "@")
		}
		return name
	})
	return strings.Join(strings.Fields(out), " ")
}

// MentionTargets lists the ids of the rich-object mentions in the message.
// Talk uses these for user and bot mentions picked from the mention menu.
func (m Message) MentionTargets() []string {
	var ids []string
	for key, param := range m.Parameters {
		if param.ID == "" {
			continue
		}
		if mentionRendersAsPerson(key, param.Type) {
			ids = append(ids, param.ID)
		}
	}
	return ids
}

// mentionRendersAsPerson decides whether a placeholder becomes "@Name" in the
// expanded text. Talk prefixes every mention key with "mention-", including
// calls and files, so the rich object type has to break the tie.
func mentionRendersAsPerson(key, typ string) bool {
	switch typ {
	case "user", "bot", "guest":
		return true
	case "call", "file", "collection", "email", "geo-location", "audio", "video", "talk-attachment":
		return false
	}
	return strings.HasPrefix(key, "mention-")
}

// MentionsAny reports whether one of the mention ids matches one of want.
// Comparison is case-insensitive and ignores a leading "users/" or "bots/".
func (m Message) MentionsAny(want ...string) bool {
	targets := m.MentionTargets()
	for _, target := range targets {
		trimmed := trimActorPrefix(target)
		for _, w := range want {
			w = trimActorPrefix(w)
			if w != "" && strings.EqualFold(trimmed, w) {
				return true
			}
		}
	}
	return false
}

func trimActorPrefix(id string) string {
	id = strings.TrimSpace(id)
	for _, prefix := range []string{"users/", "bots/", "guests/"} {
		id = strings.TrimPrefix(id, prefix)
	}
	return id
}

// SameActor compares two actor identifiers, ignoring the type prefix Talk adds
// ("users/", "bots/", "guests/") and letter case.
func SameActor(a, b string) bool {
	a, b = trimActorPrefix(a), trimActorPrefix(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// maxMentionTokens bounds how many whitespace separated tokens a mention may
// span. A client can render "@deepseek-flash" as one token or "@DeepSeek Flash"
// as two, whatever the configured spelling is.
func maxMentionTokens(name string) int {
	n := len(strings.Fields(name)) + 2
	if n < 3 {
		n = 3
	}
	if n > 8 {
		n = 8
	}
	return n
}

// NormalizeName folds a display name for comparison: "DeepSeek Flash",
// "deepseek-flash" and "DeepSeek_Flash" all become "deepseekflash". Talk lets
// an administrator pick any spelling and clients may echo it differently.
func NormalizeName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SameName compares two display names ignoring case, spaces and punctuation.
func SameName(a, b string) bool {
	na, nb := NormalizeName(a), NormalizeName(b)
	return na != "" && na == nb
}

// MentionsName reports whether the expanded text contains "@name" as a whole
// word. Talk renders mentions as "@Display Name", which is the only signal
// available when a client sends a typed rather than a picked mention.
func MentionsName(text, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	needle := "@" + name
	lowerText, lowerNeedle := strings.ToLower(text), strings.ToLower(needle)
	for offset := 0; ; {
		idx := strings.Index(lowerText[offset:], lowerNeedle)
		if idx < 0 {
			break
		}
		end := offset + idx + len(lowerNeedle)
		if end >= len(lowerText) || !isWordRune(rune(lowerText[end])) {
			return true
		}
		offset = end
	}

	// Fall back to a normalised comparison of the @tokens, so a typed
	// "@deepseek-flash" still matches a bot displayed as "DeepSeek Flash".
	want := NormalizeName(name)
	tokens := strings.Fields(text)
	width := maxMentionTokens(name)
	for i, token := range tokens {
		if !strings.HasPrefix(token, "@") {
			continue
		}
		for k := 1; k <= width && i+k <= len(tokens); k++ {
			candidate := strings.TrimPrefix(strings.Join(tokens[i:i+k], " "), "@")
			candidate = strings.TrimRight(candidate, " ,.!?;:'\")]")
			if NormalizeName(candidate) == want {
				return true
			}
		}
	}
	return false
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.'
}

// StripMentions removes leading or trailing "@name" occurrences so the model
// does not see addressing noise as part of the prompt. Comparison uses
// NormalizeName, so "@deepseek-flash" is stripped for a bot displayed as
// "DeepSeek Flash".
func StripMentions(text, name string) string {
	text = strings.Join(strings.Fields(text), " ")
	name = strings.TrimSpace(name)
	if name == "" {
		return text
	}
	want := NormalizeName(name)
	if want == "" {
		return text
	}
	width := maxMentionTokens(name)

	matches := func(tokens []string) bool {
		if len(tokens) == 0 || !strings.HasPrefix(tokens[0], "@") {
			return false
		}
		candidate := strings.TrimPrefix(strings.Join(tokens, " "), "@")
		candidate = strings.TrimRight(candidate, " ,.!?;:'\")]")
		return NormalizeName(candidate) == want
	}

	for {
		tokens := strings.Fields(text)
		if len(tokens) == 0 {
			return ""
		}

		stripped := false
		for k := min(width, len(tokens)); k >= 1; k-- {
			if matches(tokens[:k]) {
				text = strings.Join(tokens[k:], " ")
				stripped = true
				break
			}
		}
		if stripped {
			continue
		}
		for k := min(width, len(tokens)); k >= 1; k-- {
			if matches(tokens[len(tokens)-k:]) {
				text = strings.Join(tokens[:len(tokens)-k], " ")
				stripped = true
				break
			}
		}
		if !stripped {
			return text
		}
	}
}

// StripPrefix removes the command prefix (for -trigger prefix), tolerating a
// mention placed before it, e.g. "@Bot !ai hello".
func StripPrefix(text, prefix string) (string, bool) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return text, false
	}
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	lowerPrefix := strings.ToLower(prefix)
	if !strings.HasPrefix(lower, lowerPrefix) {
		return text, false
	}
	return strings.TrimSpace(trimmed[len(prefix):]), true
}

// SplitMessage chops text into chunks of at most limit runes, preferring
// paragraph and line boundaries so Markdown stays readable. Talk rejects
// messages above 32000 characters, so long answers are sent in sequence.
func SplitMessage(text string, limit int) []string {
	if limit <= 0 {
		limit = 30000
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}
	var chunks []string
	for len(runes) > 0 {
		if len(runes) <= limit {
			if chunk := strings.TrimSpace(string(runes)); chunk != "" {
				chunks = append(chunks, chunk)
			}
			break
		}
		cut := splitPoint(runes, limit)
		if chunk := strings.TrimSpace(string(runes[:cut])); chunk != "" {
			chunks = append(chunks, chunk)
		}
		runes = runes[cut:]
		for len(runes) > 0 && unicode.IsSpace(runes[0]) {
			runes = runes[1:]
		}
	}
	return chunks
}

// splitPoint picks the rune index to cut at, preferring a paragraph break, then
// a line break, then any space. Breakpoints in the first third of the window are
// ignored so chunks stay reasonably large.
func splitPoint(runes []rune, limit int) int {
	floor := limit / 3
	for i := limit - 1; i >= floor; i-- {
		if runes[i] == '\n' && i+1 < limit && runes[i+1] == '\n' {
			return i
		}
	}
	for i := limit - 1; i >= floor; i-- {
		if runes[i] == '\n' {
			return i
		}
	}
	for i := limit - 1; i >= floor; i-- {
		if unicode.IsSpace(runes[i]) {
			return i
		}
	}
	return limit
}
