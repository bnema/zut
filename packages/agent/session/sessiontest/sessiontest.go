// Package sessiontest composes the generated port mocks into the whole
// session.Port and session.Handle, for code under test that takes those. Set
// expectations on the mock of the port concerned:
//
//	port := sessiontest.NewPort(t)
//	port.MockTurnPort.EXPECT().Abort(mock.Anything).Return(nil)
package sessiontest

import (
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/session/sessionmocks"
	"github.com/stretchr/testify/mock"
)

var (
	_ session.Port   = (*Port)(nil)
	_ session.Handle = (*Handle)(nil)
)

// TestingT is the part of *testing.T that the mocks need.
type TestingT interface {
	mock.TestingT
	Cleanup(func())
}

// Port implements session.Port with one mock per port.
type Port struct {
	*sessionmocks.MockStatePort
	*sessionmocks.MockTurnPort
	*sessionmocks.MockQueuePort
	*sessionmocks.MockRequestPort
	*sessionmocks.MockModelPort
	*sessionmocks.MockProfilePort
	*sessionmocks.MockSettingsPort
	*sessionmocks.MockAdvisorPort
	*sessionmocks.MockGoalPort
	*sessionmocks.MockWorkspacePort
	*sessionmocks.MockShellPort
	*sessionmocks.MockSkillPort
	*sessionmocks.MockExtensionPort
	*sessionmocks.MockResidentPort
	*sessionmocks.MockCredentialPort
	*sessionmocks.MockTitlePort
	*sessionmocks.MockSessionsPort
}

// NewPort returns a Port whose mocks check their expectations when t ends.
func NewPort(t TestingT) *Port {
	return &Port{
		MockStatePort:      sessionmocks.NewMockStatePort(t),
		MockTurnPort:       sessionmocks.NewMockTurnPort(t),
		MockQueuePort:      sessionmocks.NewMockQueuePort(t),
		MockRequestPort:    sessionmocks.NewMockRequestPort(t),
		MockModelPort:      sessionmocks.NewMockModelPort(t),
		MockProfilePort:    sessionmocks.NewMockProfilePort(t),
		MockSettingsPort:   sessionmocks.NewMockSettingsPort(t),
		MockAdvisorPort:    sessionmocks.NewMockAdvisorPort(t),
		MockGoalPort:       sessionmocks.NewMockGoalPort(t),
		MockWorkspacePort:  sessionmocks.NewMockWorkspacePort(t),
		MockShellPort:      sessionmocks.NewMockShellPort(t),
		MockSkillPort:      sessionmocks.NewMockSkillPort(t),
		MockExtensionPort:  sessionmocks.NewMockExtensionPort(t),
		MockResidentPort:   sessionmocks.NewMockResidentPort(t),
		MockCredentialPort: sessionmocks.NewMockCredentialPort(t),
		MockTitlePort:      sessionmocks.NewMockTitlePort(t),
		MockSessionsPort:   sessionmocks.NewMockSessionsPort(t),
	}
}

// lifecycle puts its mock at the depth of the others. Embedded in Handle
// directly, its EXPECT and Assert methods would pass for those of the whole
// Handle, and an assertion on another port would check nothing.
type lifecycle struct {
	*sessionmocks.MockLifecyclePort
}

// Handle implements session.Handle with one mock per port.
type Handle struct {
	*Port
	lifecycle
}

// NewHandle returns a Handle whose mocks check their expectations when t ends.
func NewHandle(t TestingT) *Handle {
	return &Handle{Port: NewPort(t), lifecycle: lifecycle{sessionmocks.NewMockLifecyclePort(t)}}
}
