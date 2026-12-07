package version

// Component versions describe the installed executable, not the wire contract.
// Advance a component only when its own implementation changes. Release tags
// identify a signed distribution snapshot and are not compatibility checks.
const (
	AgentVersion  = "1.2.32"
	RelayVersion  = "1.2.28"
	RelayProtocol = "2"
	// AgentRelease selects an immutable, signed distribution containing AgentVersion.
	AgentRelease = "1.2.32"
)
