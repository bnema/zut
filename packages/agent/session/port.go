package session

// Port is the session API shared by local and remote clients. It only composes
// the ports of each concern: code that needs a few of them takes those.
type Port interface {
	StatePort
	TurnPort
	QueuePort
	RequestPort
	ModelPort
	ProfilePort
	SettingsPort
	AdvisorPort
	GoalPort
	WorkspacePort
	ShellPort
	SkillPort
	ExtensionPort
	ResidentPort
	CredentialPort
	TitlePort
	SessionsPort
}

// Handle extends the client port with daemon lifecycle operations.
type Handle interface {
	Port
	LifecyclePort
}
