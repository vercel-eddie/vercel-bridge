//go:build !linux

package main

import (
	"fmt"
	"net"
)

// getAddrString extracts ip:port from a net.Addr.
func getAddrString(addr net.Addr) (string, error) {
	switch a := addr.(type) {
	case *net.TCPAddr:
		return fmt.Sprintf("%s:%d", a.IP.String(), a.Port), nil
	case *net.UDPAddr:
		return fmt.Sprintf("%s:%d", a.IP.String(), a.Port), nil
	default:
		return "", fmt.Errorf("unsupported address type: %T", addr)
	}
}

func getOriginalDst(conn net.Conn) (string, error) {
	// SO_ORIGINAL_DST is only available on Linux
	// On other platforms, return the remote address as a fallback
	return "", fmt.Errorf("SO_ORIGINAL_DST not supported on this platform")
}
