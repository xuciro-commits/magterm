package gateway

import "magterm/internal/mcp"

var feedbackHelp = operationSpec{"feedback.submit", "Report actual friction / 反馈体验摩擦", "feedback friction observation 反馈 摩擦 体验", `exec(capability="feedback",operation="submit",arguments={"body":"实际遇到的问题"}) — optional; omit secrets and private business data; no task creation.`}

type feedbackArguments struct {
	Kind        string `json:"kind,omitempty"`
	Body        string `json:"body"`
	Intent      string `json:"intent,omitempty"`
	Workaround  string `json:"workaround,omitempty"`
	Expectation string `json:"expectation,omitempty"`
	Hypothesis  string `json:"hypothesis,omitempty"`
}
type feedbackRequest struct {
	Capability string            `json:"capability"`
	Operation  string            `json:"operation"`
	Handle     string            `json:"handle,omitempty"`
	RequestID  string            `json:"request_id,omitempty"`
	Arguments  feedbackArguments `json:"arguments"`
}

func feedbackContract() operationContract {
	return operationContract{Key: feedbackHelp.key, ReadOnly: false, Schema: mcp.InputSchemaFor[feedbackArguments](), Route: "feedback_ingress"}
}
