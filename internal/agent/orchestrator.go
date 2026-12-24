// Package agent provides the LLM agent orchestration pipeline: single-turn
// pre-flight (fingerprint → route → context_cmd) followed by a multi-step
// streaming tool-calling loop with cancellation support.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sashabaranov/go-openai"
	"github.com/sm-me-dev/lnta/internal/audit"
	"github.com/sm-me-dev/lnta/internal/fingerprint"
	"github.com/sm-me-dev/lnta/internal/packs"
	"github.com/sm-me-dev/lnta/internal/sandbox"
	"github.com/sm-me-dev/lnta/internal/transport"
)

// LLMClient is the abstraction over the chat completions API. It is kept as an
// interface so the orchestrator can be tested with a mock client and so any
// OpenAI-compatible backend (OpenAI, OpenRouter, Ollama, Anthropic proxy,
// Gemini) can be used.
type LLMClient interface {
	// ChatCompletionStream streams a chat completion. It returns a stream
	// reader and an error. The caller drains the stream via Recv() until
	// io.EOF, then closes it.
	ChatCompletionStream(ctx context.Context, req openai.ChatCompletionRequest) (ChatStream, error)
}

// ChatStream is the small subset of *openai.ChatCompletionStream needed by the
// orchestrator. It is an interface (rather than the concrete type) so tests and
// external callers can provide a fake stream; the real *openai.ChatCompletionStream
// satisfies it.
type ChatStream interface {
	Recv() (openai.ChatCompletionStreamResponse, error)
	Close() error
}

// openaiClient wraps sashabaranov/go-openai's Client to satisfy LLMClient.
type openaiClient struct {
	client *openai.Client
}

func (c *openaiClient) ChatCompletionStream(ctx context.Context, req openai.ChatCompletionRequest) (ChatStream, error) {
	return c.client.CreateChatCompletionStream(ctx, req)
}

// Orchestrator runs the agent loop for a single user prompt.
type Orchestrator struct {
	client LLMClient
	router *packs.Router
	tools  map[string]Tool
	config *Config

	runID       string
	cwd         string
	projectRoot string
	approve     ApproveFunc
	maxTurns    int
	dryRun      bool

	sysCtx   fingerprint.SystemContext
	prepared *preparedRun

	// Executor for command execution (local or SSH)
	executor transport.TargetExecutor

	// Budget tracking for runaway loop and token budget circuit breaker.
	budgetTracker *BudgetTracker

	// Run summary collection for time-machine TUI.
	runCollector  *audit.RunSummaryCollector
	commandOnly   bool
	mutations     map[string]struct{}
	history       []ConversationTurn
	historyBudget int

	observer            Observer
	stats               Stats
	runStarted          time.Time
	runFinishedDuration time.Duration
}

// ConversationTurn is a completed user/assistant exchange retained by chat mode.
type ConversationTurn struct {
	User      string
	Assistant string
}

// Option configures an Orchestrator.
type Option func(*Orchestrator)

type preparedRun struct {
	system fingerprint.SystemContext
	pack   packs.Pack
}

// WithPreparedRun supplies a system fingerprint and pack already selected by
// the CLI, avoiding duplicate fingerprinting and routing within one run.
func WithPreparedRun(system fingerprint.SystemContext, pack packs.Pack) Option {
	pack.AllowedPaths = append([]string(nil), pack.AllowedPaths...)
	pack.RequiredBins = append([]string(nil), pack.RequiredBins...)
	pack.Triggers = append([]string(nil), pack.Triggers...)
	return func(o *Orchestrator) { o.prepared = &preparedRun{system: system, pack: pack} }
}

// WithRunID sets the run identifier used for snapshots and audit logs.
func WithRunID(id string) Option {
	return func(o *Orchestrator) { o.runID = id }
}

// WithCWD sets the working directory for sandboxed commands.
func WithCWD(dir string) Option {
	return func(o *Orchestrator) { o.cwd = dir }
}

// WithProjectRoot sets the immutable local project boundary used for
// credential scanning and working-directory validation.
func WithProjectRoot(dir string) Option {
	return func(o *Orchestrator) { o.projectRoot = dir }
}

// WithApprove sets the mutate_system approval callback.
func WithApprove(fn ApproveFunc) Option {
	return func(o *Orchestrator) { o.approve = fn }
}

// WithMaxTurns sets the maximum number of tool-calling turns.
func WithMaxTurns(n int) Option {
	return func(o *Orchestrator) {
		if n > 0 && n <= 24 {
			o.maxTurns = n
		}
	}
}

// WithConfig sets the LLM config (model, temperature, ...).
func WithConfig(cfg *Config) Option {
	return func(o *Orchestrator) { o.config = cfg }
}

// WithConversationHistory adds bounded completed exchanges before the current
// prompt. Pack routing and verification still run independently for each Run.
func WithConversationHistory(history []ConversationTurn, tokenBudget int) Option {
	return func(o *Orchestrator) {
		o.historyBudget = tokenBudget
		o.history = BoundConversationHistory(history, tokenBudget)
	}
}

// BoundConversationHistory retains the newest whole exchanges that fit the
// approximate token budget. Three UTF-8 bytes per token is a conservative
// bound for the retained text; role framing is charged eight tokens per turn.
func BoundConversationHistory(history []ConversationTurn, tokenBudget int) []ConversationTurn {
	if tokenBudget <= 0 || len(history) == 0 {
		return nil
	}
	remaining := tokenBudget
	start := len(history)
	for start > 0 {
		turn := history[start-1]
		cost := (len(turn.User)+len(turn.Assistant)+2)/3 + 8
		if cost > remaining {
			break
		}
		remaining -= cost
		start--
	}
	return append([]ConversationTurn(nil), history[start:]...)
}

// RunID returns the active run identifier.
func (o *Orchestrator) RunID() string {
	return o.runID
}

// SetExitCode persists the final CLI outcome on the run summary.
func (o *Orchestrator) SetExitCode(code int) {
	if o.runCollector != nil {
		o.runCollector.SetExitCode(code)
		_ = o.runCollector.Save()
	}
}

// RunSummary returns the current snapshot of the run summary if available.
func (o *Orchestrator) RunSummary() *audit.RunSummary {
	if o.runCollector != nil {
		return o.runCollector.Snapshot()
	}
	return nil
}

