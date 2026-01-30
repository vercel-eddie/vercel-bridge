package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"devconfeat/conntrack"
	"devconfeat/dns"
	"devconfeat/ippool"

	"github.com/urfave/cli/v3"
)

const (
	// CIDR block for proxy IP allocation
	// Using 10.128.0.0/16 provides ~65k addresses
	proxyCIDR = "10.128.0.0/16"
)

type DevConfeat struct {
	tunneldAddr string
	localTarget string
	proxyPort   int
	dnsPort     int
	tunnel      TunnelClient
	listener    net.Listener
	dnsServer   *dns.Server
	registry    *conntrack.Registry
}

func main() {
	cmd := &cli.Command{
		Name:  "devconfeat",
		Usage: "Development container feature for tunneling traffic",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "tunneld-addr",
				Usage:   "Address of tunneld server (e.g., tunneld.example.com:443)",
				Sources: cli.EnvVars("TUNNELD_ADDR"),
			},
			&cli.StringFlag{
				Name:    "local-target",
				Value:   "127.0.0.1:8000",
				Usage:   "Local target to forward requests to",
				Sources: cli.EnvVars("LOCAL_TARGET"),
			},
			&cli.IntFlag{
				Name:  "proxy-port",
				Usage: "Port for transparent proxy (0 = random available port)",
			},
			&cli.IntFlag{
				Name:  "dns-port",
				Usage: "Port for DNS server (0 = random available port)",
			},
			&cli.StringSliceFlag{
				Name:    "forward-domains",
				Usage:   "Domain patterns to forward through the tunnel (e.g., '*.example.com', '**.internal')",
				Sources: cli.EnvVars("FORWARD_DOMAINS"),
			},
		},
		Action: run,
	}

	if err := cmd.Run(context.Background(), os.Args); err != nil {
		slog.Error("Fatal error", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd *cli.Command) error {
	// Initialize logging
	if err := InitLogging(); err != nil {
		return fmt.Errorf("failed to initialize logging: %w", err)
	}

	addr := cmd.String("tunneld-addr")
	target := cmd.String("local-target")
	proxyPort := cmd.Int("proxy-port")
	dnsPort := cmd.Int("dns-port")
	forwardDomains := cmd.StringSlice("forward-domains")

	dc := &DevConfeat{
		tunneldAddr: addr,
		localTarget: target,
		proxyPort:   proxyPort,
		dnsPort:     dnsPort,
	}

	// Parse forward domains - handle both multiple flags and comma-separated values
	patterns := make([]string, 0)
	slog.Debug("Raw forward domains from CLI", "forwardDomains", forwardDomains, "count", len(forwardDomains))
	for _, domain := range forwardDomains {
		// Each entry might be comma-separated (from env var)
		for _, d := range strings.Split(domain, ",") {
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			patterns = append(patterns, d)
			slog.Debug("Added forward domain pattern", "pattern", d)
		}
	}
	slog.Info("Parsed forward domains", "patterns", patterns, "count", len(patterns))

	// Start transparent proxy listener first to get the actual port
	if err := dc.startProxyListener(); err != nil {
		return fmt.Errorf("failed to start transparent proxy listener: %w", err)
	}

	// Set up IP pool and connection registry if forward domains are configured
	if len(patterns) > 0 {
		pool, err := ippool.New(proxyCIDR)
		if err != nil {
			return fmt.Errorf("failed to create IP pool: %w", err)
		}
		dc.registry = conntrack.New(pool)

		// Start DNS server (listen on all interfaces for iptables REDIRECT to work)
		dnsServer, err := dns.New(dns.Config{
			ListenAddr: fmt.Sprintf("0.0.0.0:%d", dnsPort),
			Patterns:   patterns,
			Registry:   dc.registry,
		})
		if err != nil {
			return fmt.Errorf("failed to create DNS server: %w", err)
		}
		dc.dnsServer = dnsServer
		dc.dnsPort = dnsServer.Port()
		go func() {
			if err := dnsServer.ListenAndServe(); err != nil {
				slog.Error("DNS server error", "error", err)
			}
		}()
	}

	slog.Info("DevConfeat starting",
		"tunneld_addr", addr,
		"local_target", target,
		"proxy_port", dc.proxyPort,
		"dns_port", dc.dnsPort,
		"forward_domains", len(patterns),
		"proxy_cidr", proxyCIDR,
	)

	// Initialize tunnel client
	dc.tunnel = NewTunnelClient(addr, target)

	// Set up iptables for traffic interception (optional)
	if err := dc.setupIptables(); err != nil {
		slog.Warn("Failed to setup iptables",
			"error", err,
			"hint", "Outbound traffic interception will not work. Make sure you're running in a container with NET_ADMIN capability.",
		)
	}

	// Create context with cancellation for graceful shutdown
	ctx, cancel := context.WithCancel(ctx)

	// Handle cleanup on shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		slog.Info("Shutting down...")
		cancel()
		dc.cleanupIptables()
		if dc.dnsServer != nil {
			_ = dc.dnsServer.Shutdown()
		}
		if dc.listener != nil {
			_ = dc.listener.Close()
		}
		if dc.tunnel != nil {
			_ = dc.tunnel.Close()
		}
		os.Exit(0)
	}()

	// Start accepting connections on the transparent proxy
	go dc.runTransparentProxy()

	// Connect to tunneld and serve
	// In test mode, StubTunnelClient.ConnectWithReconnect() blocks and handles direct connections
	// In production mode, ConnectRPCTunnelClient.ConnectWithReconnect() maintains the tunnel connection
	dc.tunnel.ConnectWithReconnect(ctx)

	return nil
}

