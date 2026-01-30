package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	tunneldv1 "github.com/vercel/proxy/services/tunneld/api/go/tunneld/v1"
)

// StubTunnelClient is a test/development implementation of TunnelClient
// that makes direct connections instead of going through tunneld.
// Use this for local testing when tunneld is not available.
type StubTunnelClient struct {
	localIP   string
	localPort int
}

// NewStubTunnelClient creates a new stub tunnel client for testing.
func NewStubTunnelClient(localTarget string) *StubTunnelClient {
	localIP := "127.0.0.1"
	localPort := 8000

	if localTarget != "" {
		parts := strings.Split(localTarget, ":")
		if len(parts) == 2 {
			localIP = parts[0]
			fmt.Sscanf(parts[1], "%d", &localPort)
		}
	}

	return &StubTunnelClient{
		localIP:   localIP,
		localPort: localPort,
	}
}

// Connect returns nil in stub mode - the TunnelServiceClient interface method.
// This is not used in stub mode since we don't connect to a real tunneld.
func (s *StubTunnelClient) Connect(ctx context.Context) *connect.BidiStreamForClient[tunneldv1.Message, tunneldv1.Message] {
	slog.Warn("StubTunnelClient.Connect called - this is a no-op in test mode")
	return nil
}

// ConnectWithReconnect in stub mode just blocks until the context is cancelled.
func (s *StubTunnelClient) ConnectWithReconnect(ctx context.Context) {
	slog.Info("Stub tunnel client started (test mode - no real tunnel)")
	slog.Info("Outbound connections will be made directly")
	slog.Info("Local target for inbound", "address", fmt.Sprintf("http://%s:%d", s.localIP, s.localPort))

	// Block until context is cancelled
	<-ctx.Done()
	slog.Info("Stub tunnel client stopped", "reason", ctx.Err())
}

// DialThroughTunnel makes a direct TCP connection to the destination.
// In stub mode, traffic bypasses the tunnel entirely.
func (s *StubTunnelClient) DialThroughTunnel(sourceAddr, destination string) (net.Conn, error) {
	slog.Debug("Stub: direct dial", "source", sourceAddr, "destination", destination)

	conn, err := net.DialTimeout("tcp", destination, 10*time.Second)
	if err != nil {
		slog.Error("Stub: dial failed", "destination", destination, "error", err)
		return nil, fmt.Errorf("direct dial failed: %w", err)
	}

	slog.Debug("Stub: connected", "destination", destination)
	return conn, nil
}

// ForwardToLocal forwards an HTTP request to the local server.
func (s *StubTunnelClient) ForwardToLocal(method, path string, headers map[string]string, body io.Reader) (*http.Response, error) {
	startTime := time.Now()

	targetURL := fmt.Sprintf("http://%s:%d%s", s.localIP, s.localPort, path)

	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := client.Do(req)
	duration := time.Since(startTime)

	if err != nil {
		slog.Error("Stub: local server error",
			"method", method,
			"path", path,
			"status", 502,
			"duration_ms", duration.Milliseconds(),
			"error", err,
		)
		return nil, fmt.Errorf("local server error: %w", err)
	}

	slog.Info("Stub: forwarded to local",
		"method", method,
		"path", path,
		"status", resp.StatusCode,
		"duration_ms", duration.Milliseconds(),
	)
	return resp, nil
}

// Close closes the stub tunnel client (no-op in stub mode).
func (s *StubTunnelClient) Close() error {
	slog.Info("Stub tunnel client closed")
	return nil
}
