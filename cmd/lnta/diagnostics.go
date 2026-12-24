package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/sm-me-dev/lnta/internal/agent"
	"github.com/sm-me-dev/lnta/internal/fingerprint"
	"github.com/sm-me-dev/lnta/internal/packs"
	"github.com/sm-me-dev/lnta/internal/shell"
	"github.com/sm-me-dev/lnta/internal/ui"
)

type verboseObserver struct {
	out  io.Writer
	live *ui.LiveWriter
}

func newVerboseObserver(out io.Writer) verboseObserver {
	return verboseObserver{out: out, live: ui.NewLiveWriter(out)}
}

func (v verboseObserver) Observe(ev agent.Event) {
	if v.out == nil {
		return
	}
	if ev.Kind == agent.EventThinkingDelta || ev.Kind == agent.EventResponseDelta || ev.Kind == agent.EventSummaryDelta {
		if v.live != nil {
			v.live.WriteDelta(ev.Kind, ev.Text)
		}
		return
	}
	if v.live != nil && (ev.Kind == agent.EventModelDone || ev.Kind == agent.EventToolStart || ev.Kind == agent.EventToolDone || ev.Kind == agent.EventRunDone) {
		v.live.End()
	}
	switch ev.Kind {
	case agent.EventVerbose:
		fmt.Fprintf(v.out, "[verbose] %s\n", safeDiagnostic(ev.Detail, 512))
	case agent.EventModelRequest:
		fmt.Fprintf(v.out, "[model request %d/%d] waiting for provider response\n", ev.Turn, ev.MaxTurns)
	case agent.EventModelDone:
		estimate := "reported"
		if ev.TokensEstimated {
			estimate = "estimated"
		}
		fmt.Fprintf(v.out, "[model request %d/%d] response received in %s (first token %s; %d input + %d output tokens, %s)\n",
			ev.Turn, ev.MaxTurns, ev.Duration.Round(1e6), ev.FirstToken.Round(1e6), ev.PromptTokens, ev.CompletionTokens, estimate)
	case agent.EventToolStart:
		fmt.Fprintf(v.out, "[tool] %s", safeDiagnostic(ev.ToolName, 80))
		if ev.CommandCount > 0 {
			fmt.Fprintf(v.out, " (%d command(s))", ev.CommandCount)
		}
		fmt.Fprintln(v.out)
		for _, command := range ev.Commands {
			fmt.Fprintf(v.out, "  command: %s\n", safeDiagnostic(command, 256))
		}
	case agent.EventToolDone:
		fmt.Fprintf(v.out, "[tool] %s: %s in %s (exit %d, %d lines / %d bytes)\n",
			safeDiagnostic(ev.ToolName, 80), safeDiagnostic(ev.Status, 40), ev.Duration.Round(1e6), ev.ExitCode, ev.OutputLines, ev.OutputBytes)
		if ev.Err != "" {
			fmt.Fprintf(v.out, "  error: %s\n", safeDiagnostic(ev.Err, 512))
		}
	case agent.EventRunDone:
		fmt.Fprintf(v.out, "[run] %s in %s; %d requests, %d tools, %d tokens\n",
			safeDiagnostic(ev.Status, 40), ev.Duration.Round(1e6), ev.Stats.ModelRequests, ev.Stats.ToolCalls, ev.Stats.TotalTokens)
	}
}

func safeDiagnostic(value string, maxRunes int) string {
	value = strings.Join(strings.Fields(shell.SanitizeForDisplay(value)), " ")
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return value
}

func runtimeObserver() (agent.Observer, *ui.Progress) {
	if verboseOutput {
		return newVerboseObserver(os.Stderr), nil
	}
	if commandOnly || jsonOutput || os.Getenv("TERM") == "dumb" || !term.IsTerminal(os.Stderr.Fd()) {
		return nil, nil
	}
	progress := ui.NewProgress(os.Stderr)
	return progress, progress
}

func printEnvironmentWarnings(pack packs.Pack, sys fingerprint.SystemContext) {
	if commandOnly || jsonOutput {
		return
	}
	for _, warning := range packs.PackEnvironmentWarnings(pack, sys) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", safeDiagnostic(warning, 512))
	}
}