func (dc *DevConfeat) setupIptables() error {
	// Only set up iptables if DNS server is running
	if dc.dnsServer == nil {
		slog.Debug("Skipping iptables setup, no DNS server configured")
		return nil
	}

	// Check if iptables exists
	if _, err := exec.LookPath("iptables"); err != nil {
		return fmt.Errorf("iptables not found: %w", err)
	}

	// Get our own UID to exclude our traffic from interception (prevents loops)
	uid := fmt.Sprintf("%d", os.Getuid())

	cmds := [][]string{
		// Create a new chain for our rules
		{"iptables", "-t", "nat", "-N", "DEVCONFEAT"},

		// DNS interception: redirect outbound DNS to our DNS server
		// IMPORTANT: Exclude our own traffic (by UID) to prevent loops when forwarding upstream
		{"iptables", "-t", "nat", "-A", "DEVCONFEAT", "-p", "udp", "--dport", "53", "-m", "owner", "!", "--uid-owner", uid, "-j", "REDIRECT", "--to-ports", fmt.Sprintf("%d", dc.dnsPort)},

		// TCP interception: redirect traffic to our proxy CIDR to the transparent proxy
		// This catches connections to IPs that our DNS allocated from the pool
		{"iptables", "-t", "nat", "-A", "DEVCONFEAT", "-d", proxyCIDR, "-p", "tcp", "-m", "owner", "!", "--uid-owner", uid, "-j", "REDIRECT", "--to-ports", fmt.Sprintf("%d", dc.proxyPort)},

		// Jump to our chain from OUTPUT
		{"iptables", "-t", "nat", "-A", "OUTPUT", "-p", "udp", "--dport", "53", "-j", "DEVCONFEAT"},
		{"iptables", "-t", "nat", "-A", "OUTPUT", "-d", proxyCIDR, "-p", "tcp", "-j", "DEVCONFEAT"},
	}

	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		if output, err := cmd.CombinedOutput(); err != nil {
			slog.Debug("iptables command failed",
				"command", args,
				"error", err,
				"output", string(output),
			)
		}
	}

	slog.Info("iptables rules configured", "dns_port", dc.dnsPort, "proxy_port", dc.proxyPort, "proxy_cidr", proxyCIDR)
	return nil
}

