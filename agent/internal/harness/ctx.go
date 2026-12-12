package harness

import "context"

type ctxKey int

const (
	keyEvents ctxKey = iota
	keyDepth
	keyExec
)

// WithEvents attaches the run's events to ctx, so tools that start nested loops (sub-agents) can
// report their tool calls to the same client.
func WithEvents(ctx context.Context, ev Events) context.Context {
	return context.WithValue(ctx, keyEvents, ev)
}

// EventsFrom returns the events set by WithEvents, or zero Events.
func EventsFrom(ctx context.Context) Events {
	ev, _ := ctx.Value(keyEvents).(Events)
	return ev
}

func withDepth(ctx context.Context, d int) context.Context {
	return context.WithValue(ctx, keyDepth, d)
}

// Depth is how many sub-agents deep the current loop is (0 for the main agent).
func Depth(ctx context.Context) int {
	d, _ := ctx.Value(keyDepth).(int)
	return d
}

// withExec records the tool executor of the loop that is running, so sub-agents (started by a tool,
// far from the code that built the loop) run their own tool calls through the same approvals.
func withExec(ctx context.Context, e ExecFunc) context.Context {
	return context.WithValue(ctx, keyExec, e)
}

func execFrom(ctx context.Context) ExecFunc {
	e, _ := ctx.Value(keyExec).(ExecFunc)
	return e
}
