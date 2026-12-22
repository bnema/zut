package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
)

type titleTestClient struct {
	request provider.Request
	events  []provider.Event
	err     error
}

func (c *titleTestClient) Name() string { return "title-test" }

func (c *titleTestClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.request = req
	if c.err != nil {
		return nil, c.err
	}
	out := make(chan provider.Event, len(c.events))
	for _, event := range c.events {
		out <- event
	}
	close(out)
	return out, nil
}

type blockingTitleClient struct {
	started chan struct{}
}

func (c *blockingTitleClient) Name() string { return "blocking-title" }

func (c *blockingTitleClient) Stream(ctx context.Context, _ provider.Request) (<-chan provider.Event, error) {
	close(c.started)
	out := make(chan provider.Event)
	go func() {
		<-ctx.Done()
		close(out)
	}()
	return out, nil
}

func TestGenerateSessionTitleUsesAHiddenMinimalRequest(t *testing.T) {
	client := &titleTestClient{events: []provider.Event{
		provider.EventTextDelta{Delta: "Fix "},
		provider.EventTextDelta{Delta: "login flow"},
		provider.EventDone{Stop: provider.StopEnd},
	}}

	got, err := GenerateSessionTitle(context.Background(), client, "test-model", "Please fix the login flow")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Fix login flow" {
		t.Fatalf("title = %q, want %q", got, "Fix login flow")
	}
	if client.request.Model != "test-model" {
		t.Fatalf("model = %q, want test-model", client.request.Model)
	}
	if client.request.System == "" {
		t.Fatal("title request has no system instruction")
	}
	if len(client.request.Tools) != 0 {
		t.Fatalf("title request advertised %d tools, want none", len(client.request.Tools))
	}
	if client.request.MaxTokens != 16 {
		t.Fatalf("max tokens = %d, want 16", client.request.MaxTokens)
	}
	if len(client.request.Messages) != 1 || client.request.Messages[0].Role != provider.RoleUser {
		t.Fatalf("title request messages = %#v, want one user message", client.request.Messages)
	}
}

func TestGenerateSessionTitleFallsBackToFinalMessageWhenNoDeltas(t *testing.T) {
	client := &titleTestClient{events: []provider.Event{
		provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "Title: \"Review API\""}},
		}},
	}}

	got, err := GenerateSessionTitle(context.Background(), client, "test-model", "Review the API")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Review API" {
		t.Fatalf("title = %q, want %q", got, "Review API")
	}
}

func TestGenerateSessionTitlePropagatesStreamErrors(t *testing.T) {
	want := errors.New("provider unavailable")
	client := &titleTestClient{events: []provider.Event{
		provider.EventDone{Stop: provider.StopError, Err: want},
	}}
	if _, err := GenerateSessionTitle(context.Background(), client, "test-model", "Do work"); !errors.Is(err, want) {
		t.Fatalf("error = %v, want wrapped %v", err, want)
	}
}

func TestGenerateSessionTitleRejectsIncompleteStream(t *testing.T) {
	client := &titleTestClient{}
	if _, err := GenerateSessionTitle(context.Background(), client, "test-model", "Do work"); err == nil {
		t.Fatal("incomplete stream returned nil error")
	}
}

func TestGenerateSessionTitleStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &blockingTitleClient{started: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := GenerateSessionTitle(ctx, client, "test-model", "Do work")
		result <- err
	}()
	<-client.started
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("title generation did not stop after context cancellation")
	}
}

func TestNormalizeSessionTitleIsConciseAndSafe(t *testing.T) {
	got := NormalizeSessionTitle("\n  Title: `A very long title that needs to be shortened because it is too long`  ")
	if got != "A very long title that needs to be shor…" {
		t.Fatalf("normalized title = %q", got)
	}
	if len([]rune(got)) != SessionTitleMaxChars {
		t.Fatalf("normalized title rune count = %d, want %d", len([]rune(got)), SessionTitleMaxChars)
	}
}

func TestOpenSessionRestoresAppendOnlyTitle(t *testing.T) {
	root := t.TempDir()
	session, err := NewSession(root, "/workspace", "test", "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "work"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.UpdateTitle("Fix login"); err != nil {
		t.Fatal(err)
	}
	path := session.Path
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, _, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Title != "Fix login" {
		t.Fatalf("restored title = %q, want %q", reopened.Title, "Fix login")
	}
	if reopened.Meta.Title != "" {
		t.Fatalf("meta title = %q, want append-only meta title to remain empty", reopened.Meta.Title)
	}
}

