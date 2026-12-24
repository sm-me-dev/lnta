package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/sashabaranov/go-openai"
	"github.com/sm-me-dev/lnta/internal/packs"
)

func TestRunLoopEmitsLiveReasoningContentAndSummaryEvents(t *testing.T) {
	idx := 0
	first := streamedResponse(openai.ChatCompletionStreamChoiceDelta{
		ReasoningContent: "check ",
		Content:          "preface ",
		ToolCalls: []openai.ToolCall{{
			Index: &idx,
			ID:    "call-1",
			Type:  openai.ToolTypeFunction,
			Function: openai.FunctionCall{
				Name:      "complete_task",
				Arguments: `{"outcome":"completed","summary":"hel`,
			},
		}},
	})
	second := streamedResponse(openai.ChatCompletionStreamChoiceDelta{ToolCalls: []openai.ToolCall{{
		Index: &idx,
		Function: openai.FunctionCall{
			Arguments: `lo"}`,
		},
	}}})
	second.Choices[0].FinishReason = openai.FinishReasonToolCalls
	llm := &mockLLM{scenarios: [][]openai.ChatCompletionStreamResponse{{first, second}}}
	var observed []Event
	o := New(llm, nil, WithObserver(ObserverFunc(func(ev Event) {
		observed = append(observed, ev)
	})))

	verificationRequired := false
	result, err := o.runLoop(context.Background(), "system", "user", packs.Pack{VerificationRequired: &verificationRequired})
	if err != nil {
		t.Fatalf("runLoop returned error: %v", err)
	}
	if !strings.Contains(result, "TASK_COMPLETE_UNVERIFIED: hello") {
		t.Fatalf("result = %q", result)
	}
	var thinking, response, summary string
	for _, ev := range observed {
		switch ev.Kind {
		case EventThinkingDelta:
			thinking += ev.Text
		case EventResponseDelta:
			response += ev.Text
		case EventSummaryDelta:
			summary += ev.Text
		}
	}
	if thinking != "check " || response != "preface " || summary != "hello" {
		t.Fatalf("streamed events = thinking %q, response %q, summary %q", thinking, response, summary)
	}
}
