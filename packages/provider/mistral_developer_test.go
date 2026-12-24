package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// Mistral rejects a system message after an assistant or tool message; other
// OpenAI-compatible services keep the developer message as it is.
func TestDeveloperMessageAfterToolResultOnTheWire(t *testing.T) {
	text := func(role Role, s string) Message {
		return Message{Role: role, Content: []Content{TextBlock{Text: s}}}
	}
	messages := []Message{
		text(RoleUser, "task"),
		text(RoleDeveloper, "first"),
		{Role: RoleAssistant, Content: []Content{ToolCallBlock{ID: "call1abcd", Name: "read", Arguments: json.RawMessage(`{}`)}}},
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "call1abcd", Content: []Content{TextBlock{Text: "ok"}}}}},
		text(RoleDeveloper, "second"),
		text(RoleDeveloper, "third"),
		text(RoleUser, "next"),
		text(RoleDeveloper, "fourth"),
		text(RoleAssistant, "answer"),
		text(RoleDeveloper, "fifth"),
	}
	reminder := func(s string) string { return "<system-reminder>\n" + s + "\n</system-reminder>" }

	for _, tc := range []struct {
		name  string
		make  func(url string) Client
		roles []string
		after map[int]string
	}{
		{"mistral", func(url string) Client { return NewMistral("synthetic-key", url) },
			[]string{"user", "system", "assistant", "tool", "user", "user", "user", "system", "assistant", "user"},
			map[int]string{4: reminder("second"), 5: reminder("third"), 9: reminder("fifth")}},
		{"other", func(url string) Client { return NewOpenAICompat("groq", "synthetic-key", url, "") },
			[]string{"user", "developer", "assistant", "tool", "developer", "developer", "user", "developer", "assistant", "developer"},
			map[int]string{4: "second", 5: "third", 9: "fifth"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make(chan []byte, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies <- body
				w.Header().Set("content-type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			events, err := tc.make(srv.URL).Stream(context.Background(), Request{Model: "test-model", Messages: messages})
			if err != nil {
				t.Fatal(err)
			}
			for range events {
			}
			var wire struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(<-bodies, &wire); err != nil {
				t.Fatal(err)
			}
			var roles []string
			for _, m := range wire.Messages {
				roles = append(roles, m.Role)
			}
			if !slices.Equal(roles, tc.roles) {
				t.Fatalf("roles = %v, want %v", roles, tc.roles)
			}
			for i, want := range tc.after {
				if got := wire.Messages[i].Content; got != want {
					t.Errorf("content %d = %q, want %q", i, got, want)
				}
			}
		})
	}
}
