package ui

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sm-me-dev/lnta/internal/agent"
)

// Progress renders one replaceable phase line. Callers must enable it only for
// an interactive stderr terminal.
type Progress struct {
	out        io.Writer
	mu         sync.Mutex
	live       *LiveWriter
	phase      string
	frame      int
	start      sync.Once
	stopOnce   sync.Once
	started    bool
	closed     bool
	cleared    bool
	lineActive bool
	streaming  bool
	stop       chan struct{}
	done       chan struct{}
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func NewProgress(out io.Writer) *Progress {
	return &Progress{out: out, live: NewLiveWriter(out), phase: "Starting", stop: make(chan struct{}), done: make(chan struct{})}
}

func (p *Progress) Start() {
	if p == nil || p.out == nil {
		return
	}
	p.start.Do(func() {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			close(p.done)
			return
		}
		p.started = true
		p.renderLocked()
		p.mu.Unlock()
		go p.run()
	})
}

func (p *Progress) Observe(ev agent.Event) {
	if p == nil {
		return
	}
	switch ev.Kind {
	case agent.EventThinkingDelta, agent.EventResponseDelta, agent.EventSummaryDelta:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			return
		}
		if p.lineActive {
			_, _ = fmt.Fprint(p.out, "\r\x1b[2K")
			p.lineActive = false
		}
		p.live.WriteDelta(ev.Kind, ev.Text)
		p.streaming = true
		return
	}
	if ev.Kind == agent.EventModelDone || ev.Kind == agent.EventToolDone || ev.Kind == agent.EventRunDone {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.streaming {
			p.live.End()
			p.streaming = false
		}
		p.phase = ""
		return
	}
	phase := ""
	switch ev.Kind {
	case agent.EventRunStart:
		phase = "Preparing context"
	case agent.EventPhase:
		phase = ev.Phase
	case agent.EventModelRequest:
		phase = "Thinking"
	case agent.EventFirstToken:
		phase = "Writing response"
	case agent.EventToolStart:
		phase = ev.Phase
	}
	if phase == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if p.streaming && ev.Kind == agent.EventFirstToken {
		p.phase = phase
		return
	}
	if p.streaming {
		p.live.End()
		p.streaming = false
	}
	p.phase = phase
	p.renderLocked()
}

func (p *Progress) run() {
	defer close(p.done)
	ticker := time.NewTicker(90 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.mu.Lock()
			p.frame = (p.frame + 1) % len(spinnerFrames)
			if !p.streaming && p.phase != "" {
				p.renderLocked()
			}
			p.mu.Unlock()
		case <-p.stop:
			return
		}
	}
}

func (p *Progress) renderLocked() {
	_, _ = fmt.Fprintf(p.out, "\r\x1b[2K%s %s", spinnerFrames[p.frame], p.phase)
	p.lineActive = true
}

// Close stops the spinner and erases its transient line. It is safe to call
// more than once, including after a run error or cancellation.
func (p *Progress) Close() {
	if p == nil || p.out == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	started := p.started
	p.mu.Unlock()
	p.stopOnce.Do(func() { close(p.stop) })
	if started {
		<-p.done
	}
	p.mu.Lock()
	if started && !p.cleared {
		if p.streaming {
			p.live.End()
			p.streaming = false
		}
		if p.lineActive {
			_, _ = fmt.Fprint(p.out, "\r\x1b[2K")
			p.lineActive = false
		}
		p.cleared = true
		p.phase = ""
	}
	p.mu.Unlock()
}
