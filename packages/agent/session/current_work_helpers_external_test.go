package session_test

import (
	"errors"
	"strings"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/providermocks"
	"github.com/stretchr/testify/mock"
)

// isCurrentWorkRequest matches the side request for the current work line.
func isCurrentWorkRequest(req provider.Request) bool {
	return strings.HasPrefix(req.System, "You write the status line")
}

// failCurrentWorkExternal makes client fail that side request, which changes nothing.
// Call it before other Stream expectations so they never see the request.
func failCurrentWorkExternal(client *providermocks.MockClient) {
	client.EXPECT().Stream(mock.Anything, mock.MatchedBy(isCurrentWorkRequest)).Return(nil, errors.New("no current work")).Maybe()
}
