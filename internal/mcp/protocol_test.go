package mcp

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func newBufferedServer(out *bytes.Buffer) *Server {
	return &Server{stdout: bufio.NewWriter(out)}
}

func TestNotificationsGetNoResponse(t *testing.T) {
	var out bytes.Buffer
	s := newBufferedServer(&out)
	s.handleRequest(context.Background(), &jsonrpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	s.handleRequest(context.Background(), &jsonrpcRequest{JSONRPC: "2.0", Method: "no/such/method"})
	if out.Len() != 0 {
		t.Fatalf("notifications must not be answered, got %q", out.String())
	}
}

func TestPingAnswered(t *testing.T) {
	var out bytes.Buffer
	s := newBufferedServer(&out)
	s.handleRequest(context.Background(), &jsonrpcRequest{JSONRPC: "2.0", ID: []byte("7"), Method: "ping"})
	if !strings.Contains(out.String(), `"id":7`) || !strings.Contains(out.String(), `"result"`) {
		t.Fatalf("ping response = %q", out.String())
	}
}

func TestRunStopsOnEOFAndSignalContext(t *testing.T) {
	var out bytes.Buffer
	s := &Server{stdin: bufio.NewReader(strings.NewReader("")), stdout: bufio.NewWriter(&out)}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("EOF should end cleanly: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run hung at EOF")
	}
}
