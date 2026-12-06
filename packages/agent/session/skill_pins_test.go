package session

import (
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/stretchr/testify/require"
)

// A /skill: invocation of a pinned skill is name-only; merging the pin must
// keep the pin's path without adding a second entry.
func TestAppendInvokedSkillsFillsMissingPath(t *testing.T) {
	list := []core.RetainedSkill{{Name: "tdd"}}
	got := appendInvokedSkills(list, core.RetainedSkill{Name: "tdd", Path: "/s/tdd/SKILL.md"}, core.RetainedSkill{Name: "go", Path: "/s/go/SKILL.md"})
	require.Equal(t, []core.RetainedSkill{
		{Name: "tdd", Path: "/s/tdd/SKILL.md"},
		{Name: "go", Path: "/s/go/SKILL.md"},
	}, got)

	kept := appendInvokedSkills([]core.RetainedSkill{{Name: "tdd", Path: "/first"}}, core.RetainedSkill{Name: "tdd", Path: "/second"})
	require.Equal(t, []core.RetainedSkill{{Name: "tdd", Path: "/first"}}, kept)
}
