package main

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// tunnelConn represents a single logical connection multiplexed over the tunnel.
type tunnelConn struct {
	id         string
	source     string // source address (ip:port)
	dest       string // destination address (ip:port)
	client     *ConnectRPCTunnelClient
	readBuf    chan []byte
	closed     atomic.Bool
	closeOnce  func() (bool, error)
	firstWrite atomic.Bool // tracks if first write has occurred
}

// newTunnelConn creates a new tunnel connection with close logic initialized.
func newTunnelConn(id, source, dest string, client *ConnectRPCTunnelClient) *tunnelConn {
	readBuf := make(chan []byte, 100)
	tc := &tunnelConn{
		id:      id,
		source:  source,
		dest:    dest,
		client:  client,
		readBuf: readBuf,
	}
	tc.closeOnce = sync.OnceValues(func() (bool, error) {
		tc.closed.Store(true)
		// Send close message through tunnel
		if err := tc.client.sendClose(tc.id); err != nil {
			slog.Debug("Failed to send close message", "connection_id", tc.id, "error", err)
		}
		// Close the read buffer channel
		close(tc.readBuf)
		return true, nil
	})
	return tc
}

// generateConnectionID creates a deterministic connection ID from source and destination addresses.
func generateConnectionID(sourceIP string, sourcePort int, destIP string, destPort int) string {
	return fmt.Sprintf("%s:%d->%s:%d", sourceIP, sourcePort, destIP, destPort)
}

// tunnelConn implements net.Conn for a multiplexed tunnel connection.

func (tc *tunnelConn) Read(b []byte) (n int, err error) {
	if tc.closed.Load() {
		return 0, io.EOF
	}

	data, ok := <-tc.readBuf
	if !ok {
		return 0, io.EOF
	}

	n = copy(b, data)
	return n, nil
}

func (tc *tunnelConn) Write(b []byte) (n int, err error) {
	if tc.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	// First write includes source/dest addresses so the bridge knows where to connect
	if tc.firstWrite.CompareAndSwap(false, true) {
		if err := tc.client.sendDataWithAddresses(tc.id, b, tc.source, tc.dest); err != nil {
			tc.firstWrite.Store(false) // Reset on failure
			return 0, err
		}
	} else {
		if err := tc.client.sendData(tc.id, b); err != nil {
			return 0, err
		}
	}

	return len(b), nil
}

func (tc *tunnelConn) Close() error {
	_, err := tc.closeOnce()
	return err
}

func (tc *tunnelConn) isClosed() bool {
	return tc.closed.Load()
}

func (tc *tunnelConn) LocalAddr() net.Addr {
	host, portStr, _ := net.SplitHostPort(tc.source)
	port, _ := strconv.Atoi(portStr)
	if host == "" {
		host = "127.0.0.1"
	}
	return &net.TCPAddr{IP: net.ParseIP(host), Port: port}
}

func (tc *tunnelConn) RemoteAddr() net.Addr {
	host, portStr, _ := net.SplitHostPort(tc.dest)
	port, _ := strconv.Atoi(portStr)
	return &net.TCPAddr{IP: net.ParseIP(host), Port: port}
}

func (tc *tunnelConn) SetDeadline(t time.Time) error {
	return nil // Not implemented for tunnel connections
}

func (tc *tunnelConn) SetReadDeadline(t time.Time) error {
	return nil // Not implemented for tunnel connections
}

func (tc *tunnelConn) SetWriteDeadline(t time.Time) error {
	return nil // Not implemented for tunnel connections
}
