package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sm-me-dev/lnta/internal/agent"
)

func TestProgressReplacesPhaseAndClearsOnClose(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Start()
	p.Observe(agent.Event{Kind: agent.EventModelRequest})
	p.Observe(agent.Event{Kind: agent.EventToolStart, Phase: agent.PhaseInspecting})
	p.Close()
	p.Close()
	got := out.String()
	if !strings.Contains(got, "Thinking") || !strings.Contains(got, "Inspecting system") {
		t.Fatalf("progress phases missing from output: %q", got)
	}
	if !strings.HasSuffix(got, "\r\x1b[2K") {
		t.Fatalf("progress line was not cleared: %q", got)
	}
}

func TestProgressCanCloseBeforeStart(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out)
	p.Close()
	p.Start()
	if out.Len() != 0 {
		t.Fatalf("close-before-start emitted terminal control output: %q", out.String())
	}
}
