package core

import (
	"reflect"
	"testing"

	"github.com/bnema/zut/packages/provider"
)

func TestRereadPreservesProviderPrefix(t *testing.T) {
	var history, previous []provider.Message
	for _, id := range []string{"first", "second", "third"} {
		result := provider.ToolResultBlock{
			CallID:  id,
			Content: []provider.Content{provider.ImageBlock{Data: []byte(id)}},
			Context: provider.ToolContext{Reads: []provider.ResourceRef{{Key: "/tmp/a.jpg"}}},
		}
		history = append(history, provider.Message{Role: provider.RoleTool, Content: []provider.Content{result}})
		current := projectProviderMessages(history)
		if previous != nil && !reflect.DeepEqual(previous, current[:len(previous)]) {
			t.Fatalf("%s read rewrote the cached prefix", id)
		}
		previous = current
	}
}