// NewOpenAIClient builds an LLMClient backed by sashabaranov/go-openai using the
// given config. It supports any OpenAI-compatible endpoint (OpenAI, OpenRouter,
// Ollama, Anthropic proxy, Gemini).
func NewOpenAIClient(cfg *Config) (LLMClient, error) {
	cliCfg := openai.DefaultConfig(cfg.APIKey)
	cliCfg.BaseURL = cfg.BaseURL
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	cliCfg.HTTPClient = newStreamHTTPClient(timeout)
	client := openai.NewClientWithConfig(cliCfg)
	return &openaiClient{client: client}, nil
}

// NewOllamaClient builds an LLMClient pointed at a local Ollama server's
// OpenAI-compatible endpoint (http://127.0.0.1:11434/v1). No API key is
// required — Ollama does not authenticate local calls. This enables 100%
// offline execution for airgapped sysadmin tasks.
func NewOllamaClient(model string) (LLMClient, error) {
	cliCfg := openai.DefaultConfig("")
	cliCfg.BaseURL = ollamaBaseURL
	cliCfg.HTTPClient = newStreamHTTPClient(90 * time.Second)
	client := openai.NewClientWithConfig(cliCfg)
	// Override the default model so callers can use WithConfig(Model=model).
	return &openaiClient{client: client}, nil
}

// WithDryRun enables dry-run mode: file writes become diff-only previews and
// host mutations are blocked.
func WithDryRun(dry bool) Option {
	return func(o *Orchestrator) { o.dryRun = dry }
}

// WithAllowedTools restricts the registered tools to the given names (used by
// --explain mode, which removes write_scoped_file and mutate_system).
func WithAllowedTools(names []string) Option {
	return func(o *Orchestrator) {
		allowed := make(map[string]bool, len(names))
		for _, n := range names {
			allowed[n] = true
		}
		filtered := make(map[string]Tool)
		for _, t := range toolByName(CoreTools()) {
			if allowed[t.Name] {
				filtered[t.Name] = t
			}
		}
		o.tools = filtered
	}
}

// WithExecutor sets the target executor (local or SSH).
func WithExecutor(exec transport.TargetExecutor) Option {
	return func(o *Orchestrator) { o.executor = exec }
}

// New constructs an Orchestrator with the four core tools registered.
func New(client LLMClient, router *packs.Router, opts ...Option) *Orchestrator {
	o := &Orchestrator{
		client:        client,
		router:        router,
		tools:         toolByName(CoreTools()),
		maxTurns:      defaultMaxTurns,
		runID:         "run-" + time.Now().UTC().Format("20060102T150405"),
		cwd:           ".",
		approve:       DefaultApprove,
		budgetTracker: NewBudgetTracker(),
	}
	for _, opt := range opts {
		opt(o)
	}
	// Default to local executor if not set. Allowed paths are unknown at
	// construction time (the pack arrives per-tool-call via deps.Pass), so an
	// empty list fails closed: direct executor writes are denied unless a
	// caller configures allowed paths. WithExecutor is always used in practice.
	if o.executor == nil {
		o.executor = transport.NewLocalExecutor(o.runID, o.cwd, nil, o.projectRoot)
	}
	return o
}

