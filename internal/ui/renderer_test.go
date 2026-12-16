package ui

import (
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
)

func TestVerificationReceiptFitsNarrowWidth(t *testing.T) {
	got := VerificationReceiptWidth(ReceiptCompleted, "run-example-123", []string{"~/some/long/path/with/a/界.desktop"}, []VerificationResult{{
		Command: "desktop-file-validate ~/some/long/path/with/a/界.desktop", ExitCode: 0,
	}}, 32)
	for i, line := range strings.Split(got, "\n") {
		if width := runewidth.StringWidth(line); width > 32 {
			t.Errorf("line %d is %d cells wide (max 32): %q", i+1, width, line)
		}
	}
}

func TestRenderMarkdownPlainOutputWrapsAndOmitsColor(t *testing.T) {
	got, err := RenderMarkdown("# Result\n\nA long result with useful details about the inspection and its limits.", 28, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("plain markdown renderer emitted ANSI color: %q", got)
	}
	for i, line := range strings.Split(got, "\n") {
		if width := runewidth.StringWidth(line); width > 28 {
			t.Errorf("line %d is %d cells wide (max 28): %q", i+1, width, line)
		}
	}
}

func TestRenderMarkdownFormatsCommonBlocksWithoutMarkupNoise(t *testing.T) {
	got, err := RenderMarkdown("# Findings\n\n**Top result** uses `ss` and [the docs](https://example.test).\n\n- first\n1. second\n\n```sh\nss -tulpn\n```", 40, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Findings", "Top result", "ss", "the docs", "https://example.test", "• first", "1. second", "    ss -tulpn"} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered markdown missing %q: %q", want, got)
		}
	}
	for _, marker := range []string{"# Findings", "**Top result**", "```"} {
		if strings.Contains(got, marker) {
			t.Errorf("rendered markdown retained syntax marker %q: %q", marker, got)
		}
	}
}

func TestEnforceColorProfileNoColor(t *testing.T) {
	// Set NO_COLOR=1
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	EnforceColorProfile()

	out := titleStyle.Render("Test Section")
	// ANSI escape sequences start with \x1b[
	if strings.Contains(out, "\x1b[38;") || strings.Contains(out, "\x1b[38;5;") || strings.Contains(out, "\x1b[94m") {
		t.Errorf("expected no ANSI color escape sequences with NO_COLOR=1, got %q", out)
	}

	// Reset profile
	ResetColorProfile()
}

func TestEnforceColorProfileTermDumb(t *testing.T) {
	// Set TERM=dumb
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	EnforceColorProfile()

	out := okStyle.Render("OK")
	if strings.Contains(out, "\x1b[38;") || strings.Contains(out, "\x1b[92m") {
		t.Errorf("expected no ANSI color escape sequences with TERM=dumb, got %q", out)
	}

	// Reset profile
	ResetColorProfile()
}

func TestStatusLineInFlightDoesNotShowBlocked(t *testing.T) {
	// Planning phase must not show [Blocked ✗]
	outPlanning := StatusLine("general-diagnostics", "Planning", "", false)
	if strings.Contains(outPlanning, "Blocked") {
		t.Errorf("expected StatusLine during Planning not to contain 'Blocked', got %q", outPlanning)
	}
	if !strings.Contains(outPlanning, "Planning") {
		t.Errorf("expected StatusLine during Planning to contain 'Planning', got %q", outPlanning)
	}

	// Running phase must not show [Blocked ✗]
	outRunning := StatusLine("linux-desktop-entries", "Running", "", false)
	if strings.Contains(outRunning, "Blocked") {
		t.Errorf("expected StatusLine during Running not to contain 'Blocked', got %q", outRunning)
	}

	// Verified must show [Verified ✓]
	outVerified := StatusLine("linux-desktop-entries", "Writing", "~/.local/share/app.desktop", true)
	if !strings.Contains(outVerified, "Verified") {
		t.Errorf("expected verified StatusLine to contain 'Verified', got %q", outVerified)
	}

	// Terminal failure / blocked must show [Blocked ✗]
	outBlocked := StatusLine("linux-desktop-entries", "Blocked", "", false)
	if !strings.Contains(outBlocked, "Blocked") {
		t.Errorf("expected blocked StatusLine to contain 'Blocked', got %q", outBlocked)
	}
}
