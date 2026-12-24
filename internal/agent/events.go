package agent

import "time"

// EventKind identifies a lifecycle event emitted by the Orchestrator.
type EventKind string

const (
	// PhaseThinking is shown while waiting for a provider response.
	PhaseThinking = "Thinking"
	// PhaseInspecting is shown while read-only tools run.
	PhaseInspecting = "Inspecting system"
	// PhaseResponding is shown after the first streamed model delta.
	PhaseResponding = "Writing response"
	// PhaseWriting is shown while file writes run.
	PhaseWriting = "Writing file"
	// PhaseMutating is shown while an approved host mutation runs.
	PhaseMutating = "Mutating system"
	// PhaseVerifying is shown while the harness verifies completion.
	PhaseVerifying = "Verifying"
	// PhaseDone is shown after a run finishes.
	PhaseDone = "Done"
)

const (
	EventRunStart      EventKind = "run_start"
	EventPhase         EventKind = "phase"
	EventModelRequest  EventKind = "model_request"
	EventFirstToken    EventKind = "first_token"
	EventThinkingDelta EventKind = "thinking_delta"
	EventResponseDelta EventKind = "response_delta"
	EventSummaryDelta  EventKind = "summary_delta"
	EventModelDone     EventKind = "model_done"
	EventToolStart     EventKind = "tool_start"
	EventToolDone      EventKind = "tool_done"
	EventRunDone       EventKind = "run_done"
	EventVerbose       EventKind = "verbose"
)

// Event carries runtime telemetry and opt-in live streamed text to an
// Observer. Streamed text is limited to incremental model output; raw tool
// output and full tool arguments are never attached. Observers must sanitize
// Text before writing it to a terminal.
type Event struct {
	Kind      EventKind
	Timestamp time.Time

	Phase  string
	Detail string
	Status string
	Text   string

	Turn     int
	MaxTurns int

	Duration   time.Duration
	FirstToken time.Duration

	Model string
	Pack  string

	ToolName     string
	Commands     []string
	CommandCount int
	ExitCode     int
	Err          string

	OutputLines int
	OutputBytes int

	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	CachedTokens     int
	ReasoningTokens  int
	TokensEstimated  bool

	Stats Stats
}

// Observer receives Orchestrator lifecycle events. Observers must be safe for
// use from the orchestrator goroutine; the default observer is nil (no output).
type Observer interface {
	Observe(Event)
}

// ObserverFunc adapts a function to the Observer interface.
type ObserverFunc func(Event)

// Observe calls f(e).
func (f ObserverFunc) Observe(e Event) {
	if f != nil {
		f(e)
	}
}

// Stats is a snapshot of orchestrator telemetry for one Run invocation.
type Stats struct {
	ModelRequests     int
	ToolCalls         int
	PromptTokens      int
	CompletionTokens  int
	TotalTokens       int
	CachedTokens      int
	ReasoningTokens   int
	TokensEstimated   bool
	FirstTokenLatency time.Duration
	Duration          time.Duration
}

// WithObserver attaches an observer that receives lifecycle events.
func WithObserver(observer Observer) Option {
	return func(o *Orchestrator) { o.observer = observer }
}

// Stats returns a snapshot of the current run telemetry.
func (o *Orchestrator) Stats() Stats {
	stats := o.stats
	stats.TotalTokens = stats.PromptTokens + stats.CompletionTokens
	if o.runFinishedDuration > 0 {
		stats.Duration = o.runFinishedDuration
	} else if !o.runStarted.IsZero() {
		stats.Duration = time.Since(o.runStarted)
	}
	return stats
}

func (o *Orchestrator) observe(ev Event) {
	if o.observer == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	o.observer.Observe(ev)
}