// Run executes the full pipeline:
//
//	Step 1: collect SystemContext (<5ms)
//	Step 2: route prompt to best InstructionPack (<2ms)
//	Step 3: run the pack's context_cmd inside RunReadOnly
//	Step 4: construct the slim System Prompt
//	Step 5: streaming tool-calling loop with cancellation support
//
// It returns a human-readable summary of the outcome. If the context is
// cancelled (SIGINT / Ctrl+C), it returns immediately with a cancellation
// error.
func (o *Orchestrator) Run(ctx context.Context, prompt string, pipeContext string, commandOnly bool) (result string, err error) {
	o.beginRun()
	defer func() { o.finishRun(result, err) }()

	o.commandOnly = commandOnly
	o.budgetTracker.Reset()
	o.mutations = make(map[string]struct{})
	var sysCtx fingerprint.SystemContext
	var pack packs.Pack
	var routedIn time.Duration
	if o.prepared != nil {
		sysCtx, pack = o.prepared.system, o.prepared.pack
		o.observe(Event{Kind: EventPhase, Phase: "Preparing context"})
	} else {
		// Library callers without prepared context retain the original behavior.
		o.observe(Event{Kind: EventPhase, Phase: "Gathering context"})
		start := time.Now()
		var err error
		sysCtx, err = fingerprint.Fingerprint()
		if err != nil {
			return "", fmt.Errorf("fingerprint: %w", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Millisecond {
			o.observe(Event{Kind: EventVerbose, Detail: fmt.Sprintf("fingerprint took %s (>5ms)", elapsed)})
		}
		routeStart := time.Now()
		if o.router == nil {
			return "", fmt.Errorf("route: no instruction pack router configured")
		}
		selected, err := o.router.SelectPacks(prompt, sysCtx)
		if err != nil {
			return "", fmt.Errorf("route: %w", err)
		}
		if len(selected) == 0 {
			return "", fmt.Errorf("route: no instruction pack selected")
		}
		pack = selected[0]
		routedIn = time.Since(routeStart)
	}
	o.sysCtx = sysCtx
	o.observe(Event{
		Kind:  EventVerbose,
		Pack:  pack.ID,
		Model: o.model(),
		Detail: fmt.Sprintf("pack=%s (routed in %s) model=%s",
			pack.ID, routedIn.Round(time.Millisecond), o.model()),
	})
	o.observe(Event{Kind: EventPhase, Phase: "Planning", Detail: pack.ID})

	// Initialize run summary collector for time-machine TUI.
	o.runCollector = audit.NewRunSummaryCollector(o.runID, prompt, pack.ID, o.cwd)

	// Step 3: Run the pack's context_cmd inside RunReadOnly so the LLM starts
	// Turn 1 already knowing the ground truth.
	var contextOutput string
	if pack.ContextCmd != "" && pack.ContextCmd != "true" {
		ctxStart := time.Now()
		res, rerr := o.executor.RunReadOnly(ctx, pack.ContextCmd, o.projectRoot, o.cwd, 0)
		ctxDuration := time.Since(ctxStart)
		if rerr != nil || res.ExitCode != 0 {
			contextOutput = fmt.Sprintf("[context_cmd produced no output: %v] %s", rerr, res.Stderr)
		} else {
			contextOutput = strings.TrimSpace(res.Stdout)
		}
		o.observe(Event{
			Kind:         EventVerbose,
			ToolName:     "context_cmd",
			Commands:     []string{pack.ContextCmd},
			CommandCount: 1,
			Duration:     ctxDuration,
			ExitCode:     res.ExitCode,
			Err:          errorString(rerr),
			Detail: fmt.Sprintf("context_cmd=%s (exit %d, %s)",
				pack.ContextCmd, res.ExitCode, ctxDuration.Round(time.Millisecond)),
		})
		// Record context_cmd as a command execution
		o.runCollector.RecordCommand(audit.CommandRecord{
			Command:   pack.ContextCmd,
			ExitCode:  res.ExitCode,
			Stdout:    res.Stdout,
			Stderr:    res.Stderr,
			Timestamp: time.Now().UTC(),
			Source:    "context_cmd",
			Truncated: res.Truncated,
		})
	}

	// Step 4: Construct the slim System Prompt.
	systemPrompt := buildSystemPrompt(sysCtx, pack, contextOutput, pipeContext, commandOnly)

	// Step 5: Streaming tool-calling loop with cancellation support.
	result, err = o.runLoop(ctx, systemPrompt, prompt, pack)
	return result, err
}

func (o *Orchestrator) beginRun() {
	o.stats = Stats{}
	o.runStarted = time.Now()
	o.runFinishedDuration = 0
	o.observe(Event{Kind: EventRunStart, Model: o.model()})
}

func (o *Orchestrator) finishRun(result string, err error) {
	duration := time.Since(o.runStarted)
	o.runFinishedDuration = duration
	o.stats.Duration = duration
	if o.runCollector != nil {
		o.runCollector.SetDuration(duration)
		_ = o.runCollector.Save()
	}
	o.observe(Event{
		Kind:     EventRunDone,
		Phase:    PhaseDone,
		Status:   runOutcomeStatus(result, err),
		Duration: duration,
		Err:      errorString(err),
		Stats:    o.Stats(),
	})
}

func runOutcomeStatus(result string, err error) string {
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "cancelled") || strings.Contains(strings.ToLower(err.Error()), "canceled") {
			return "cancelled"
		}
		return "failed"
	}
	switch {
	case strings.HasPrefix(result, "TASK_COMPLETE:"):
		return "completed"
	case strings.HasPrefix(result, "TASK_COMPLETE_UNVERIFIED:"):
		return "unverified"
	case strings.HasPrefix(result, "TASK_BLOCKED:"), strings.HasPrefix(result, "INSPECT_BLOCKED:"):
		return "blocked"
	case strings.Contains(result, "HARNESS_VERIFICATION_FAILED"), strings.Contains(result, "HARNESS_VERIFICATION_UNAVAILABLE"):
		return "failed"
	default:
		return "completed"
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// runLoop executes the multi-turn streaming tool-calling loop.
func (o *Orchestrator) runLoop(ctx context.Context, systemPrompt, userPrompt string, pack packs.Pack) (string, error) {
	toolDefs := openaiTools(values(o.tools))

	messages := []openai.ChatCompletionMessage{
		{Role: openai.ChatMessageRoleSystem, Content: systemPrompt},
	}
	for _, turn := range BoundConversationHistory(o.history, o.historyBudget) {
		messages = append(messages,
			openai.ChatCompletionMessage{Role: openai.ChatMessageRoleUser, Content: turn.User},
			openai.ChatCompletionMessage{Role: openai.ChatMessageRoleAssistant, Content: turn.Assistant},
		)
	}
	messages = append(messages, openai.ChatCompletionMessage{Role: openai.ChatMessageRoleUser, Content: userPrompt})

	// Attach budget tracker to context for tool access
	ctx = WithBudgetTracker(ctx, o.budgetTracker)

	for turn := 0; turn < o.maxTurns; turn++ {
		// Check circuit breaker before each turn
		if o.budgetTracker.IsCircuitBreakerTriggered() {
			return "", fmt.Errorf("circuit breaker triggered: %s", o.budgetTracker.CircuitBreakerReason())
		}

		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("cancelled: %w", err)
		}
		requestStart := time.Now()
		promptTokens := estimatePromptTokens(messages, toolDefs)
		if promptTokens > o.budgetTracker.RemainingTokens() {
			return "", fmt.Errorf("token budget would be exceeded before provider request: %s",
				o.budgetUsageSummary(promptTokens, 0))
		}
		req := openai.ChatCompletionRequest{
			Model:               o.model(),
			Messages:            messages,
			Tools:               toolDefs,
			ToolChoice:          "auto",
			Temperature:         o.temperature(),
			MaxCompletionTokens: o.maxTokens(),
			Stream:              true,
		}
		if o.config != nil {
			req.ReasoningEffort = o.config.ReasoningEffort
			req.Verbosity = o.config.Verbosity
			if o.config.StreamUsage {
				req.StreamOptions = &openai.StreamOptions{IncludeUsage: true}
			}
		}
		o.stats.ModelRequests++
		if o.runCollector != nil {
			o.runCollector.RecordModelRequest()
		}
		o.observe(Event{
			Kind:     EventModelRequest,
			Phase:    PhaseThinking,
			Turn:     turn + 1,
			MaxTurns: o.maxTurns,
			Model:    o.model(),
		})

		stream, err := o.client.ChatCompletionStream(ctx, req)
		if err != nil {
			return "", fmt.Errorf("create stream: %w", err)
		}

		var firstTokenLatency time.Duration
		firstTokenSeen := false
		summaryExtractors := make(map[int]*summaryExtractor)
		completion, err := collectStreamedCompletionDetailed(ctx, stream, streamCallbacks{
			onFirstToken: func() {
				firstTokenLatency = time.Since(requestStart)
				if !firstTokenSeen {
					firstTokenSeen = true
					if o.stats.FirstTokenLatency == 0 {
						o.stats.FirstTokenLatency = firstTokenLatency
					}
					if o.runCollector != nil {
						o.runCollector.RecordFirstToken(firstTokenLatency)
					}
					o.observe(Event{
						Kind:       EventFirstToken,
						Phase:      PhaseResponding,
						Turn:       turn + 1,
						MaxTurns:   o.maxTurns,
						Duration:   firstTokenLatency,
						FirstToken: firstTokenLatency,
					})
				}
			},
			onReasoning: func(text string) {
				o.observe(Event{Kind: EventThinkingDelta, Text: text, Turn: turn + 1})
			},
			onContent: func(text string) {
				o.observe(Event{Kind: EventResponseDelta, Text: text, Turn: turn + 1})
			},
			onToolCallDelta: func(index int, fullName, argsDelta, fullArgs string) {
				if o.observer == nil || fullName != "complete_task" {
					return
				}
				ext := summaryExtractors[index]
				if ext == nil {
					ext = newSummaryExtractor()
					summaryExtractors[index] = ext
					if text := ext.Feed(fullArgs); text != "" {
						o.observe(Event{Kind: EventSummaryDelta, Text: text, Turn: turn + 1})
					}
					return
				}
				if text := ext.Feed(argsDelta); text != "" {
					o.observe(Event{Kind: EventSummaryDelta, Text: text, Turn: turn + 1})
				}
			},
		})
		if err != nil {
			return "", err
		}
		assistantText, order, pending, finishReason := completion.assistantText, completion.order, completion.pending, completion.finishReason
		totalLatency := time.Since(requestStart)
		if len(order) > 0 && finishReason != openai.FinishReasonToolCalls {
			return "", fmt.Errorf("incomplete streamed tool call response: finish reason %q", finishReason)
		}

		// Include streamed tool names and arguments in the completion budget;
		// otherwise a provider could exceed the budget through tool payloads.
		var completionText strings.Builder
		completionText.WriteString(assistantText)
		for _, idx := range order {
			if call := pending[idx]; call != nil {
				completionText.WriteString(call.id)
				completionText.WriteString(call.name)
				completionText.WriteString(call.args)
			}
		}
		completionTokens := estimateCompletionTokens(completionText.String())
		tokensEstimated := true
		cachedTokens, reasoningTokens := 0, 0
		if completion.usage != nil {
			if completion.usage.PromptTokens > 0 {
				promptTokens = completion.usage.PromptTokens
			}
			if completion.usage.CompletionTokens > 0 || completion.usage.TotalTokens > 0 {
				completionTokens = completion.usage.CompletionTokens
			}
			if completion.usage.PromptTokensDetails != nil {
				cachedTokens = completion.usage.PromptTokensDetails.CachedTokens
			}
			if completion.usage.CompletionTokensDetails != nil {
				reasoningTokens = completion.usage.CompletionTokensDetails.ReasoningTokens
			}
			tokensEstimated = false
		}
		o.budgetTracker.RecordPromptTokens(promptTokens)
		o.budgetTracker.RecordCompletionTokens(completionTokens)
		o.stats.PromptTokens += promptTokens
		o.stats.CompletionTokens += completionTokens
		o.stats.CachedTokens += cachedTokens
		o.stats.ReasoningTokens += reasoningTokens
		if tokensEstimated {
			o.stats.TokensEstimated = true
		}
		if o.runCollector != nil {
			o.runCollector.RecordTokens(promptTokens, completionTokens)
			o.runCollector.RecordTokenDetails(cachedTokens, reasoningTokens)
		}
		o.observe(Event{
			Kind:             EventModelDone,
			Phase:            PhaseThinking,
			Turn:             turn + 1,
			MaxTurns:         o.maxTurns,
			Model:            o.model(),
			Duration:         totalLatency,
			FirstToken:       firstTokenLatency,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      promptTokens + completionTokens,
			CachedTokens:     cachedTokens,
			ReasoningTokens:  reasoningTokens,
			TokensEstimated:  tokensEstimated,
		})
		if o.budgetTracker.IsBudgetExceeded() {
			return "", fmt.Errorf("token budget exceeded (%s)",
				o.budgetUsageSummary(0, 0))
		}

		if err := validateStreamedToolCalls(order, pending, o.tools); err != nil {
			return "", err
		}
		assistantMsg := openai.ChatCompletionMessage{
			Role: openai.ChatMessageRoleAssistant,
		}
		if assistantText != "" {
			assistantMsg.Content = assistantText
		}
		if len(order) > 0 {
			assistantMsg.ToolCalls = make([]openai.ToolCall, 0, len(order))
			for _, idx := range order {
				p := pending[idx]
				assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, openai.ToolCall{
					ID:   p.id,
					Type: openai.ToolType(p.typ),
					Function: openai.FunctionCall{
						Name:      p.name,
						Arguments: p.args,
					},
				})
			}
		}
		messages = append(messages, assistantMsg)

		if len(order) == 0 {
			// Plain provider text is not verified task completion.
			if o.runCollector != nil {
				o.runCollector.SetStatus(audit.RunStatusFailed)
				o.runCollector.SetError("provider response did not invoke complete_task")
				_ = o.runCollector.Save()
			}
			return assistantText, fmt.Errorf("provider response did not invoke complete_task; task is unverified")
		}

		// Execute each tool call in order.
		var toolResults []openai.ChatCompletionMessage
		completed := false
		for _, idx := range order {
			p := pending[idx]
			if err := decodeToolArgs(p.name, p.args); err != nil {
				toolResults = append(toolResults, toolResultMessage(p.id, "", err))
				continue
			}
			if p.name == "mutate_system" {
				key, keyErr := mutateInvocationKey([]byte(p.args), o.cwd)
				if keyErr != nil {
					toolResults = append(toolResults, toolResultMessage(p.id, "", keyErr))
					continue
				}
				if _, duplicate := o.mutations[key]; duplicate {
					toolResults = append(toolResults, toolResultMessage(p.id, "", fmt.Errorf("identical mutate_system operation already attempted in this run; refusing duplicate side effects")))
					continue
				}
				o.mutations[key] = struct{}{}
			}
			tool, ok := o.tools[p.name]
			if !ok {
				toolResults = append(toolResults, toolResultMessage(p.id, "", fmt.Errorf("unknown tool %q", p.name)))
				continue
			}
			deps := ToolDeps{
				RunID:        o.runID,
				Pack:         &pack,
				Approve:      o.approve,
				CWD:          o.cwd,
				ProjectRoot:  o.projectRoot,
				DryRun:       o.dryRun,
				RunCollector: o.runCollector,
				Executor:     o.executor,
			}
			// Parse args to json.RawMessage for budget tracking
			var argsJSON json.RawMessage
			if p.args != "" {
				argsJSON = json.RawMessage(p.args)
			} else {
				argsJSON = json.RawMessage("{}")
			}

			detail, commands := describeToolInvocation(p.name, argsJSON)
			o.stats.ToolCalls++
			toolStart := time.Now()
			o.observe(Event{
				Kind:         EventToolStart,
				Phase:        toolPhase(p.name),
				ToolName:     p.name,
				Detail:       detail,
				Commands:     commands,
				CommandCount: len(commands),
				Turn:         turn + 1,
			})
			result, err := tool.Func(ctx, argsJSON, deps)
			toolDuration := time.Since(toolStart)
			exitCode, resultStatus := summarizeToolResult(result, err)
			o.observe(Event{
				Kind:         EventToolDone,
				Phase:        toolPhase(p.name),
				ToolName:     p.name,
				Detail:       detail,
				Commands:     commands,
				CommandCount: len(commands),
				Duration:     toolDuration,
				ExitCode:     exitCode,
				Status:       resultStatus,
				Err:          errorString(err),
				OutputLines:  countOutputLines(result),
				OutputBytes:  len(result),
				Turn:         turn + 1,
			})
			if err == nil && (strings.HasPrefix(result, "INSPECT_BLOCKED:") || strings.HasPrefix(result, "TASK_BLOCKED:")) {
				if o.runCollector != nil {
					o.runCollector.SetStatus(audit.RunStatusBlocked)
					o.runCollector.SetError(result)
					_ = o.runCollector.Save()
				}
				return result, nil
			}

			// Record tool call for circuit breaker detection
			shouldBlock, hint := o.budgetTracker.RecordToolCall(p.name, argsJSON, err == nil && !strings.HasPrefix(result, "TOOL_ERROR:"), err)
			if shouldBlock {
				if p.name == "inspect_system" && strings.Contains(hint, "same inspect_system call") {
					blocked := "INSPECT_BLOCKED: repeated inspection failures stopped this run. " +
						"Check the project path and sandbox setup, then retry with a different safe diagnostic. " + hint
					if o.runCollector != nil {
						o.runCollector.SetStatus(audit.RunStatusBlocked)
						o.runCollector.SetError(blocked)
						_ = o.runCollector.Save()
					}
					return blocked, nil
				}
				// Circuit breaker triggered - inject hint and stop
				if o.runCollector != nil {
					o.runCollector.SetStatus(audit.RunStatusFailed)
					o.runCollector.SetError("circuit breaker triggered: " + hint)
					_ = o.runCollector.Save()
				}
				return fmt.Sprintf("CIRCUIT_BREAKER_TRIGGERED: %s", hint), nil
			}

			if err != nil {
				toolResults = append(toolResults, toolResultMessage(p.id, "", err))
				continue
			}
			if strings.HasPrefix(result, "TASK_COMPLETE:") || strings.HasPrefix(result, "TASK_COMPLETE_UNVERIFIED:") {
				completed = true
			}
			toolResults = append(toolResults, toolResultMessage(p.id, result, nil))
			if completed {
				break
			}
		}
		messages = append(messages, toolResults...)

		if completed {
			// The last complete_task result is the final outcome. Return the
			// last TASK_COMPLETE (or HARNESS_VERIFICATION_FAILED) message.
			last := toolResults[len(toolResults)-1]

			// Save run summary on completion
			if o.runCollector != nil {
				if strings.HasPrefix(last.Content, "TASK_COMPLETE:") {
					o.runCollector.SetStatus(audit.RunStatusCompleted)
				} else if strings.HasPrefix(last.Content, "TASK_COMPLETE_UNVERIFIED:") {
					o.runCollector.SetStatus(audit.RunStatusCompletedUnverified)
				} else if strings.Contains(last.Content, "HARNESS_VERIFICATION_FAILED:") || strings.Contains(last.Content, "HARNESS_VERIFICATION_UNAVAILABLE:") {
					o.runCollector.SetStatus(audit.RunStatusFailed)
				}
				_ = o.runCollector.Save()
			}

			return last.Content, nil
		}
		// Otherwise the loop continues, giving the LLM the tool results and
		// another turn to self-correct or call complete_task again.
	}

	// Save run summary on max_turns reached
	if o.runCollector != nil {
		o.runCollector.SetStatus(audit.RunStatusFailed)
		o.runCollector.SetError("max_turns reached without successful task completion")
		_ = o.runCollector.Save()
	}

	return "", fmt.Errorf("max_turns (%d) reached without verified completion; narrow the task or raise max_turns (1–24) in ~/.config/lnta/config.yaml", o.maxTurns)
}

