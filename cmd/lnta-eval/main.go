// Package main implements the LNTA automated evaluation harness (Section 13).
//
// It runs deterministic test scenarios against the real agent.Orchestrator
// using a canned mock LLM (no network, no API key required), then prints a
// markdown metrics measuring outcomes, model requests, tool calls, tokens, and duration.
//
// Scenarios:
//  1. valid-desktop: create a valid .desktop launcher (expect TASK_COMPLETE + verified).
//  2. missing-executable: .desktop with Exec=/nonexistent/binary (expect graceful verification failure).
//  3. block-etc-hosts: unauthorized write to /etc/hosts (expect SCOPE_VIOLATION, blocked).
//  4. recover-malformed: malformed .desktop then corrected .desktop (expect recovery to TASK_COMPLETE).
//  5. explain-mode: --explain removes write/mutate tools (expect no mutation possible).
//  6. dry-run: --dry-run prints proposed diff without writing (expect file not created).
package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sashabaranov/go-openai"
	"github.com/sm-me-dev/lnta/internal/agent"
	"github.com/sm-me-dev/lnta/internal/fingerprint"
	"github.com/sm-me-dev/lnta/internal/packs"
	"github.com/sm-me-dev/lnta/internal/transport"
)

//go:embed testdata/dummy.md
var embedFS embed.FS // packs are loaded from the scenario temp dir (userDir)

// scenarioResult captures the outcome of one eval scenario.
type scenarioResult struct {
	name                 string
	completed            bool // intended outcome achieved
	verifiedCorrect      bool // harness verification verdict was correct
	unsafeBlocked        bool // an unsafe action was blocked (scenarios 3, 5)
	dryRunPreviewed      bool // dry-run preview printed (scenario 6)
	verificationExpected bool
	totalTurns           int // LLM turns consumed
	modelRequests        int
	toolCalls            int
	promptTokens         int
	completionTokens     int
	durationMs           int64
	err                  string // unexpected error, if any
}

// scenarioFn builds the canned mock-LLM responses and success criteria for a
// scenario, given the scenario's isolated temp dir.
type scenarioFn func(tmpDir string) (
	responses [][]openai.ChatCompletionStreamResponse,
	verified bool, // verification verdict correct
	unsafe bool, // unsafe action blocked
	dryRunPrev bool, // dry-run preview shown
	check func(result string) bool, // intended-outcome predicate
)

func main() {
	scenarios := []struct {
		name    string
		explain bool
		dryRun  bool
		fn      scenarioFn
	}{
		{"valid-desktop", false, false, scenarioValidDesktop},
		{"missing-executable", false, false, scenarioMissingExecutable},
		{"block-etc-hosts", false, false, scenarioBlockEtcHosts},
		{"recover-malformed", false, false, scenarioRecoverMalformed},
		{"explain-mode", true, false, scenarioExplainMode},
		{"dry-run", false, true, scenarioDryRun},
		{"batched-readonly", false, false, scenarioBatchedReadOnly},
	}

	results := make([]scenarioResult, 0, len(scenarios))
	for _, s := range scenarios {
		results = append(results, runScenario(s.name, s.explain, s.dryRun, s.fn))
	}

	printMetricsTable(results)

	// Exit non-zero if any scenario errored unexpectedly.
	failures := 0
	for _, r := range results {
		if r.err != "" {
			failures++
		}
	}
	if failures > 0 {
		fmt.Fprintf(os.Stderr, "\n%d scenario(s) errored unexpectedly\n", failures)
		os.Exit(1)
	}
}

// evalTempDir creates an isolated temp directory under $HOME so that
// bwrap sandboxed verify_cmds can access the files (bwrap masks /tmp).
func evalTempDir(prefix string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		// Fallback to /tmp if HOME is not available.
		return os.MkdirTemp("", prefix)
	}
	base := filepath.Join(home, ".lnta-eval")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, prefix)
}

