package modes

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

func jumpTextMsg(role provider.Role, text string) provider.Message {
	return provider.Message{Role: role, Content: []provider.Content{provider.TextBlock{Text: text}}}
}

func TestResolveHitInView(t *testing.T) {
	stored := []provider.Message{
		jumpTextMsg(provider.RoleUser, "hello"),   // 0
		jumpTextMsg(provider.RoleAssistant, "ok"), // 1
		jumpTextMsg(provider.RoleUser, "again"),   // 2
		jumpTextMsg(provider.RoleAssistant, "ok"), // 3
		jumpTextMsg(provider.RoleUser, "target"),  // 4
		jumpTextMsg(provider.RoleAssistant, "ok"), // 5
	}
	fp := core.MessageTextFingerprint
	tool := provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.TextBlock{Text: "synthetic result"}}}

	for _, tc := range []struct {
		name    string
		view    []provider.Message
		fp      uint64
		seq     int
		want    int
		wantOK  bool
		comment string
	}{
		{"plain", stored, fp(stored[4]), 4, 4, true, ""},
		{"duplicate picks nearest", stored, fp(stored[1]), 3, 3, true, "three \"ok\" rows"},
		{"duplicate last", stored, fp(stored[5]), 5, 5, true, ""},
		{"compaction removed head", append([]provider.Message{jumpTextMsg(provider.RoleUser, "summary")}, stored[3:]...), fp(stored[3]), 3, 1, true, ""},
		{"repair inserted tool row", append(append(append([]provider.Message(nil), stored[:2]...), tool), stored[2:]...), fp(stored[3]), 3, 4, true, ""},
		{"hidden row filtered", append(append([]provider.Message(nil), stored[:2]...), stored[3:]...), fp(stored[1]), 1, 1, true, "row 2 hidden"},
		{"missing", stored[3:], fp(stored[0]), 0, -1, false, "compacted away"},
		{"role matters", stored, fp(jumpTextMsg(provider.RoleUser, "ok")), 1, -1, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, ok := resolveHitInView(tc.view, tc.fp, tc.seq, len(stored))
			require.Equal(t, tc.wantOK, ok, tc.comment)
			require.Equal(t, tc.want, idx, tc.comment)
		})
	}
}
