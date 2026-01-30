package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/puzpuzpuz/xsync/v3"
	tunneldv1 "github.com/vercel/proxy/services/tunneld/api/go/tunneld/v1"
	"github.com/vercel/proxy/services/tunneld/api/go/tunneld/v1/tunneldv1connect"
	"golang.org/x/net/http2"
)

const (
	maxReconnectDelay = 30 * time.Second
)

// ConnectRPCTunnelClient implements TunnelClient using the tunneld connectrpc client.
type ConnectRPCTunnelClient struct {
	tunneldv1connect.TunnelServiceClient

	tunneldAddr  string
	localIP      string
	localPort    int
	deploymentID string
	functionURL  string
	oidcToken    string

	mu                sync.Mutex
	stream            *connect.BidiStreamForClient[tunneldv1.Message, tunneldv1.Message]
	isConnected       bool
	reconnectAttempts int

	// Connection management using xsync.MapOf for thread-safe access
	// Key: connection ID (source:port->dest:port), Value: *tunnelConn
	connections *xsync.MapOf[string, *tunnelConn]
}

// NewConnectRPCTunnelClient creates a new tunnel client that connects to tunneld.
func NewConnectRPCTunnelClient(tunneldAddr, localTarget string) *ConnectRPCTunnelClient {
	localIP := "127.0.0.1"
	localPort := 8000

	if localTarget != "" {
		parts := strings.Split(localTarget, ":")
		if len(parts) == 2 {
			localIP = parts[0]
			fmt.Sscanf(parts[1], "%d", &localPort)
		}
	}

	// Get configuration from environment
	deploymentID := os.Getenv("VERCEL_DEPLOYMENT_ID")
	functionURL := os.Getenv("VERCEL_FUNCTION_URL")
	oidcToken := os.Getenv("VERCEL_OIDC_TOKEN")

	if deploymentID == "" {
		deploymentID = "local"
	}

	// Ensure tunneldAddr has a scheme
	if !strings.HasPrefix(tunneldAddr, "http://") && !strings.HasPrefix(tunneldAddr, "https://") {
		tunneldAddr = "http://" + tunneldAddr
	}

	// Create HTTP/2 transport for h2c (HTTP/2 cleartext) - required for tunneld
	httpClient := &http.Client{
		Timeout: 0, // No timeout for streaming
		Transport: &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				return net.Dial(network, addr)
			},
		},
	}

	client := tunneldv1connect.NewTunnelServiceClient(
		httpClient,
		tunneldAddr,
	)

	return &ConnectRPCTunnelClient{
		TunnelServiceClient: client,
		tunneldAddr:         tunneldAddr,
		localIP:             localIP,
		localPort:           localPort,
		deploymentID:        deploymentID,
		functionURL:         functionURL,
		oidcToken:           oidcToken,
		connections:         xsync.NewMapOf[string, *tunnelConn](),
	}
}

// Connect establishes the tunnel connection via connectrpc.
func (c *ConnectRPCTunnelClient) Connect(ctx context.Context) *connect.BidiStreamForClient[tunneldv1.Message, tunneldv1.Message] {
	return c.TunnelServiceClient.Connect(ctx)
}

// connectAndServe establishes the tunnel and handles messages.
func (c *ConnectRPCTunnelClient) connectAndServe(ctx context.Context) error {
	slog.Info("Connecting to tunneld",
		"address", c.tunneldAddr,
		"deployment_id", c.deploymentID,
		"local_target", fmt.Sprintf("http://%s:%d", c.localIP, c.localPort),
	)

	// Create the bidirectional stream
	stream := c.Connect(ctx)

	c.mu.Lock()
	c.stream = stream
	c.mu.Unlock()

	// Send registration message
	registration := &tunneldv1.Message{
		Registration: &tunneldv1.Message_Registration{
			DeploymentId: c.deploymentID,
			IsServer:     false, // We are the client (local tunnel)
			Protocol:     tunneldv1.Message_PROTOCOL_TCP,
			FunctionUrl:  c.functionURL,
			OidcToken:    c.oidcToken,
		},
	}

	if err := stream.Send(registration); err != nil {
		return fmt.Errorf("failed to send registration: %w", err)
	}

	slog.Info("Registration sent, waiting for messages...")

	c.mu.Lock()
	c.isConnected = true
	c.reconnectAttempts = 0
	c.mu.Unlock()

	// Handle incoming messages
	for {
		msg, err := stream.Receive()
		if err != nil {
			if err == io.EOF {
				return fmt.Errorf("stream closed by server")
			}
			return fmt.Errorf("receive error: %w", err)
		}

		c.handleMessage(msg)
	}
}