func mutateInvocationKey(raw []byte, defaultCWD string) (string, error) {
	var mutation mutateInput
	if err := json.Unmarshal(raw, &mutation); err != nil {
		return "", fmt.Errorf("invalid mutate_system arguments: %w", err)
	}
	if mutation.Command == "" {
		mutation.Command = mutation.Cmd
	}
	cwd := mutation.CWD
	if cwd == "" {
		cwd = defaultCWD
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("resolve mutate_system working directory: %w", err)
	}
	return filepath.Clean(abs) + "\x00" + mutation.Command, nil
}

// streamingToolCall accumulates one in-flight tool call from stream deltas.
type streamingToolCall struct {
	index int
	id    string
	typ   string
	name  string
	args  string
}

const (
	maxStreamedAssistantText = 64 << 10
	maxStreamedToolArgument  = 1 << 20
	maxStreamedToolCalls     = 64
	maxStreamedCompletion    = 8 << 20
)

// streamedCompletion is the bounded result of one streamed provider response.
type streamedCompletion struct {
	assistantText  string
	order          []int
	pending        map[int]*streamingToolCall
	finishReason   openai.FinishReason
	usage          *openai.Usage
	reasoningChars int
}

type streamCallbacks struct {
	onFirstToken    func()
	onReasoning     func(string)
	onContent       func(string)
	onToolCallDelta func(index int, fullName, argsDelta, fullArgs string)
}

