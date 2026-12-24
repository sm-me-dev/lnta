package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sashabaranov/go-openai"
)

func TestOpenAIClientNormalizesReasoningStreamField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"plan \"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client, err := NewOpenAIClient(&Config{APIKey: "test", BaseURL: srv.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatalf("NewOpenAIClient: %v", err)
	}
	stream, err := client.ChatCompletionStream(context.Background(), openai.ChatCompletionRequest{
		Model:    "m",
		Stream:   true,
		Messages: []openai.ChatCompletionMessage{{Role: openai.ChatMessageRoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletionStream: %v", err)
	}
	defer stream.Close()

	var reasoning, content string
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		for _, choice := range resp.Choices {
			reasoning += choice.Delta.ReasoningContent
			content += choice.Delta.Content
		}
	}
	if reasoning != "plan " || content != "answer" {
		t.Fatalf("streamed reasoning=%q content=%q", reasoning, content)
	}
}

func TestNormalizeReasoningSSELinePreservesExistingReasoningContent(t *testing.T) {
	line := []byte("data: {\"choices\":[{\"delta\":{\"reasoning\":\"ignored\",\"reasoning_content\":\"kept\"}}]}\n")
	if got := string(normalizeReasoningSSELine(line)); got != string(line) {
		t.Fatalf("line changed: %q", got)
	}
}