// handleMessage processes an incoming message from tunneld.
func (c *ConnectRPCTunnelClient) handleMessage(msg *tunneldv1.Message) {
	connID := msg.GetConnectionId()

	// Handle close messages
	if msg.GetClose() {
		conn, _ := c.connections.LoadAndDelete(connID)
		if conn != nil {
			_ = conn.Close()
		}
		return
	}

	// Handle data messages
	data := msg.GetData()

	// Check if this is for an existing connection
	if conn, ok := c.connections.Load(connID); ok {
		// Deliver data to existing connection
		select {
		case conn.readBuf <- data:
		default:
			slog.Warn("Connection read buffer full, dropping data",
				"connection_id", connID,
				"data_len", len(data),
			)
		}
		return
	}

	// This is a new inbound connection from tunneld (bridge service requesting us to make a connection)
	// The message contains the destination the bridge wants us to connect to
	source := msg.GetSource()
	dest := msg.GetDest()

	if dest == nil {
		slog.Warn("Received message without destination", "connection_id", connID)
		return
	}

	// Generate connection ID from source and destination if not provided
	if connID == "" && source != nil {
		connID = generateConnectionID(source.GetIp(), int(source.GetPort()), dest.GetIp(), int(dest.GetPort()))
	}

	// Build addresses
	sourceAddr := ""
	if source != nil {
		sourceAddr = fmt.Sprintf("%s:%d", source.GetIp(), source.GetPort())
	}
	destAddr := fmt.Sprintf("%s:%d", dest.GetIp(), dest.GetPort())

	// Register the connection immediately before spawning the handler
	// This ensures subsequent data packets are routed correctly
	conn := newTunnelConn(connID, sourceAddr, destAddr, c)
	c.connections.Store(connID, conn)

	slog.Info("New inbound request from bridge",
		"connection_id", connID,
		"dest", destAddr,
	)

	// Handle the request from the bridge service - make the connection on its behalf
	go c.handleBridgeRequest(conn, data)
}

// handleBridgeRequest handles a request from the bridge service to make a connection.
// The connection is already registered in the connections map before this is called.
func (c *ConnectRPCTunnelClient) handleBridgeRequest(conn *tunnelConn, initialData []byte) {
	connID := conn.id
	destAddr := conn.dest

	// Connect to the destination on behalf of the bridge
	targetConn, err := net.DialTimeout("tcp", destAddr, 10*time.Second)
	if err != nil {
		slog.Error("Failed to connect to destination for bridge",
			"connection_id", connID,
			"dest", destAddr,
			"error", err,
		)
		c.connections.Delete(connID)
		if err := c.sendClose(connID); err != nil {
			slog.Debug("Failed to send close message", "connection_id", connID, "error", err)
		}
		return
	}
	defer targetConn.Close()

	// Write initial data if provided
	if len(initialData) > 0 {
		if _, err := targetConn.Write(initialData); err != nil {
			slog.Error("Failed to write initial data to destination",
				"connection_id", connID,
				"error", err,
			)
			c.connections.Delete(connID)
			if err := c.sendClose(connID); err != nil {
				slog.Debug("Failed to send close message", "connection_id", connID, "error", err)
			}
			return
		}
	}

	defer func() {
		c.connections.Delete(connID)
		conn.Close()
	}()

	// Bidirectional copy
	done := make(chan struct{}, 2)

	// Tunnel -> Destination
	go func() {
		for data := range conn.readBuf {
			if _, err := targetConn.Write(data); err != nil {
				slog.Debug("Error writing to destination", "error", err)
				break
			}
		}
		done <- struct{}{}
	}()

	// Destination -> Tunnel
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := targetConn.Read(buf)
			if n > 0 {
				if sendErr := c.sendData(connID, buf[:n]); sendErr != nil {
					slog.Debug("Error sending to tunnel", "error", sendErr)
					break
				}
			}
			if err != nil {
				if err != io.EOF {
					slog.Debug("Error reading from destination", "error", err)
				}
				break
			}
		}
		if err := c.sendClose(connID); err != nil {
			slog.Debug("Failed to send close message", "connection_id", connID, "error", err)
		}
		done <- struct{}{}
	}()

	<-done
}

// sendData sends data through the tunnel for a specific connection.
func (c *ConnectRPCTunnelClient) sendData(connID string, data []byte) error {
	c.mu.Lock()
	stream := c.stream
	c.mu.Unlock()

	if stream == nil {
		return fmt.Errorf("not connected")
	}

	msg := &tunneldv1.Message{
		ConnectionId: connID,
		Data:         data,
	}

	return stream.Send(msg)
}