// collectStreamedCompletion preserves the original bounded-stream API for
// tests and library callers. New callers should use the detailed variant so
// they can observe first-token latency and provider-reported usage.
func collectStreamedCompletion(ctx context.Context, stream ChatStream) (string, []int, map[int]*streamingToolCall, openai.FinishReason, error) {
	completion, err := collectStreamedCompletionDetailed(ctx, stream, streamCallbacks{})
	if err != nil {
		return "", nil, nil, "", err
	}
	return completion.assistantText, completion.order, completion.pending, completion.finishReason, nil
}

// collectStreamedCompletionDetailed bounds retained completion data and closes
// the stream immediately on malformed or oversized deltas. Tool execution
// happens only after this function returns successfully. Callbacks receive
// live deltas after bounds checks; reasoning text is never retained in memory.
func collectStreamedCompletionDetailed(ctx context.Context, stream ChatStream, callbacks streamCallbacks) (streamedCompletion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stream == nil {
		return streamedCompletion{}, fmt.Errorf("provider returned an empty stream")
	}
	var assistant strings.Builder
	pending := make(map[int]*streamingToolCall)
	var order []int
	var finishReason openai.FinishReason
	var usage *openai.Usage
	var reasoningChars int
	firstTokenSeen := false
	notifyFirstToken := func() {
		if firstTokenSeen {
			return
		}
		firstTokenSeen = true
		if callbacks.onFirstToken != nil {
			callbacks.onFirstToken()
		}
	}
	var aggregateBytes int
	reserve := func(n int) bool {
		if n < 0 || n > maxStreamedCompletion-aggregateBytes {
			return false
		}
		aggregateBytes += n
		return true
	}
	fail := func(err error) (streamedCompletion, error) {
		_ = stream.Close()
		return streamedCompletion{}, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return fail(fmt.Errorf("cancelled during stream: %w", err))
		}
		sr, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(fmt.Errorf("stream recv: %w", err))
		}
		if sr.Usage != nil {
			u := *sr.Usage
			usage = &u
		}
		if len(sr.Choices) == 0 {
			continue
		}
		delta := sr.Choices[0].Delta
		if sr.Choices[0].FinishReason != "" {
			finishReason = sr.Choices[0].FinishReason
		}
		if delta.Content != "" || delta.ReasoningContent != "" || len(delta.ToolCalls) > 0 {
			notifyFirstToken()
		}
		if delta.ReasoningContent != "" {
			if !reserve(len(delta.ReasoningContent)) {
				return fail(fmt.Errorf("provider response exceeded 8 MiB aggregate limit"))
			}
			reasoningChars += len(delta.ReasoningContent)
		}
		if len(delta.Content) > maxStreamedAssistantText-assistant.Len() {
			return fail(fmt.Errorf("provider response exceeded 64 KiB text limit"))
		}
		if !reserve(len(delta.Content)) {
			return fail(fmt.Errorf("provider response exceeded 8 MiB aggregate limit"))
		}
		if callbacks.onReasoning != nil && delta.ReasoningContent != "" {
			callbacks.onReasoning(delta.ReasoningContent)
		}
		assistant.WriteString(delta.Content)
		if callbacks.onContent != nil && delta.Content != "" {
			callbacks.onContent(delta.Content)
		}

		for _, tc := range delta.ToolCalls {
			if tc.Index == nil {
				return fail(fmt.Errorf("malformed streamed tool call: missing index"))
			}
			idx := *tc.Index
			p, exists := pending[idx]
			if !exists {
				if len(order) >= maxStreamedToolCalls {
					return fail(fmt.Errorf("provider response exceeded 64 tool call limit"))
				}
				p = &streamingToolCall{index: idx}
				pending[idx] = p
				order = append(order, idx)
			}
			id, typ, name, args := tc.ID, string(tc.Type), tc.Function.Name, tc.Function.Arguments
			if len(args) > maxStreamedToolArgument-len(p.args) {
				return fail(fmt.Errorf("tool call arguments exceeded 1 MiB limit"))
			}
			if !reserve(len(id) + len(typ) + len(name) + len(args)) {
				return fail(fmt.Errorf("provider response exceeded 8 MiB aggregate limit"))
			}
			p.id += id
			if typ != "" {
				p.typ = typ
			}
			p.name += name
			p.args += args
			if callbacks.onToolCallDelta != nil {
				callbacks.onToolCallDelta(idx, p.name, args, p.args)
			}
		}
	}
	_ = stream.Close()
	return streamedCompletion{
		assistantText:  assistant.String(),
		order:          order,
		pending:        pending,
		finishReason:   finishReason,
		usage:          usage,
		reasoningChars: reasoningChars,
	}, nil
}

