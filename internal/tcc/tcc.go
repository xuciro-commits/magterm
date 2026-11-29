package tcc

// Status describes the native OS process responsibility, bundle signature,
// and desktop permission state without spawning any external runtime.
type Status struct {
	Supported             bool   `json:"supported"`
	Platform              string `json:"platform"`
	PID                   int    `json:"pid"`
	ResponsiblePID        int    `json:"responsible_pid"`
	ResponsibleExecutable string `json:"responsible_executable,omitempty"`
	AppBundle             string `json:"app_bundle,omitempty"`
	SigningIdentifier     string `json:"signing_identifier,omitempty"`
	TeamIdentifier        string `json:"team_identifier,omitempty"`
	Accessibility         bool   `json:"accessibility"`
	ScreenCapture         bool   `json:"screen_capture"`
	Requested             bool   `json:"requested"`
}
