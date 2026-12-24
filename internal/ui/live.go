package ui

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/sm-me-dev/lnta/internal/agent"
	"github.com/sm-me-dev/lnta/internal/shell"
)

const maxLiveSectionChars = 64 << 10

// LiveWriter renders streamed model sections progressively with sanitized
// text and a per-section size cap.
type LiveWriter struct {
	out         io.Writer
	mu          sync.Mutex
	section     string
	atLineStart bool
	chars       int
	truncated   bool
}

func NewLiveWriter(out io.Writer) *LiveWriter {
	return &LiveWriter{out: out, atLineStart: true}
}

func liveLabel(kind agent.EventKind) string {
	switch kind {
	case agent.EventThinkingDelta:
		return "Thinking"
	case agent.EventResponseDelta:
		return "Response"
	case agent.EventSummaryDelta:
		return "Summary"
	default:
		return ""
	}
}

// WriteDelta appends one streamed model chunk to its section.
func (w *LiveWriter) WriteDelta(kind agent.EventKind, text string) {
	if w == nil || w.out == nil || text == "" {
		return
	}
	label := liveLabel(kind)
	if label == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.section != label {
		if w.section != "" && !w.atLineStart {
			_, _ = fmt.Fprintln(w.out)
			w.atLineStart = true
		}
		_, _ = fmt.Fprintf(w.out, "%s:\n", label)
		w.section = label
		w.atLineStart = true
		w.chars = 0
		w.truncated = false
	}
	if w.truncated {
		return
	}
	clean := shell.SanitizeForDisplay(text)
	if remaining := maxLiveSectionChars - w.chars; remaining <= 0 {
		_, _ = fmt.Fprintln(w.out, "… [live output truncated]")
		w.atLineStart = true
		w.truncated = true
		return
	} else if len(clean) > remaining {
		runes := []rune(clean)
		kept := 0
		used := 0
		for _, r := range runes {
			n := len(string(r))
			if used+n > remaining {
				break
			}
			used += n
			kept++
		}
		clean = string(runes[:kept])
		_, _ = fmt.Fprint(w.out, clean)
		_, _ = fmt.Fprintln(w.out, "… [live output truncated]")
		w.atLineStart = true
		w.chars = maxLiveSectionChars
		w.truncated = true
		return
	}
	_, _ = fmt.Fprint(w.out, clean)
	w.chars += len(clean)
	w.atLineStart = strings.HasSuffix(clean, "\n")
}

// End finishes the active section and leaves the cursor at line start.
func (w *LiveWriter) End() {
	if w == nil || w.out == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.section == "" {
		return
	}
	if !w.atLineStart {
		_, _ = fmt.Fprintln(w.out)
	}
	w.section = ""
	w.atLineStart = true
}