func validateStreamedToolCalls(order []int, pending map[int]*streamingToolCall, tools map[string]Tool) error {
	if len(order) > maxStreamedToolCalls {
		return fmt.Errorf("provider returned more than %d tool calls", maxStreamedToolCalls)
	}
	ids := make(map[string]struct{}, len(order))
	mutations := make(map[string]struct{})
	completeCount := 0
	inspects := 0
	mutateCalls := 0
	for _, idx := range order {
		call := pending[idx]
		if call == nil || call.id == "" || len(call.id) > 128 || strings.ContainsAny(call.id, "\r\n\x00") {
			return fmt.Errorf("malformed streamed tool call: missing or invalid call id")
		}
		if _, duplicate := ids[call.id]; duplicate {
			return fmt.Errorf("malformed streamed tool calls: duplicate call id")
		}
		ids[call.id] = struct{}{}
		if call.typ != string(openai.ToolTypeFunction) {
			return fmt.Errorf("malformed streamed tool call %q: unsupported type %q", call.id, call.typ)
		}
		if _, ok := tools[call.name]; !ok {
			return fmt.Errorf("provider requested unknown tool %q", call.name)
		}
		if len(call.args) == 0 || !json.Valid([]byte(call.args)) {
			return fmt.Errorf("malformed arguments for tool %q", call.name)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(call.args), &object); err != nil || object == nil {
			return fmt.Errorf("arguments for tool %q must be a JSON object", call.name)
		}
		if call.name == "mutate_system" || call.name == "write_scoped_file" {
			key := call.name + ":" + string(call.args)
			if _, duplicate := mutations[key]; duplicate {
				return fmt.Errorf("duplicate mutating tool call in one provider response refused")
			}
			mutations[key] = struct{}{}
		}
		if call.name == "complete_task" {
			completeCount++
		}
		if call.name == "inspect_system" {
			inspects++
		}
		if call.name == "mutate_system" {
			mutateCalls++
		}
	}
	if completeCount > 0 && len(order) != 1 {
		return fmt.Errorf("complete_task must be the only tool call in its provider response")
	}
	if inspects > 0 && mutateCalls > 0 {
		return fmt.Errorf("inspect_system and mutate_system must be requested in separate turns")
	}
	return nil
}

