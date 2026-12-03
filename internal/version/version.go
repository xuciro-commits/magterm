package version

// Version is the canonical semantic version shared across Gateway, Relay, and Endpoint binaries.
// Declared as var so release builds can inject -X magterm/internal/version.Version=<semver>.
var Version = "1.2.9"