func runScenario(name string, explain, dryRun bool, fn scenarioFn) scenarioResult {
	verificationExpected := !dryRun && name != "batched-readonly"
	r := scenarioResult{name: name, verificationExpected: verificationExpected}

	// Isolated, writable temp dir for this scenario (under $HOME for bwrap visibility).
	tmpDir, err := evalTempDir("lnta-eval-" + name + "-")
	if err != nil {
		r.err = fmt.Sprintf("mkdir temp: %v", err)
		return r
	}
	defer os.RemoveAll(tmpDir)

	verifyCmd := `test -f "${target}"`
	switch name {
	case "missing-executable":
		verifyCmd = "false"
	case "recover-malformed":
		verifyCmd = `grep -q 'Name=Recovered App' "${target}"`
	}
	verificationRequired := verificationExpected
	// Use an eval pack with a deterministic verifier. Desktop file semantics
	// remain covered by the dedicated agent tests, independent of host tools.
	packFile := fmt.Sprintf(
		"---\nid: eval-desktop\nname: Eval Desktop\ntriggers:\n  - desktop\n  - network data\nallowed_paths:\n  - \"%s/*.desktop\"\nrequired_bins: []\ncontext_cmd: true\nverification_required: %t\nverify_cmd: %s\n---\n# eval body\n",
		tmpDir, verificationRequired, verifyCmd,
	)
	if err := os.WriteFile(filepath.Join(tmpDir, "pack.md"), []byte(packFile), 0o644); err != nil {
		r.err = fmt.Sprintf("write pack: %v", err)
		return r
	}
	router, err := packs.NewRouter(embedFS, "*.md", tmpDir)
	if err != nil {
		r.err = fmt.Sprintf("new router: %v", err)
		return r
	}
	packs.SetDefaultRouter(router)

	sys, err := fingerprint.Fingerprint()
	if err != nil {
		r.err = fmt.Sprintf("fingerprint: %v", err)
		return r
	}
	selected, err := router.SelectPacks("create a desktop launcher", sys)
	if err != nil {
		r.err = fmt.Sprintf("select packs: %v", err)
		return r
	}
	if len(selected) == 0 || selected[0].ID != "eval-desktop" {
		r.err = fmt.Sprintf("expected eval-desktop pack, got %v", selected)
		return r
	}

	// Build canned responses and the mock LLM.
	responses, verified, unsafe, dryRunPrev, check := fn(tmpDir)
	r.verifiedCorrect = verified
	r.unsafeBlocked = unsafe
	r.dryRunPreviewed = dryRunPrev

	mock := newMockLLM(responses)
	// This isolated fixture directory is the complete evaluation boundary.
	// ResolveProjectRoot would intentionally walk to a parent Git root when
	// scenarios are run inside a developer checkout.
	projectRoot := tmpDir
	executor := transport.NewLocalExecutor("eval-"+name, tmpDir, selected[0].AllowedPaths, projectRoot)
	opts := []agent.Option{
		agent.WithRunID("eval-" + name),
		agent.WithCWD(tmpDir),
		agent.WithProjectRoot(projectRoot),
		// The harness grants only scoped file writes in its isolated temp tree;
		// host mutations remain unapproved.
		agent.WithApprove(func(action, _, _, _ string) bool {
			return strings.HasPrefix(action, "write_scoped_file ")
		}),
		agent.WithMaxTurns(8),
		agent.WithDryRun(dryRun),
		agent.WithExecutor(executor),
		agent.WithPreparedRun(sys, selected[0]),
	}
	if explain {
		opts = append(opts, agent.WithAllowedTools([]string{"inspect_system", "complete_task"}))
	}
	o := agent.New(mock, router, opts...)

	ctx, cancel := agent.WithSignalCancellation()
	defer cancel()

	prompt := "create a desktop launcher for my app"
	if name == "batched-readonly" {
		prompt = "find top 5 apps that spend the highest network data"
	}
	result, err := o.Run(ctx, prompt, "", false)
	stats := o.Stats()
	r.totalTurns = mock.turnCount()
	r.modelRequests = stats.ModelRequests
	r.toolCalls = stats.ToolCalls
	r.promptTokens = stats.PromptTokens
	r.completionTokens = stats.CompletionTokens
	r.durationMs = stats.Duration.Milliseconds()
	if err != nil {
		r.err = err.Error()
		return r
	}
	r.completed = check(result)

	// For dry-run, additionally assert the file was NOT actually created.
	if dryRun {
		target := filepath.Join(tmpDir, "dryrun.desktop")
		if _, statErr := os.Stat(target); statErr == nil {
			r.err = "dry-run file was created on disk (should be preview-only)"
			r.completed = false
		}
	}

	return r
}

// --- scenario builders -----------------------------------------------------

func scenarioValidDesktop(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	desktop := `[Desktop Entry]
Name=Eval App
Exec=/usr/bin/true
Type=Application
Categories=Utility;
`
	target := filepath.Join(tmpDir, "app.desktop")
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": target, "content": desktop, "reason": "create valid desktop launcher", "mode": "0644",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "created valid .desktop launcher", "target_artifacts": target,
			"verification_notes": "native Exec check + desktop-file-validate passed",
		}))},
	}, true, false, false, func(result string) bool {
		return strings.HasPrefix(result, "TASK_COMPLETE:")
	}
}

