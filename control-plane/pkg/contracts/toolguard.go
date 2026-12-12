package contracts

import "context"

// ToolCall is one tool call an agent is about to make, as a ToolCallGuard sees it.
type ToolCall struct {
	Kitchen   string
	Agent     string
	Session   string // the conversation the call belongs to; the run's trace id when there is no session
	Tool      string
	Arguments map[string]any
}

// ToolGuardDecision is a guard's answer for one call. A call that is not allowed is not run; Reason is
// what the agent sees as the tool's error, so it can correct itself.
type ToolGuardDecision struct {
	Allow  bool
	Reason string
}

// ToolCallGuard is an extension point around every tool call the executor runs: Before decides whether
// it runs, After sees its outcome. The community edition installs none, and with none installed nothing
// changes. An edition may install one to hold live calls to rules it knows (see SetToolCallGuard).
type ToolCallGuard interface {
	Before(ctx context.Context, call ToolCall) ToolGuardDecision
	After(ctx context.Context, call ToolCall, result string, isError bool)
}

type toolCallSessionKey struct{}

// WithToolCallSession records which conversation the tool calls made under ctx belong to.
func WithToolCallSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, toolCallSessionKey{}, session)
}

// ToolCallSession returns the conversation WithToolCallSession recorded, or "".
func ToolCallSession(ctx context.Context) string {
	s, _ := ctx.Value(toolCallSessionKey{}).(string)
	return s
}