func (dc *DevConfeat) cleanupIptables() {
	if dc.dnsServer == nil {
		return
	}

	cmds := [][]string{
		{"iptables", "-t", "nat", "-D", "OUTPUT", "-p", "udp", "--dport", "53", "-j", "DEVCONFEAT"},
		{"iptables", "-t", "nat", "-D", "OUTPUT", "-d", proxyCIDR, "-p", "tcp", "-j", "DEVCONFEAT"},
		{"iptables", "-t", "nat", "-F", "DEVCONFEAT"},
		{"iptables", "-t", "nat", "-X", "DEVCONFEAT"},
	}

	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		_ = cmd.Run()
	}
	slog.Info("iptables rules cleaned up")
}

// startProxyListener starts the transparent proxy listener and sets the actual port.
func (dc *DevConfeat) startProxyListener() error {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", dc.proxyPort))
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	// Get the actual port if we requested a random one (port 0)
	addr := listener.Addr().(*net.TCPAddr)
	dc.proxyPort = addr.Port
	dc.listener = listener

	return nil
}

func (dc *DevConfeat) runTransparentProxy() {
	slog.Info("Transparent proxy listening", "port", dc.proxyPort)

	for {
		conn, err := dc.listener.Accept()
		if err != nil {
			slog.Error("Accept error", "error", err)
			return
		}

		go dc.handleOutbound(conn)
	}
}

func (dc *DevConfeat) handleOutbound(clientConn net.Conn) {
	defer clientConn.Close()

	// Get the client's source address (the local app making the connection)
	sourceAddr, err := getAddrString(clientConn.RemoteAddr())
	if err != nil {
		slog.Error("Failed to get source address", "error", err)
		return
	}

	// Get original destination using SO_ORIGINAL_DST
	origDst, err := getOriginalDst(clientConn)
	if err != nil {
		slog.Error("Failed to get original destination", "error", err)
		return
	}

	// Parse the original destination to get the proxy IP
	host, port, err := net.SplitHostPort(origDst)
	if err != nil {
		slog.Error("Failed to parse destination", "destination", origDst, "error", err)
		return
	}

	proxyIP := net.ParseIP(host)
	if proxyIP == nil {
		slog.Error("Failed to parse destination IP", "host", host)
		return
	}

	// Look up the connection info from the registry and mark as used
	// This prevents the cleanup goroutine from releasing the IP
	var destination string
	if dc.registry != nil {
		if entry := dc.registry.LookupAndMark(proxyIP); entry != nil {
			// Use the real hostname and port for the tunnel
			destination = fmt.Sprintf("%s:%s", entry.Hostname, port)
			slog.Debug("Resolved proxy IP to hostname",
				"proxy_ip", proxyIP,
				"hostname", entry.Hostname,
				"real_ip", entry.ResolvedIP,
				"port", port,
			)
			// Release the IP when we're done
			defer dc.registry.Release(proxyIP)
		} else {
			slog.Warn("No registry entry for proxy IP", "proxy_ip", proxyIP)
			destination = origDst
		}
	} else {
		destination = origDst
	}

	slog.Debug("Intercepted outbound connection", "source", sourceAddr, "destination", destination)

	// Dial through the tunnel (or directly in test mode via StubTunnelClient)
	targetConn, err := dc.tunnel.DialThroughTunnel(sourceAddr, destination)
	if err != nil {
		slog.Error("Failed to dial destination", "source", sourceAddr, "destination", destination, "error", err)
		return
	}
	defer targetConn.Close()

	slog.Info("Proxying connection", "source", sourceAddr, "destination", destination)

	// Bidirectional copy
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(targetConn, clientConn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, targetConn)
		done <- struct{}{}
	}()
	<-done
}
