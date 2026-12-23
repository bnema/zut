package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitMessagesInCKeepsOtherLocaleCategories(t *testing.T) {
	require.Equal(t,
		[]string{"LANGUAGE=fr", "LANG=fr_FR.UTF-8", "LC_MESSAGES=C"},
		gitMessagesInC([]string{"LANGUAGE=fr", "LANG=de_DE.UTF-8", "LC_CTYPE=C", "LC_ALL=fr_FR.UTF-8"}))
	require.Equal(t,
		[]string{"LANG=de_DE.UTF-8", "LC_CTYPE=C.UTF-8", "LC_MESSAGES=C"},
		gitMessagesInC([]string{"LANG=de_DE.UTF-8", "LC_CTYPE=C.UTF-8", "LC_MESSAGES=fr_FR.UTF-8"}))
}