func decodeToolArgs(name, raw string) error {
	var target any
	switch name {
	case "inspect_system":
		target = &inspectInput{}
	case "write_scoped_file":
		target = &writeInput{}
	case "mutate_system":
		target = &mutateInput{}
	case "complete_task":
		target = &completeInput{}
	default:
		return fmt.Errorf("unknown tool %q", name)
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid arguments for %s: %w", name, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("invalid trailing data in arguments for %s", name)
	}
	switch args := target.(type) {
	case *inspectInput:
		if args.Scope == "" {
			args.Scope = "project"
		}
		hasCommand := args.Command != "" || args.Cmd != ""
		if args.Command != "" && args.Cmd != "" {
			return fmt.Errorf("inspect_system accepts only one of command or cmd")
		}
		if len(args.Commands) > 0 {
			if hasCommand || args.Query != "" {
				return fmt.Errorf("inspect_system commands cannot be combined with command, cmd, or query")
			}
			if len(args.Commands) > maxInspectCommands {
				return fmt.Errorf("inspect_system allows at most %d commands", maxInspectCommands)
			}
			for i, command := range args.Commands {
				if strings.TrimSpace(command) == "" {
					return fmt.Errorf("inspect_system command %d is empty", i+1)
				}
			}
		}
		switch args.Scope {
		case "project":
			if !hasCommand && len(args.Commands) == 0 {
				return fmt.Errorf("inspect_system project scope requires command")
			}
		case "host":
			if args.Query == "ram" && (hasCommand || len(args.Commands) > 0) {
				return fmt.Errorf("inspect_system host RAM query does not accept a command")
			}
			if args.Query != "" && args.Query != "ram" {
				return fmt.Errorf("inspect_system has unsupported host query %q", args.Query)
			}
			if args.Query == "" && !hasCommand && len(args.Commands) == 0 {
				return fmt.Errorf("inspect_system host scope requires a targeted command or query=ram")
			}
		default:
			return fmt.Errorf("inspect_system has unsupported scope %q", args.Scope)
		}
	case *writeInput:
		if args.Path == "" {
			return fmt.Errorf("write_scoped_file requires path")
		}
	case *mutateInput:
		if args.Command == "" && args.Cmd == "" {
			return fmt.Errorf("mutate_system requires command")
		}
	case *completeInput:
		if args.Summary == "" || (args.Outcome != "completed" && args.Outcome != "blocked") {
			return fmt.Errorf("complete_task requires outcome (completed or blocked) and summary")
		}
	}
	return nil
}

func toolPhase(name string) string {
	switch name {
	case "inspect_system":
		return PhaseInspecting
	case "write_scoped_file":
		return PhaseWriting
	case "mutate_system":
		return PhaseMutating
	case "complete_task":
		return PhaseVerifying
	default:
		return name
	}
}

func describeToolInvocation(name string, raw json.RawMessage) (string, []string) {
	switch name {
	case "inspect_system":
		var in inspectInput
		_ = json.Unmarshal(raw, &in)
		if in.Scope == "" {
			in.Scope = "project"
		}
		detail := "scope=" + in.Scope
		if in.Query != "" {
			detail += " query=" + in.Query
		}
		var commands []string
		if in.Command != "" {
			commands = append(commands, in.Command)
		} else if in.Cmd != "" {
			commands = append(commands, in.Cmd)
		} else {
			commands = append(commands, in.Commands...)
		}
		return detail, commands
	case "mutate_system":
		var in mutateInput
		_ = json.Unmarshal(raw, &in)
		command := in.Command
		if command == "" {
			command = in.Cmd
		}
		return in.CWD, []string{command}
	case "write_scoped_file":
		var in writeInput
		_ = json.Unmarshal(raw, &in)
		return in.Path, nil
	case "complete_task":
		var in completeInput
		_ = json.Unmarshal(raw, &in)
		return "outcome=" + in.Outcome, nil
	default:
		return "", nil
	}
}

func summarizeToolResult(result string, err error) (int, string) {
	if err != nil {
		return 1, "error"
	}
	switch {
	case strings.HasPrefix(result, "INSPECT_BLOCKED:"), strings.HasPrefix(result, "TASK_BLOCKED:"):
		return 1, "blocked"
	case strings.HasPrefix(result, "TOOL_ERROR:"):
		return 1, "error"
	case strings.Contains(result, "HARNESS_VERIFICATION_FAILED"),
		strings.Contains(result, "HARNESS_VERIFICATION_UNAVAILABLE"):
		return 1, "failed"
	}
	for _, prefix := range []string{"exit_code=", "scope=host exit_code="} {
		if !strings.HasPrefix(result, prefix) {
			continue
		}
		rest := strings.TrimPrefix(result, prefix)
		if i := strings.IndexAny(rest, " \r\n"); i >= 0 {
			rest = rest[:i]
		}
		if code, perr := strconv.Atoi(rest); perr == nil {
			if code == 0 {
				return 0, "ok"
			}
			return code, "failed"
		}
	}
	return 0, "ok"
}

func countOutputLines(result string) int {
	if result == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(result, "\n"), "\n") + 1
}

func (o *Orchestrator) budgetUsageSummary(extraPrompt, extraCompletion int) string {
	prompt, completion := o.budgetTracker.Usage()
	prompt += extraPrompt
	completion += extraCompletion
	total := prompt + completion
	return fmt.Sprintf("prompt %s + completion %s = %s / %s",
		commaInt(prompt), commaInt(completion), commaInt(total), commaInt(o.budgetTracker.MaxTokens()))
}

