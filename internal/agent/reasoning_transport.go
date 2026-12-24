package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// reasoningNormalizingTransport rewrites SSE deltas that expose reasoning text
// in a "reasoning" field into "reasoning_content", which go-openai parses.
// Other responses pass through unchanged.
type reasoningNormalizingTransport struct {
	base http.RoundTripper
}

func newStreamHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: reasoningNormalizingTransport{base: http.DefaultTransport},
	}
}

func (t reasoningNormalizingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return resp, nil
	}
	resp.Body = &reasoningSSEBody{src: resp.Body, br: bufio.NewReader(resp.Body)}
	return resp, nil
}

type reasoningSSEBody struct {
	src        io.ReadCloser
	br         *bufio.Reader
	out        []byte
	pendingErr error
}

func (b *reasoningSSEBody) Read(p []byte) (int, error) {
	for len(b.out) == 0 {
		if b.pendingErr != nil {
			err := b.pendingErr
			b.pendingErr = nil
			return 0, err
		}
		line, err := b.br.ReadBytes('\n')
		if len(line) > 0 {
			b.out = normalizeReasoningSSELine(line)
		}
		if err != nil {
			b.pendingErr = err
			if len(b.out) == 0 {
				b.pendingErr = nil
				return 0, err
			}
		}
	}
	n := copy(p, b.out)
	b.out = b.out[n:]
	return n, nil
}

func (b *reasoningSSEBody) Close() error {
	return b.src.Close()
}

func normalizeReasoningSSELine(line []byte) []byte {
	trimmed := bytes.TrimLeft(line, " \t")
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return line
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || !bytes.Contains(payload, []byte(`"reasoning"`)) {
		return line
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return line
	}
	choices, ok := obj["choices"].([]any)
	if !ok {
		return line
	}
	changed := false
	for _, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if _, exists := delta["reasoning_content"]; exists {
			continue
		}
		if reasoning, ok := delta["reasoning"].(string); ok && reasoning != "" {
			delta["reasoning_content"] = reasoning
			changed = true
		}
	}
	if !changed {
		return line
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	suffix := []byte("\n")
	if bytes.HasSuffix(line, []byte("\r\n")) {
		suffix = []byte("\r\n")
	} else if !bytes.HasSuffix(line, []byte("\n")) {
		suffix = nil
	}
	out := make([]byte, 0, len("data: ")+len(encoded)+len(suffix))
	out = append(out, "data: "...)
	out = append(out, encoded...)
	out = append(out, suffix...)
	return out
}
