package talk

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// docPayload is the sample webhook from the Nextcloud Talk bot documentation.
const docPayload = `{
    "type": "Create",
    "actor": {
        "type": "Person",
        "id": "users/ada-lovelace",
        "name": "Ada Lovelace"
    },
    "object": {
        "type": "Note",
        "id": "1567",
        "name": "message",
        "content": "{\"message\":\"hi {mention-call1} !\",\"parameters\":{\"mention-call1\":{\"type\":\"call\",\"id\":\"n3xtc10ud\",\"name\":\"world\",\"call-type\":\"group\",\"icon-url\":\"https://nextcloud.local/x\"}}}",
        "mediaType": "text/markdown"
    },
    "target": {
        "type": "Collection",
        "id": "n3xtc10ud",
        "name": "world"
    }
}`

func TestParseDocumentedPayload(t *testing.T) {
	payload, err := Parse([]byte(docPayload))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if payload.Type != TypeCreate {
		t.Fatalf("type = %q", payload.Type)
	}
	if payload.ConversationToken() != "n3xtc10ud" {
		t.Fatalf("token = %q", payload.ConversationToken())
	}
	if payload.IsFromBot() {
		t.Fatal("a human actor must not be reported as a bot")
	}

	message := payload.DecodeMessage()
	if got := message.Text(); got != "hi world !" {
		t.Fatalf("Text() = %q, want %q", got, "hi world !")
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
	if _, err := Parse([]byte(`{"type":""}`)); err == nil {
		t.Fatal("expected an error for a missing activity type")
	}
}

func TestBotActorDetection(t *testing.T) {
	payload, err := Parse([]byte(`{"type":"Create","actor":{"type":"Application","id":"bots/bot-abc"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !payload.IsFromBot() {
		t.Fatal("application actor was not detected as a bot")
	}
}

func TestDecodeMessageWithPlainContent(t *testing.T) {
	payload := &Payload{Object: Object{Content: "just text"}}
	if got := payload.DecodeMessage().Text(); got != "just text" {
		t.Fatalf("Text() = %q", got)
	}
}

func TestTextDropsUnknownPlaceholders(t *testing.T) {
	m := Message{
		Message: "{unknown} keep {mention-user1}",
		Parameters: map[string]Parameter{
			"mention-user1": {Type: "user", ID: "users/ada", Name: "Ada Lovelace"},
		},
	}
	if got := m.Text(); got != "keep @Ada Lovelace" {
		t.Fatalf("Text() = %q", got)
	}
}

func TestMentions(t *testing.T) {
	m := Message{
		Message: "{mention-user1} ping",
		Parameters: map[string]Parameter{
			"mention-user1": {Type: "bot", ID: "bots/bot-abc", Name: "AI"},
		},
	}
	if !m.MentionsAny("bot-abc") {
		t.Fatal("mention by id was not detected")
	}
	if !m.MentionsAny("bots/bot-abc") {
		t.Fatal("mention with actor prefix was not detected")
	}
	if m.MentionsAny("someone-else") {
		t.Fatal("unexpected mention match")
	}
}

func TestMentionsName(t *testing.T) {
	cases := []struct {
		text string
		name string
		want bool
	}{
		{"@AI hello", "AI", true},
		{"hello @ai", "AI", true},
		{"@AI, hello", "AI", true},
		{"@AIbot hello", "AI", false},
		{"no mention", "AI", false},
		{"@安妮 你好", "安妮", true},
	}
	for _, tc := range cases {
		if got := MentionsName(tc.text, tc.name); got != tc.want {
			t.Errorf("MentionsName(%q, %q) = %v, want %v", tc.text, tc.name, got, tc.want)
		}
	}
}

func TestStripMentions(t *testing.T) {
	cases := []struct{ text, name, want string }{
		{"@AI hello there", "AI", "hello there"},
		{"hello @AI", "AI", "hello"},
		{"@AI", "AI", ""},
		{"@AI @AI twice", "AI", "twice"},
		{"nothing", "AI", "nothing"},
		{"  spaced   out  ", "AI", "spaced out"},
	}
	for _, tc := range cases {
		if got := StripMentions(tc.text, tc.name); got != tc.want {
			t.Errorf("StripMentions(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestStripPrefix(t *testing.T) {
	if rest, ok := StripPrefix("!ai summarize this", "!ai"); !ok || rest != "summarize this" {
		t.Fatalf("got %q, %v", rest, ok)
	}
	if _, ok := StripPrefix("summarize this", "!ai"); ok {
		t.Fatal("prefix matched without being present")
	}
}

func TestSameActor(t *testing.T) {
	if !SameActor("users/ada", "ada") {
		t.Fatal("prefix should be ignored")
	}
	if !SameActor("bots/BOT-abc", "bot-ABC") {
		t.Fatal("comparison should be case insensitive")
	}
	if SameActor("", "") || SameActor("ada", "bob") {
		t.Fatal("distinct actors matched")
	}
}

func TestSplitMessageRespectsLimit(t *testing.T) {
	text := strings.Repeat("paragraph one\n\n", 40) + strings.Repeat("x", 100)
	chunks := SplitMessage(text, 120)
	if len(chunks) < 2 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		if n := utf8.RuneCountInString(chunk); n > 120 {
			t.Fatalf("chunk %d has %d runes, limit 120", i, n)
		}
		if strings.TrimSpace(chunk) == "" {
			t.Fatalf("chunk %d is empty", i)
		}
	}
	if strings.Join(chunks, "") == "" {
		t.Fatal("chunks lost the content")
	}
}

func TestSplitMessageKeepsShortTextIntact(t *testing.T) {
	chunks := SplitMessage("short", 120)
	if len(chunks) != 1 || chunks[0] != "short" {
		t.Fatalf("got %v", chunks)
	}
	if got := SplitMessage("   ", 120); got != nil {
		t.Fatalf("blank text should produce no chunks, got %v", got)
	}
}

func TestSplitMessageSplitsLongWord(t *testing.T) {
	chunks := SplitMessage(strings.Repeat("a", 250), 100)
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3", len(chunks))
	}
	for _, chunk := range chunks {
		if utf8.RuneCountInString(chunk) > 100 {
			t.Fatalf("chunk too long: %d", utf8.RuneCountInString(chunk))
		}
	}
}

func TestMentionRenderingDoesNotDependOnType(t *testing.T) {
	cases := []struct {
		name  string
		param Parameter
		key   string
		want  string
	}{
		{"bot mention", Parameter{Type: "bot", ID: "bots/bot-1", Name: "AI"}, "mention-bot1", "ping @AI"},
		{"user mention without type", Parameter{ID: "users/ada", Name: "Ada"}, "mention-user1", "ping @Ada"},
		{"call link stays plain", Parameter{Type: "call", ID: "n3xt", Name: "world"}, "mention-call1", "ping world"},
		{"file stays plain", Parameter{Type: "file", ID: "42", Name: "notes.pdf"}, "mention-file1", "ping notes.pdf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Message{
				Message:    "ping {" + tc.key + "}",
				Parameters: map[string]Parameter{tc.key: tc.param},
			}
			if got := m.Text(); got != tc.want {
				t.Fatalf("Text() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMentionTargetsIgnoreCallLinks(t *testing.T) {
	m := Message{
		Message: "{mention-call1}",
		Parameters: map[string]Parameter{
			"mention-call1": {Type: "call", ID: "room-token", Name: "world"},
		},
	}
	if ids := m.MentionTargets(); len(ids) != 0 {
		t.Fatalf("a call link must not look like a mention: %v", ids)
	}
}

func TestDecodeMessageAcceptsEmptyParameterArray(t *testing.T) {
	// Talk json_encodes an empty PHP array, so a message without mentions or
	// rich objects carries "parameters": [] and must not lose its text.
	p := &Payload{Object: Object{Content: `{"message":"hello","parameters":[]}`}}
	message := p.DecodeMessage()
	if message.Text() != "hello" {
		t.Fatalf("Text() = %q, want %q", message.Text(), "hello")
	}
	if message.Message != "hello" {
		t.Fatalf("Message = %q", message.Message)
	}
}

func TestDecodeMessageKeepsPlaceholdersWithObjectParameters(t *testing.T) {
	p := &Payload{Object: Object{Content: `{"message":"hi {mention-bot1}","parameters":{"mention-bot1":{"type":"bot","id":"bots/bot-1","name":"AI"}}}`}}
	if got := p.DecodeMessage().Text(); got != "hi @AI" {
		t.Fatalf("Text() = %q", got)
	}
}

func TestDecodeMessageFallsBackToPlainText(t *testing.T) {
	cases := []string{`hello world`, `"hello world"`, `not json at all`}
	for _, content := range cases {
		p := &Payload{Object: Object{Content: content}}
		if got := p.DecodeMessage().Text(); got != "hello world" && got != "not json at all" {
			t.Fatalf("content %q -> %q", content, got)
		}
	}
}

func TestDecodeMessageDoesNotSwallowJSONFallback(t *testing.T) {
	// A content that is a JSON object but of an unexpected shape must not be
	// eaten by the placeholder pattern and turn into an empty message.
	p := &Payload{Object: Object{Content: `{"body":"hi"}`}}
	if got := p.DecodeMessage().Text(); got == "" {
		t.Fatal("unexpected JSON shape produced an empty message")
	}
}
