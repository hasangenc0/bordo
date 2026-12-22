package server

// ChatMessage is an inbound WebSocket message from the client.
type ChatMessage struct {
	Type    string `json:"type"` // "message" | "stop"
	Role    string `json:"role"`
	Content string `json:"content"`
	Token   string `json:"token,omitempty"`
	// ClientID is chosen by the app for each message it sends. The agent answers with an "ack" frame
	// once the message is accepted, and ignores a repeat of an id it has already accepted, so the app
	// can resend after a dropped connection without running the request twice.
	ClientID string `json:"client_id,omitempty"`
	// Images are pictures attached to the message (up to 4; see images.go for the limits).
	Images []ChatImage `json:"images,omitempty"`
}

// WSFrame is an outbound WebSocket frame from the agent.
type WSFrame struct {
	Type     string         `json:"type"`                // "message" | "tool_call" | "tool_result" | "usage" | "done" | "error" | "history" | "running"
	Role     string         `json:"role,omitempty"`      // "assistant" (type=message)
	Content  string         `json:"content,omitempty"`   // type=message or type=error
	ToolName string         `json:"tool_name,omitempty"` // type=tool_call
	Input    map[string]any `json:"input,omitempty"`     // type=tool_call
	Messages any            `json:"messages,omitempty"`  // type=history
	Data     any            `json:"data,omitempty"`      // type=tool_result
	Error    string         `json:"error,omitempty"`     // type=tool_result on failure
	ClientID string         `json:"client_id,omitempty"` // type=ack: the message that was accepted
	Usage    *TurnUsage     `json:"usage,omitempty"`     // type=usage (running total, while the turn works) or type=done (final)
}

// MCPRequest is a tool call posted to /mcp.
type MCPRequest struct {
	Tool   string         `json:"tool"`
	Params map[string]any `json:"params"`
}

// MCPResponse is the result of an MCP tool call.
type MCPResponse struct {
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ActionEvent is emitted over WebSocket after a tool executes.
type ActionEvent struct {
	Type         string `json:"type"` // always "action"
	ActionID     string `json:"action_id"`
	ActionKind   string `json:"action_kind"` // deploy, build, delete, restart, rollback
	ActionTarget string `json:"action_target"`
	ActionStatus string `json:"action_status"` // auto_approved, approved, pending, failed
	ActionTs     int64  `json:"action_ts"`
}
