package main

import (
	"context"
	"net"

	"github.com/vercel/proxy/services/tunneld/api/go/tunneld/v1/tunneldv1connect"
)

// TunnelClient defines the interface for tunnel connections to tunneld.
// Implementations handle both inbound (tunneld -> local app) and
// outbound (local app -> tunneld -> external) traffic.
type TunnelClient interface {
	tunneldv1connect.TunnelServiceClient

	// ConnectWithReconnect connects and automatically reconnects on failure.
	// This method blocks until the context is cancelled, handling reconnection with exponential backoff.
	ConnectWithReconnect(ctx context.Context)

	// DialThroughTunnel dials a destination through the tunnel.
	// sourceAddr is the local client's address (ip:port) for connection tracking.
	// Returns a net.Conn that proxies traffic through tunneld.
	DialThroughTunnel(sourceAddr, destination string) (net.Conn, error)

	// Close closes the tunnel connection.
	Close() error
}

// NewTunnelClient creates a new tunnel client based on the configuration.
// If tunneldAddr is empty, returns a StubTunnelClient for direct connections.
// Otherwise, returns a ConnectRPCTunnelClient that connects to the real tunneld.
func NewTunnelClient(tunneldAddr, localTarget string) TunnelClient {
	if tunneldAddr == "" {
		return NewStubTunnelClient(localTarget)
	}
	return NewConnectRPCTunnelClient(tunneldAddr, localTarget)
}