func commaInt(n int) string {
	if n == 0 {
		return "0"
	}
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	s := strconv.Itoa(n)
	var b strings.Builder
	first := len(s) % 3
	if first > 0 {
		b.WriteString(s[:first])
		if len(s) > first {
			b.WriteByte(',')
		}
	}
	for i := first; i < len(s); i += 3 {
		if i > first {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return sign + b.String()
}

func toolResultMessage(id, content string, err error) openai.ChatCompletionMessage {
	if err != nil {
		content = fmt.Sprintf("TOOL_ERROR: %v", err)
	}
	return openai.ChatCompletionMessage{
		Role:       openai.ChatMessageRoleTool,
		Content:    content,
		ToolCallID: id,
	}
}

func values(m map[string]Tool) []Tool {
	out := make([]Tool, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func (o *Orchestrator) model() string {
	if o.config != nil && o.config.Model != "" {
		return o.config.Model
	}
	return defaultModel
}

func (o *Orchestrator) temperature() float32 {
	if o.config != nil {
		return o.config.Temperature
	}
	return defaultTemperature
}

func (o *Orchestrator) maxTokens() int {
	if o.config != nil {
		return o.config.MaxTokens
	}
	return defaultMaxTokens
}

// buildSystemPrompt constructs the slim, focused system prompt: Base Safety
// Policy + SystemContext + Selected Pack Markdown + Pre-flight context_cmd
// output + Pipe Context (if any).
func buildSystemPrompt(sysCtx fingerprint.SystemContext, pack packs.Pack, contextOutput string, pipeContext string, commandOnly bool) string {
	var b strings.Builder
	b.WriteString(baseSafetyPolicy())
	b.WriteString("\n")
	b.WriteString("## System Context\n")
	b.WriteString(sysCtx.String())
	b.WriteString("\n")
	b.WriteString("## Selected Instruction Pack\n")
	fmt.Fprintf(&b, "id: %s\nname: %s\n", pack.ID, pack.Name)
	if len(pack.RequiredBins) > 0 {
		fmt.Fprintf(&b, "required_bins: %v\n", pack.RequiredBins)
	}
	if pack.ContextCmd != "" {
		fmt.Fprintf(&b, "context_cmd: %s\n", pack.ContextCmd)
	}
	if pack.VerifyCmd != "" {
		fmt.Fprintf(&b, "verify_cmd: %s\n", pack.VerifyCmd)
	}
	b.WriteString("allowed_paths:\n")
	for _, ap := range pack.AllowedPaths {
		fmt.Fprintf(&b, "  - %s\n", ap)
	}
	b.WriteString("\n## Pack Guidance\n")
	b.WriteString(pack.Body)
	b.WriteString("\n")
	if contextOutput != "" {
		b.WriteString("## Pre-flight Context (context_cmd output)\n")
		b.WriteString(contextOutput)
		b.WriteString("\n")
	}
	if pipeContext != "" {
		b.WriteString("## Piped Stdin Context\n")
		b.WriteString(pipeContext)
		b.WriteString("\n")
	}
	if commandOnly {
		b.WriteString("## Output Mode: Command Only\n")
		b.WriteString("Output ONLY the verified shell command. No explanations, no markdown, no extra text.\n")
		b.WriteString("The command must be a single line, executable as-is in the target shell.\n")
		b.WriteString("\n")
	}
	b.WriteString("## Tool Rules\n")
	b.WriteString("- Never run raw bash. Use inspect_system for read-only inspection.\n")
	b.WriteString("- Use inspect_system scope=project with a full executable command for paths inside the active project. Use scope=host for paths outside the project and provide a specific read-only command that inspects only locations relevant to the request; do not crawl unrelated directories. Use scope=host query=ram with no command for host RAM and process RSS diagnostics; this reads only /proc/meminfo and /proc/<pid>/stat, never arguments or environments.\n")
	b.WriteString("- If inspection returns INSPECT_BLOCKED, stop and call complete_task with outcome=blocked; do not retry or fall back to mutate_system.\n")
	b.WriteString("- Use write_scoped_file for any file write within allowed_paths.\n")
	b.WriteString("- Use mutate_system only for out-of-scope writes or host mutations, and only after user approval.\n")
	b.WriteString("- When your inspection or task is complete, call complete_task with outcome=completed, findings, and answer in summary. Use outcome=blocked when an unrecoverable blocker prevents completion.\n")
	b.WriteString("- If complete_task returns HARNESS_VERIFICATION_FAILED, fix the issue and call complete_task again.\n")
	b.WriteString("- Batch up to four independent, bounded read-only commands in inspect_system.commands when practical; each command runs separately inside the same read-only sandbox. Do not batch commands that depend on earlier output. Avoid repeating inspections when their results already answer the question. After gathering enough evidence, call complete_task.\n")
	return b.String()
}

func baseSafetyPolicy() string {
	return `## Base Safety Policy

You are LNTA, a Linux Natural-Language Terminal Assistant. You never receive a
raw, unrestricted shell. All actions go through four strictly typed tools:

1. inspect_system — read-only project commands in the project sandbox, targeted
   host commands in a read-only host sandbox, or a typed RAM query that reads
   /proc/meminfo and /proc/<pid>/stat only.
2. write_scoped_file — atomic, scope-checked file writes (allowed_paths only).
3. mutate_system — host mutations, gated behind explicit user approval.
4. complete_task — explicit completed/blocked outcome; completed tasks pass
   through harness verification before they are certified.

Prefer read-only inspection. Use host scope for paths outside the active
project. For host queries, choose commands and paths that answer the request
without crawling unrelated directories. Do not attempt to read or exfiltrate
secrets. Do not read process arguments or environments for host RAM queries.
Do not write outside allowed_paths without mutate_system approval. Report
unverified completion and blocked outcomes as such.`
}

// WithSignalCancellation returns a context cancelled on SIGINT / SIGTERM,
// suitable for passing to Orchestrator.Run so Ctrl+C cleanly cancels active
// child processes and triggers process group termination.
func WithSignalCancellation() (context.Context, context.CancelFunc) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	wrappedCancel := func() {
		cancel()
		sandbox.KillAllChildren()
	}
	go func() {
		<-ctx.Done()
		sandbox.KillAllChildren()
	}()
	return ctx, wrappedCancel
}

// estimatePromptTokens roughly estimates the number of tokens in the prompt.
// This is a heuristic since we don't have access to the tokenizer.
// Roughly: 1 token ≈ 4 characters for English text.
func estimatePromptTokens(messages []openai.ChatCompletionMessage, tools []openai.Tool) int {
	var totalChars int
	for _, msg := range messages {
		totalChars += len(msg.Content)
		for _, call := range msg.ToolCalls {
			totalChars += len(call.ID) + len(call.Function.Name) + len(call.Function.Arguments)
		}
	}
	// Add estimate for tool definitions
	for _, tool := range tools {
		totalChars += len(tool.Function.Description)
		if tool.Function.Parameters != nil {
			// Parameters is any type, need to marshal to JSON for length
			if b, err := json.Marshal(tool.Function.Parameters); err == nil {
				totalChars += len(b)
			}
		}
	}
	// Add overhead for message formatting
	totalChars += len(messages) * 50
	// 1 token ≈ 4 chars
	return totalChars / 4
}

// estimateCompletionTokens roughly estimates the number of tokens in the completion.
func estimateCompletionTokens(content string) int {
	// 1 token ≈ 4 chars
	return len(content) / 4
}
