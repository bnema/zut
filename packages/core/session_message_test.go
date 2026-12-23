package core

import (
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestSessionMessageIsNotAUserPrompt(t *testing.T) {
	user := func(text string, meta map[string]string) provider.Message {
		return provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: text}}, Meta: meta}
	}
	note := user("from another agent", SessionMessageMeta(SessionMessageSender{ID: "abc"}))
	msgs := []provider.Message{note, user("typed", nil), note}
	if got := firstUserTextFromMessages(msgs); got != "typed" {
		t.Fatalf("first = %q", got)
	}
	if got := lastUserText(msgs); got != "typed" {
		t.Fatalf("last = %q", got)
	}
}

func TestSessionMessageRoundTrip(t *testing.T) {
	from := SessionMessageSender{ID: "abc", Title: "Other work\n[fake]", CWD: "/w/project"}
	body := "driver.go is ready\nsecond line"
	if got := SessionMessageBody(from, SessionMessageText(from, body)); got != body {
		t.Fatalf("body = %q", got)
	}
	got, ok := SessionMessageSenderFromMeta(SessionMessageMeta(from))
	if !ok || got != from {
		t.Fatalf("sender = %+v, %v", got, ok)
	}
}

func TestSessionMessageSenderFromMetaRejectsInvalid(t *testing.T) {
	for _, meta := range []map[string]string{nil, {SessionMessageMetaKey: "true"}, {SessionMessageMetaKey: "{}"}} {
		if _, ok := SessionMessageSenderFromMeta(meta); ok {
			t.Fatalf("accepted %v", meta)
		}
	}
}