func TestDescribeSessionRenamed(t *testing.T) {
	newSession := func(t *testing.T) *Session {
		t.Helper()
		s, err := NewSession(t.TempDir(), t.TempDir(), "test", "test-model", "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendMessage(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "work"}}}); err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("user rename", func(t *testing.T) {
		s := newSession(t)
		path := s.Path
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := RenameSession(path, "Chosen title"); err != nil {
			t.Fatal(err)
		}
		summary := DescribeSession(path)
		if !summary.Renamed || summary.Title != "Chosen title" {
			t.Fatalf("summary = %+v, want explicit title", summary)
		}
	})
	t.Run("generated then user rename", func(t *testing.T) {
		s := newSession(t)
		if err := s.UpdateTitle("Generated title"); err != nil {
			t.Fatal(err)
		}
		path := s.Path
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := RenameSession(path, "Final user title"); err != nil {
			t.Fatal(err)
		}
		summary := DescribeSession(path)
		if !summary.Renamed || summary.Title != "Final user title" {
			t.Fatalf("summary = %+v, want final explicit title", summary)
		}
	})
	t.Run("user rename of a running session", func(t *testing.T) {
		s := newSession(t)
		if err := RenameSession(s.Path, "Chosen title"); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateTitle("Chosen title"); err != nil {
			t.Fatal(err)
		}
		path := s.Path
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if summary := DescribeSession(path); !summary.Renamed || summary.Title != "Chosen title" {
			t.Fatalf("summary = %+v, want explicit title", summary)
		}
	})
	t.Run("generated title", func(t *testing.T) {
		s := newSession(t)
		if err := s.UpdateTitle("Generated title"); err != nil {
			t.Fatal(err)
		}
		path := s.Path
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		summary := DescribeSession(path)
		if summary.Renamed || summary.Title != "Generated title" {
			t.Fatalf("summary = %+v, want generated title", summary)
		}
	})
	t.Run("no title", func(t *testing.T) {
		s := newSession(t)
		path := s.Path
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if summary := DescribeSession(path); summary.Renamed || summary.Title != "" {
			t.Fatalf("summary = %+v, want no title", summary)
		}
	})
}

func TestDescribeSessionRenamedAfterBranchCompaction(t *testing.T) {
	root, cwd := t.TempDir(), t.TempDir()
	message := func(text string) provider.Message {
		return provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: text}}}
	}
	s, err := NewSession(root, cwd, "test", "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := s.AppendMessage(message("work")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path, err := BranchSessionHidden(s.Path, root, cwd, "test", 10)
	if err != nil {
		t.Fatal(err)
	}
	branch, _, err := OpenSession(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := branch.AppendCompaction([]provider.Message{message("summary")}); err != nil {
		t.Fatal(err)
	}
	if err := branch.AppendMessage(message("next")); err != nil {
		t.Fatal(err)
	}
	if err := branch.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RenameSession(path, "Chosen title"); err != nil {
		t.Fatal(err)
	}
	if summary := DescribeSession(path); !summary.Renamed || summary.Title != "Chosen title" {
		t.Fatalf("summary = %+v, want explicit title", summary)
	}
}

// Rows above the writer's buffer size must not be split around a rename.
func TestRenameDuringLargeWritesKeepsRowsWhole(t *testing.T) {
	s, err := NewSession(t.TempDir(), t.TempDir(), "test", "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}
	large := provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("x", 8<<10)}}}
	if err := s.AppendMessage(large); err != nil {
		t.Fatal(err)
	}
	const n = 300
	// One rename before the next write: without O_APPEND that write lands on
	// the rename row, whatever the goroutines below do.
	if err := RenameSession(s.Path, "Chosen title"); err != nil {
		t.Fatal(err)
	}
	renamed := make(chan error, 1)
	go func() {
		for range n - 1 {
			if err := RenameSession(s.Path, "Chosen title"); err != nil {
				renamed <- err
				return
			}
		}
		renamed <- nil
	}()
	for range n {
		if err := s.AppendMessage(large); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSessionSnapshot(s.Path)
	if err != nil || len(snapshot.Messages) != n+1 {
		t.Fatalf("messages = %d, %v; want %d", len(snapshot.Messages), err, n+1)
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	renames := 0
	for i, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		var row struct{ Type, Title string }
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatalf("row %d is not whole: %v", i, err)
		}
		if row.Type == "rename" && row.Title == "Chosen title" {
			renames++
		}
	}
	if renames != n {
		t.Fatalf("rename rows = %d, want %d", renames, n)
	}
}

func TestUpdateTitleLeavesMemoryUnchangedWhenWriteFails(t *testing.T) {
	root := t.TempDir()
	session, err := NewSession(root, "/workspace", "test", "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.AppendMessage(provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "work"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	if err := session.UpdateTitle("unwritten title"); err == nil {
		t.Fatal("UpdateTitle returned nil after the session writer was closed")
	}
	if session.Title != "" {
		t.Fatalf("in-memory title = %q after failed write, want empty", session.Title)
	}
}

func TestNormalizeSessionTitlePreservesUnicodeBoundaries(t *testing.T) {
	got := NormalizeSessionTitle("éééééééééééééééééééééééééééééééééééééééééééé")
	if len([]rune(got)) != SessionTitleMaxChars {
		t.Fatalf("rune count = %d, want %d", len([]rune(got)), SessionTitleMaxChars)
	}
	if !json.Valid([]byte(`"` + got + `"`)) {
		t.Fatalf("normalized unicode title is not valid UTF-8 JSON: %q", got)
	}
}
