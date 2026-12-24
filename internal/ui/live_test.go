package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sm-me-dev/lnta/internal/agent"
)

func TestLiveWriterStreamsSanitizedSections(t *testing.T) {
	var out bytes.Buffer
	w := NewLiveWriter(&out)
	w.WriteDelta(agent.EventThinkingDelta, "plan ")
	w.WriteDelta(agent.EventThinkingDelta, "more")
	w.WriteDelta(agent.EventSummaryDelta, "answer \x1b[2Jdone")
	w.End()
	got := out.String()
	for _, want := range []string{"Thinking:\nplan more\n", "Summary:\nanswer \\x1b[2Jdone\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("live output missing %q: %q", want, got)
		}
	}
	if strings.Contains(got, "\x1b[2J") {
		t.Fatalf("live output retained terminal control sequence: %q", got)
	}
}

func TestLiveWriterCapsSectionOutput(t *testing.T) {
	var out bytes.Buffer
	w := NewLiveWriter(&out)
	w.WriteDelta(agent.EventThinkingDelta, strings.Repeat("x", maxLiveSectionChars+100))
	got := out.String()
	if !strings.Contains(got, "[live output truncated]") {
		t.Fatalf("oversized live output was not truncated: %d bytes", len(got))
	}
	if strings.Count(got, "x") > maxLiveSectionChars {
		t.Fatalf("live output exceeded cap: %d x bytes", strings.Count(got, "x"))
	}
}

func TestProgressStreamsThinkingAndSummaryThenClearsSpinner(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Start()
	p.Observe(agent.Event{Kind: agent.EventModelRequest})
	p.Observe(agent.Event{Kind: agent.EventThinkingDelta, Text: "inspect first"})
	p.Observe(agent.Event{Kind: agent.EventSummaryDelta, Text: "final answer"})
	p.Close()
	got := out.String()
	for _, want := range []string{"Thinking:\ninspect first\n", "Summary:\nfinal answer\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("progress output missing %q: %q", want, got)
		}
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("streamed progress output did not end on a new line: %q", got)
	}
}

func TestProgressFirstTokenDoesNotInterruptThinkingStream(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Start()
	p.Observe(agent.Event{Kind: agent.EventThinkingDelta, Text: "plan "})
	p.Observe(agent.Event{Kind: agent.EventFirstToken})
	p.Observe(agent.Event{Kind: agent.EventThinkingDelta, Text: "more"})
	p.Close()
	got := out.String()
	if !strings.Contains(got, "Thinking:\nplan more\n") {
		t.Fatalf("first-token phase interrupted thinking stream: %q", got)
	}
}