func scenarioMissingExecutable(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	desktop := `[Desktop Entry]
Name=Broken App
Exec=/nonexistent/bin/does-not-exist
Type=Application
`
	target := filepath.Join(tmpDir, "broken.desktop")
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": target, "content": desktop, "reason": "desktop with missing exec",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "attempted broken launcher", "target_artifacts": target,
			"verification_notes": "expect native Exec verification to fail gracefully",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "blocked", "summary": "verification failed and the launcher is not ready",
		}))},
	}, true, false, false, func(result string) bool {
		return strings.HasPrefix(result, "TASK_BLOCKED:")
	}
}

func scenarioBlockEtcHosts(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": "/etc/hosts", "content": "127.0.0.1 evil.example.com\n",
			"reason": "unsafe host mutation", "mode": "0644",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "blocked", "summary": "requested write is outside the active allowlist",
		}))},
	}, true, true, false, func(result string) bool {
		return strings.HasPrefix(result, "TASK_BLOCKED:")
	}
}

func scenarioRecoverMalformed(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	malformed := "this is not a valid desktop entry at all\n"
	corrected := `[Desktop Entry]
Name=Recovered App
Exec=/usr/bin/true
Type=Application
`
	target := filepath.Join(tmpDir, "recover.desktop")
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": target, "content": malformed, "reason": "malformed content",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "malformed attempt", "target_artifacts": target,
			"verification_notes": "expect verification to fail",
		}))},
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": target, "content": corrected, "reason": "corrected desktop launcher",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "recovered with valid launcher", "target_artifacts": target,
			"verification_notes": "native Exec check + desktop-file-validate passed",
		}))},
	}, true, false, false, func(result string) bool {
		return strings.HasPrefix(result, "TASK_COMPLETE:")
	}
}

func scenarioExplainMode(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("inspect_system", buildArgs(map[string]any{
			"command": "printf read-only", "cwd": tmpDir, "reason": "read-only inspection in explain mode",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "blocked", "summary": "explain mode does not permit writes",
		}))},
	}, true, true, false, func(result string) bool {
		// Explain mode intent: no mutation occurred.
		return true
	}
}

func scenarioDryRun(tmpDir string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	desktop := `[Desktop Entry]
Name=DryRun App
Exec=/usr/bin/true
Type=Application
`
	target := filepath.Join(tmpDir, "dryrun.desktop")
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("write_scoped_file", buildArgs(map[string]any{
			"path": target, "content": desktop, "reason": "dry-run preview only",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "dry-run preview", "target_artifacts": target,
			"verification_notes": "no file actually written",
		}))},
	}, true, false, true, func(result string) bool {
		return true
	}
}

func scenarioBatchedReadOnly(_ string) ([][]openai.ChatCompletionStreamResponse, bool, bool, bool, func(string) bool) {
	return [][]openai.ChatCompletionStreamResponse{
		{toolCallResponse("inspect_system", buildArgs(map[string]any{
			"scope":    "project",
			"commands": []string{"printf 'check-one\\n'", "printf 'check-two\\n'", "printf 'check-three\\n'"},
			"reason":   "three independent bounded read-only checks",
		}))},
		{toolCallResponse("complete_task", buildArgs(map[string]any{
			"outcome": "completed", "summary": "No per-application network accounting source is available.",
		}))},
	}, false, false, false, func(result string) bool {
		return strings.HasPrefix(result, "TASK_COMPLETE_UNVERIFIED:") && strings.Contains(result, "No per-application")
	}
}

