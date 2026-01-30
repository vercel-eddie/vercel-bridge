package dns

import (
	"bufio"
	"log/slog"
	"net"
	"os"
	"strings"

	"devconfeat/conntrack"

	"github.com/miekg/dns"
)

// Server is a DNS server that intercepts queries matching configured patterns,
// allocates proxy IPs, and registers mappings for the TCP proxy.
type Server struct {
	patterns []string
	upstream string
	client   *dns.Client
	server   *dns.Server
	conn     *net.UDPConn
	port     int
	registry *conntrack.Registry
}

// Config holds the DNS server configuration.
type Config struct {
	// ListenAddr is the address to listen on (e.g., "127.0.0.1:53")
	ListenAddr string

	// Upstream is the upstream DNS server to forward non-matching queries to (e.g., "8.8.8.8:53")
	Upstream string

	// Patterns is a list of hostname wildcard patterns to intercept
	Patterns []string

	// Registry is the connection tracking registry for IP allocation
	Registry *conntrack.Registry
}

// New creates a new DNS server with the given configuration.
func New(cfg Config) (*Server, error) {
	patterns := make([]string, 0, len(cfg.Patterns))
	for _, p := range cfg.Patterns {
		patterns = append(patterns, strings.ToLower(strings.TrimSpace(p)))
	}

	upstream := cfg.Upstream
	if upstream == "" {
		upstream = getSystemResolver()
	}

	// Create UDP listener to support port 0 (random port allocation)
	addr, err := net.ResolveUDPAddr("udp", cfg.ListenAddr)
	if err != nil {
		return nil, err
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}

	// Get the actual port
	actualAddr := conn.LocalAddr().(*net.UDPAddr)

	s := &Server{
		patterns: patterns,
		upstream: upstream,
		client:   &dns.Client{},
		conn:     conn,
		port:     actualAddr.Port,
		registry: cfg.Registry,
	}

	s.server = &dns.Server{
		PacketConn: conn,
		Handler:    dns.HandlerFunc(s.handleDNS),
	}

	return s, nil
}

// Port returns the port the DNS server is listening on.
func (s *Server) Port() int {
	return s.port
}

// ListenAndServe starts the DNS server.
func (s *Server) ListenAndServe() error {
	slog.Info("DNS server starting", "port", s.port, "upstream", s.upstream, "patterns", len(s.patterns))
	return s.server.ActivateAndServe()
}

// Shutdown gracefully shuts down the DNS server.
func (s *Server) Shutdown() error {
	return s.server.Shutdown()
}

// handleDNS processes incoming DNS queries.
func (s *Server) handleDNS(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = false

	for _, q := range r.Question {
		name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
		slog.Debug("DNS query received", "name", name, "type", dns.TypeToString[q.Qtype], "patterns", s.patterns)

		// Only intercept A queries (IPv4)
		if q.Qtype != dns.TypeA {
			slog.Debug("Forwarding non-A query upstream", "name", name, "type", dns.TypeToString[q.Qtype])
			s.forwardUpstream(w, r)
			return
		}

		matched := s.matchesPattern(name)
		slog.Debug("Pattern match result", "name", name, "matched", matched)

		if matched {
			// Resolve the real IP first
			realIP := s.resolveUpstream(name)
			if realIP == nil {
				slog.Warn("Failed to resolve real IP for matched domain", "name", name)
				s.forwardUpstream(w, r)
				return
			}

			// Allocate a proxy IP and register the mapping
			proxyIP, err := s.registry.Register(name, realIP)
			if err != nil {
				slog.Error("Failed to allocate proxy IP", "name", name, "error", err)
				s.forwardUpstream(w, r)
				return
			}

			slog.Info("DNS intercepted",
				"hostname", name,
				"real_ip", realIP,
				"proxy_ip", proxyIP,
			)

			rr := &dns.A{
				Hdr: dns.RR_Header{
					Name:   q.Name,
					Rrtype: dns.TypeA,
					Class:  dns.ClassINET,
					Ttl:    1, // Short TTL since we're tracking connections
				},
				A: proxyIP.To4(),
			}
			m.Answer = append(m.Answer, rr)

			if err := w.WriteMsg(m); err != nil {
				slog.Error("Failed to write DNS response", "error", err)
				s.registry.Release(proxyIP)
			}
			return
		}
	}

	// No match, forward upstream
	s.forwardUpstream(w, r)
}

// resolveUpstream resolves a hostname using the upstream DNS server.
func (s *Server) resolveUpstream(hostname string) net.IP {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(hostname), dns.TypeA)

	resp, _, err := s.client.Exchange(m, s.upstream)
	if err != nil {
		slog.Error("Failed to resolve hostname upstream", "hostname", hostname, "error", err)
		return nil
	}

	for _, ans := range resp.Answer {
		if a, ok := ans.(*dns.A); ok {
			return a.A
		}
	}

	return nil
}

// forwardUpstream forwards the DNS query to the upstream server.
func (s *Server) forwardUpstream(w dns.ResponseWriter, r *dns.Msg) {
	resp, _, err := s.client.Exchange(r, s.upstream)
	if err != nil {
		slog.Error("Failed to forward DNS query upstream", "error", err)
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeServerFailure)
		_ = w.WriteMsg(m)
		return
	}

	if err := w.WriteMsg(resp); err != nil {
		slog.Error("Failed to write upstream DNS response", "error", err)
	}
}

// matchesPattern checks if the hostname matches any configured pattern.
func (s *Server) matchesPattern(hostname string) bool {
	for _, pattern := range s.patterns {
		if matchWildcard(pattern, hostname) {
			return true
		}
	}
	return false
}

// getSystemResolver reads the system's default DNS resolver from /etc/resolv.conf.
// Falls back to 8.8.8.8:53 if unable to determine system resolver.
func getSystemResolver() string {
	file, err := os.Open("/etc/resolv.conf")
	if err != nil {
		slog.Debug("Failed to open /etc/resolv.conf, using fallback", "error", err)
		return "8.8.8.8:53"
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			ns := fields[1]
			// Skip localhost to avoid loops (we're running on localhost)
			if ns == "127.0.0.1" || ns == "::1" || strings.HasPrefix(ns, "127.") {
				continue
			}
			if !strings.Contains(ns, ":") {
				ns = ns + ":53"
			}
			slog.Debug("Using system resolver", "nameserver", ns)
			return ns
		}
	}

	slog.Debug("No suitable nameserver found in /etc/resolv.conf, using fallback")
	return "8.8.8.8:53"
}

// matchWildcard checks if hostname matches a wildcard pattern.
// Supports * as a wildcard that matches any sequence of characters within a single label,
// and ** to match across multiple labels.
// Examples:
//   - "*.example.com" matches "foo.example.com" but not "bar.foo.example.com"
//   - "**.example.com" matches "foo.example.com" and "bar.foo.example.com"
//   - "api.*.internal" matches "api.foo.internal"
func matchWildcard(pattern, hostname string) bool {
	// Handle exact match
	if pattern == hostname {
		return true
	}

	// Handle ** (matches multiple labels)
	if strings.HasPrefix(pattern, "**.") {
		suffix := pattern[2:] // Include the dot: ".example.com"
		return strings.HasSuffix(hostname, suffix) || hostname == pattern[3:]
	}

	// Handle single * wildcard
	patternParts := strings.Split(pattern, ".")
	hostParts := strings.Split(hostname, ".")

	if len(patternParts) != len(hostParts) {
		return false
	}

	for i, pp := range patternParts {
		if pp == "*" {
			continue
		}
		if pp != hostParts[i] {
			return false
		}
	}

	return true
}
