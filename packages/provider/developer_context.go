package provider

import "strings"

// systemWithDeveloperContext projects host-authored developer messages onto
// providers without a native developer role. Each developer message becomes a
// user message at its original transcript position, wrapped in a
// system-reminder tag. Keeping it in place leaves every earlier block, and the
// top-level system prompt, byte-identical when the host context changes, so the
// provider's prompt-cache prefix survives. Hoisting it into the system prompt
// instead would rewrite the start of the request and invalidate the whole
// cached conversation.
//
// stable is the top-level instruction text. dynamic carries the optional
// model-only Request.SystemContext; adapters place it after their stable cache
// boundary. OpenAI adapters preserve RoleDeveloper natively and do not call
// this helper.
func systemWithDeveloperContext(req Request) (stable, dynamic string, messages []Message) {
	messages = make([]Message, 0, len(req.Messages))
	for _, message := range req.Messages {
		if message.Role != RoleDeveloper {
			messages = append(messages, message)
			continue
		}
		parts := make([]string, 0, len(message.Content))
		for _, block := range message.Content {
			if text, ok := block.(TextBlock); ok && strings.TrimSpace(text.Text) != "" {
				parts = append(parts, text.Text)
			}
		}
		if len(parts) == 0 {
			if len(message.AddedToolNames) > 0 {
				// Keep deferred-tool activation markers that resume trimming
				// may have carried onto this row; the empty message itself is
				// dropped by the provider converters.
				messages = append(messages, Message{Role: RoleUser, Time: message.Time, AddedToolNames: message.AddedToolNames})
			}
			continue
		}
		messages = append(messages, Message{
			Role:           RoleUser,
			Content:        []Content{TextBlock{Text: developerReminder(strings.Join(parts, "\n\n"))}},
			Time:           message.Time,
			AddedToolNames: message.AddedToolNames,
		})
	}
	return strings.TrimSpace(req.System), strings.TrimSpace(req.SystemContext), messages
}

// developerReminder marks host context so the model does not read it as the
// user's own words.
func developerReminder(text string) string {
	return "<system-reminder>\n" + strings.TrimSpace(text) + "\n</system-reminder>"
}