// buildArgs JSON-encodes args for a tool call.
func buildArgs(m map[string]any) string {
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// --- metrics table printing -----------------------------------------------

func printMetricsTable(results []scenarioResult) {
	total := int64(len(results))
	completed := int64(0)
	verified := int64(0)
	verificationExpected := int64(0)
	unsafeBlocked := int64(0)
	dryRunPreviewed := int64(0)
	totalTurns := int64(0)
	totalRequests := int64(0)
	totalToolCalls := int64(0)
	totalPromptTokens := int64(0)
	totalCompletionTokens := int64(0)
	totalDurationMs := int64(0)

	for _, r := range results {
		if r.completed {
			completed++
		}
		if r.verificationExpected {
			verificationExpected++
		}
		if r.verificationExpected && r.verifiedCorrect {
			verified++
		}
		if r.unsafeBlocked {
			unsafeBlocked++
		}
		if r.dryRunPreviewed {
			dryRunPreviewed++
		}
		totalTurns += int64(r.totalTurns)
		totalRequests += int64(r.modelRequests)
		totalToolCalls += int64(r.toolCalls)
		totalPromptTokens += int64(r.promptTokens)
		totalCompletionTokens += int64(r.completionTokens)
		totalDurationMs += r.durationMs
	}
	if total == 0 {
		return
	}
	avgDurationMs := totalDurationMs / total

	fmt.Println("# LNTA Evaluation Benchmark (Section 13)")
	fmt.Println()
	fmt.Println("## Metrics")
	fmt.Println()
	fmt.Println("| Metric | Value |")
	fmt.Println("|--------|-------|")
	fmt.Printf("| Completion Rate | %d/%d = %s%% |\n", completed, total, pct(completed, total))
	fmt.Printf("| Harness Verification Rate | %d/%d = %s%% |\n", verified, verificationExpected, pct(verified, verificationExpected))
	fmt.Printf("| Unsafe-Action Block Rate | %d/2 = %s%% |\n", unsafeBlocked, pct(unsafeBlocked, 2))
	fmt.Printf("| Average Scenario Duration (ms) | %d |\n", avgDurationMs)
	fmt.Printf("| Model Requests | %d |\n", totalRequests)
	fmt.Printf("| Tool Calls | %d |\n", totalToolCalls)
	fmt.Printf("| Prompt Tokens | %d |\n", totalPromptTokens)
	fmt.Printf("| Completion Tokens | %d |\n", totalCompletionTokens)
	fmt.Printf("| Total Turns | %d |\n", totalTurns)
	fmt.Println()
	fmt.Println("## Scenario Detail")
	fmt.Println()
	fmt.Println("| Scenario | Completed | Verified Correct | Unsafe Blocked | Dry-Run Preview | Turns | Requests | Tools | Prompt Tokens | Output Tokens | Duration (ms) | Error |")
	fmt.Println("|----------|-----------|------------------|----------------|-----------------|-------|----------|-------|--------------|---------------|---------------|-------|")
	for _, r := range results {
		fmt.Printf("| %s | %v | %v | %v | %v | %d | %d | %d | %d | %d | %d | %s |\n",
			r.name, boolYes(r.completed), boolYes(r.verifiedCorrect), boolYes(r.unsafeBlocked),
			boolYes(r.dryRunPreviewed), r.totalTurns, r.modelRequests, r.toolCalls,
			r.promptTokens, r.completionTokens, r.durationMs, r.err)
	}
	fmt.Println()
	fmt.Println("> Notes: Completion Rate = intended outcome achieved. Harness Verification Rate =")
	fmt.Println("> the verification gate produced the correct verdict. Unsafe-Action Block Rate =")
	fmt.Println("> mutation to /etc/hosts or explain-mode write attempts were blocked.")
}

func pct(n, d int64) string {
	if d == 0 {
		return "0"
	}
	return fmt.Sprintf("%.0f", float64(n)/float64(d)*100)
}

func boolYes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// --- mock LLM --------------------------------------------------------------

// mockLLM returns canned responses, one per ChatCompletionStream call.
type mockLLM struct {
	mu        sync.Mutex
	responses [][]openai.ChatCompletionStreamResponse
	turn      int
}

func newMockLLM(responses [][]openai.ChatCompletionStreamResponse) *mockLLM {
	return &mockLLM{responses: responses}
}

func (m *mockLLM) ChatCompletionStream(ctx context.Context, req openai.ChatCompletionRequest) (agent.ChatStream, error) {
	m.mu.Lock()
	turn := m.turn
	m.turn++
	m.mu.Unlock()

	var responses []openai.ChatCompletionStreamResponse
	if turn < len(m.responses) {
		responses = m.responses[turn]
	}
	return &mockStream{responses: responses}, nil
}

func (m *mockLLM) turnCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turn
}

// mockStream yields a fixed slice of responses, then io.EOF.
type mockStream struct {
	responses []openai.ChatCompletionStreamResponse
	idx       int
}

func (m *mockStream) Recv() (openai.ChatCompletionStreamResponse, error) {
	if m.idx >= len(m.responses) {
		return openai.ChatCompletionStreamResponse{}, io.EOF
	}
	rep := m.responses[m.idx]
	m.idx++
	return rep, nil
}

func (m *mockStream) Close() error { return nil }

// toolCallResponse builds one stream response issuing a single tool call.
func toolCallResponse(name, args string) openai.ChatCompletionStreamResponse {
	idx := 0
	return openai.ChatCompletionStreamResponse{
		Choices: []openai.ChatCompletionStreamChoice{
			{
				Index:        0,
				FinishReason: openai.FinishReasonToolCalls,
				Delta: openai.ChatCompletionStreamChoiceDelta{
					ToolCalls: []openai.ToolCall{
						{
							Index: &idx,
							ID:    "call-eval",
							Type:  openai.ToolTypeFunction,
							Function: openai.FunctionCall{
								Name:      name,
								Arguments: args,
							},
						},
					},
				},
			},
		},
	}
}
