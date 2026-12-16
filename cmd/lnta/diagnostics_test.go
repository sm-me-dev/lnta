package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sm-me-dev/lnta/internal/agent"
)

func TestRuntimeObserverKeepsDiagnosticsBehindVerbose(t *testing.T) {
	oldVerbose, oldJSON, oldCommand := verboseOutput, jsonOutput, commandOnly
	t.Cleanup(func() {
		verboseOutput, jsonOutput, commandOnly = oldVerbose, oldJSON, oldCommand
	})

	verboseOutput, jsonOutput, commandOnly = false, true, false
	observer, progress := runtimeObserver()
	if observer != nil || progress != nil {
		t.Fatal("JSON mode must not attach human-facing runtime diagnostics by default")
	}

	verboseOutput, jsonOutput, commandOnly = true, true, true
	observer, progress = runtimeObserver()
	if _, ok := observer.(verboseObserver); !ok || progress != nil {
		t.Fatal("--verbose should direct diagnostics to stderr without a spinner")
	}
}

func TestVerboseObserverReportsMetricsAndSanitizesCommands(t *testing.T) {
	var out bytes.Buffer
	observer := verboseObserver{out: &out}
	observer.Observe(agent.Event{Kind: agent.EventModelDone, Turn: 1, MaxTurns: 4, PromptTokens: 25, CompletionTokens: 7})
	observer.Observe(agent.Event{Kind: agent.EventToolStart, ToolName: "inspect_system", Commands: []string{"printf 'ok\n'\x1b[2J"}})
	got := out.String()
	if !strings.Contains(got, "25 input + 7 output tokens") {
		t.Fatalf("verbose token accounting missing: %q", got)
	}
	if strings.Contains(got, "\x1b[2J") || strings.Contains(got, "\nok") {
		t.Fatalf("verbose diagnostic did not sanitize command controls: %q", got)
	}
}