// sendDataWithAddresses sends data through the tunnel with source and destination addresses.
// This should be used for the first message of a new outbound connection so the bridge knows where to connect.
func (c *ConnectRPCTunnelClient) sendDataWithAddresses(connID string, data []byte, sourceAddr, destAddr string) error {
	c.mu.Lock()
	stream := c.stream
	c.mu.Unlock()

	if stream == nil {
		return fmt.Errorf("not connected")
	}

	// Parse source address
	sourceHost, sourcePortStr, _ := net.SplitHostPort(sourceAddr)
	sourcePort, _ := strconv.Atoi(sourcePortStr)

	// Parse destination address
	destHost, destPortStr, _ := net.SplitHostPort(destAddr)
	destPort, _ := strconv.Atoi(destPortStr)

	msg := &tunneldv1.Message{
		ConnectionId: connID,
		Data:         data,
		Source: &tunneldv1.Message_Address{
			Ip:   sourceHost,
			Port: int32(sourcePort),
		},
		Dest: &tunneldv1.Message_Address{
			Ip:   destHost,
			Port: int32(destPort),
		},
	}

	return stream.Send(msg)
}

// sendClose sends a close message for a specific connection.
func (c *ConnectRPCTunnelClient) sendClose(connID string) error {
	c.mu.Lock()
	stream := c.stream
	c.mu.Unlock()

	if stream == nil {
		return fmt.Errorf("not connected")
	}

	msg := &tunneldv1.Message{
		ConnectionId: connID,
		Close:        true,
	}

	return stream.Send(msg)
}

// ConnectWithReconnect connects and handles automatic reconnection until the context is cancelled.
func (c *ConnectRPCTunnelClient) ConnectWithReconnect(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			slog.Info("Tunnel connection stopped", "reason", ctx.Err())
			return
		default:
		}

		err := c.connectAndServe(ctx)
		if err != nil {
			if ctx.Err() != nil {
				slog.Info("Tunnel connection stopped", "reason", ctx.Err())
				return
			}

			// Check if this is a configuration error (InvalidArgument) - don't retry
			if connect.CodeOf(err) == connect.CodeInvalidArgument {
				slog.Error("Configuration error, not retrying", "error", err)
				return
			}

			slog.Error("Connection error", "error", err)
		}

		c.mu.Lock()
		c.isConnected = false
		c.stream = nil
		c.reconnectAttempts++
		attempts := c.reconnectAttempts
		c.mu.Unlock()

		// Close all active connections
		c.connections.Range(func(key string, conn *tunnelConn) bool {
			_ = conn.Close()
			c.connections.Delete(key)
			return true
		})

		delay := time.Duration(1<<uint(attempts-1)) * time.Second
		if delay > maxReconnectDelay {
			delay = maxReconnectDelay
		}

		slog.Info("Reconnecting", "delay", delay, "attempt", attempts)

		select {
		case <-ctx.Done():
			slog.Info("Tunnel connection stopped during reconnect delay", "reason", ctx.Err())
			return
		case <-time.After(delay):
		}
	}
}

// DialThroughTunnel dials a destination through the tunnel connection.
// This is called when the local app initiates an outbound connection.
// sourceAddr is the local client's address (ip:port) derived from the intercepted connection.
// We track the connection and pipe data through the tunnel to the bridge.
func (c *ConnectRPCTunnelClient) DialThroughTunnel(sourceAddr, destination string) (net.Conn, error) {
	c.mu.Lock()
	connected := c.isConnected
	c.mu.Unlock()

	if !connected {
		return nil, fmt.Errorf("tunnel not connected")
	}

	// Parse source address
	sourceHost, sourcePortStr, err := net.SplitHostPort(sourceAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid source address: %w", err)
	}
	sourcePort, err := strconv.Atoi(sourcePortStr)
	if err != nil {
		return nil, fmt.Errorf("invalid source port: %w", err)
	}

	// Parse destination
	destHost, destPortStr, err := net.SplitHostPort(destination)
	if err != nil {
		return nil, fmt.Errorf("invalid destination: %w", err)
	}
	destPort, err := strconv.Atoi(destPortStr)
	if err != nil {
		return nil, fmt.Errorf("invalid port: %w", err)
	}

	// Generate connection ID from actual source and destination
	connID := generateConnectionID(sourceHost, sourcePort, destHost, destPort)

	// Check if we already have this connection
	if conn, ok := c.connections.Load(connID); ok {
		return conn, nil
	}

	// Create tunnel connection
	conn := newTunnelConn(connID, sourceAddr, destination, c)

	// Register the connection - data will be sent when the local app writes
	c.connections.Store(connID, conn)

	slog.Debug("Outbound connection tracked",
		"connection_id", connID,
		"source", sourceAddr,
		"destination", destination,
	)

	return conn, nil
}

// Close closes the tunnel connection.
func (c *ConnectRPCTunnelClient) Close() error {
	c.mu.Lock()
	c.isConnected = false
	stream := c.stream
	c.stream = nil
	c.mu.Unlock()

	// Close all connections
	c.connections.Range(func(key string, conn *tunnelConn) bool {
		conn.Close()
		c.connections.Delete(key)
		return true
	})

	if stream != nil {
		stream.CloseRequest()
		stream.CloseResponse()
	}

	slog.Info("Tunnel connection closed")
	return nil
}
