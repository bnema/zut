package core

import (
	"testing"
	"time"
)

func TestQueuedMessageKeepsAcceptedTimeAcrossQueues(t *testing.T) {
	accepted := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	first, second := NewAgent(nil, "model", "", nil), NewAgent(nil, "model", "", nil)
	first.QueuePrompt(QueuedMessage{Text: "given", Accepted: accepted})
	before := time.Now()
	first.QueuePrompt(QueuedMessage{Text: "now"})
	drained := first.DrainQueuedMessages()
	if !drained[0].Accepted.Equal(accepted) || drained[1].Accepted.Before(before) {
		t.Fatalf("accepted = %v, %v", drained[0].Accepted, drained[1].Accepted)
	}
	for _, message := range drained {
		second.QueuePrompt(message)
	}
	for i, message := range second.DrainQueuedMessages() {
		if !message.Accepted.Equal(drained[i].Accepted) {
			t.Fatalf("accepted changed: %v, want %v", message.Accepted, drained[i].Accepted)
		}
	}
}
