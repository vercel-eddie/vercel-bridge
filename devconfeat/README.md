# Devcontainer Feature

This is a Go application that runs as a [Devcontainer feature](https://github.com/devcontainers/features) inside the
user's container. It connects
to [tunneld](https://github.com/vercel/proxy/blob/ethanniser/tunnels-2/services/tunneld/README.md)
via [connectrpc](https://connectrpc.com/) to forward traffic between the container and external services.

## Architecture

```
                                    Devcontainer
  +---------------------------------------------------------------------------------+
  |                                                                                 |
  |   1. App resolves google.com                                                    |
  |              |                                                                  |
  |              v                                                                  |
  |   +--------------------+    2. Intercept DNS     +------------------+           |
  |   |     iptables       | ----------------------> |   DNS Server     |           |
  |   | (UDP 53 redirect)  |                         |                  |           |
  |   +--------------------+                         |  - Match pattern |           |
  |                                                  |  - Resolve real  |           |
  |   3. Return proxy IP (10.128.x.x)                |    IP upstream   |           |
  |              <---------------------------------- |  - Allocate IP   |           |
  |                                                  |    from pool     |           |
  |   4. App connects to 10.128.x.x:443              |  - Register      |           |
  |              |                                   |    mapping       |           |
  |              v                                   +--------+---------+           |
  |   +--------------------+    5. Intercept TCP             |                      |
  |   |     iptables       | -------+                        |                      |
  |   | (10.128.0.0/16)    |        |                        |                      |
  |   +--------------------+        |                        |                      |
  |                                 v                        v                      |
  |                         +------------------------------------------+            |
  |                         |              TCP Proxy                   |            |
  |                         |                                          |            |
  |                         |  6. Lookup 10.128.x.x in registry        |            |
  |                         |     -> hostname: google.com              |            |
  |                         |     -> real IP: 142.250.x.x              |            |
  |                         |                                          |            |
  |                         |  7. Forward google.com:443 via tunnel    |            |
  |                         +---------------------+--------------------+            |
  |                                               |                                 |
  +---------------------------------------------------------------------------------+
                                                  |
                                           connectrpc
                                                  |
                                                  v
                                        +-----------------+
                                        |     tunneld     |
                                        +-----------------+
                                                  |
                                                  v
                                        +-----------------+
                                        |  google.com     |
                                        +-----------------+
```

## How DNS-Based Routing Works

The routing system uses DNS interception to selectively forward traffic through the tunnel:

### 1. IP Pool Allocation

- A CIDR block (`10.128.0.0/16`) is reserved for proxy IP allocation
- This provides ~65,000 unique IPs for concurrent connections

### 2. DNS Interception

- iptables redirects all outbound DNS queries (UDP port 53) to our DNS server
- The DNS server checks if the queried hostname matches any `forward-domains` pattern

### 3. For Matching Domains

1. DNS server resolves the real IP address upstream
2. Allocates a unique IP from the pool (e.g., `10.128.0.1`)
3. Registers a mapping: `{proxyIP: "10.128.0.1", hostname: "google.com", realIP: "142.250.x.x"}`
4. Returns the proxy IP to the application

### 4. For Non-Matching Domains

- DNS query is forwarded upstream unchanged
- Application connects directly without interception

### 5. TCP Interception

- iptables redirects TCP traffic destined for `10.128.0.0/16` to the transparent proxy
- The proxy looks up the destination IP in the registry to get the original hostname
- Connection is forwarded through the tunnel using the hostname

### 6. Connection Cleanup

- When the connection closes, the proxy IP is released back to the pool
- The IP can be reused for future connections

## Environment Variables

| Variable               | Required | Default                   | Description                                   |
|------------------------|----------|---------------------------|-----------------------------------------------|
| `TUNNELD_ADDR`         | No       | -                         | Address of the tunneld server                 |
| `LOCAL_TARGET`         | No       | `127.0.0.1:8000`          | Local address to forward inbound requests to  |
| `FORWARD_DOMAINS`      | No       | -                         | Comma-separated domain patterns to forward    |
| `VERCEL_DEPLOYMENT_ID` | No       | -                         | Deployment ID for tunnel registration         |
| `VERCEL_FUNCTION_URL`  | No       | -                         | Function URL for tunnel registration          |
| `VERCEL_OIDC_TOKEN`    | No       | -                         | OIDC token for tunnel authentication          |
| `LOG_OUTPUT`           | No       | `file`                    | Where to send logs (see Logging section)      |
| `LOG_FILE`             | No       | `/var/log/devconfeat.log` | Log file path when LOG_OUTPUT includes "file" |
| `LOG_LEVEL`            | No       | `info`                    | Log level: debug, info, warn, error           |

## Forward Domains

The `FORWARD_DOMAINS` environment variable (or `--forward-domains` flag) specifies which domains should be routed
through the tunnel.

### Pattern Syntax

| Pattern          | Matches                                               | Does Not Match                   |
|------------------|-------------------------------------------------------|----------------------------------|
| `example.com`    | `example.com`                                         | `www.example.com`                |
| `*.example.com`  | `www.example.com`, `api.example.com`                  | `example.com`, `a.b.example.com` |
| `**.example.com` | `example.com`, `www.example.com`, `a.b.c.example.com` | `other.com`                      |
| `api.*.internal` | `api.foo.internal`, `api.bar.internal`                | `web.foo.internal`               |

### Examples

```bash
# Single domain
export FORWARD_DOMAINS="google.com"

# Multiple patterns (comma-separated)
export FORWARD_DOMAINS="**.google.com,**.googleapis.com,api.example.com"

# Via command line
./devconfeat --forward-domains "**.google.com" --forward-domains "api.example.com"
```

## Logging

Logging uses Go's `slog` package with configurable output destinations.

### LOG_OUTPUT Options

| Value           | Description                     |
|-----------------|---------------------------------|
| `file`          | Log to file only (default)      |
| `stdout`        | Log to stdout only              |
| `stderr`        | Log to stderr only              |
| `stdout,stderr` | Log to both stdout and stderr   |
| `file,stdout`   | Log to file and stdout          |
| `file,stderr`   | Log to file and stderr          |
| `all`           | Log to file, stdout, and stderr |

### Examples

```bash
# Log to stdout (for container environments)
export LOG_OUTPUT=stdout
export LOG_LEVEL=debug

# Log to file and stderr
export LOG_OUTPUT=file,stderr
export LOG_FILE=/tmp/devconfeat.log

# Log everything everywhere
export LOG_OUTPUT=all
```

## Requirements

- Linux container with `NET_ADMIN` capability (for iptables)
- `iptables` installed in the container

## Usage

### As a Devcontainer Feature

Add to your `devcontainer.json`:

```json
{
  "features": {
    "./devconfeat": {
      "tunneldAddr": "tunneld.example.com:443",
      "localTarget": "127.0.0.1:8000",
      "forwardDomains": "**.google.com,**.googleapis.com"
    }
  },
  "capAdd": [
    "NET_ADMIN"
  ]
}
```

#### Feature Options

| Option           | Type   | Default          | Description                                  |
|------------------|--------|------------------|----------------------------------------------|
| `tunneldAddr`    | string | `""`             | Address of the tunneld server                |
| `localTarget`    | string | `127.0.0.1:8000` | Local address to forward inbound requests to |
| `forwardDomains` | string | `""`             | Comma-separated domain patterns to forward   |

### Command Line Usage

```
Usage: devconfeat [options]

Options:
  --tunneld-addr string
        Address of tunneld server (e.g., tunneld.example.com:443)
  --local-target string
        Local target to forward requests to (default "127.0.0.1:8000")
  --forward-domains string
        Domain patterns to forward through the tunnel (repeatable)
  --proxy-port int
        Port for transparent proxy (0 = random)
  --dns-port int
        Port for DNS server (0 = random)
```

### Manual Installation

```bash
# Build
cd devconfeat
go build -o devconfeat .

# Run with tunnel and domain forwarding
export TUNNELD_ADDR=tunneld.example.com:443
export FORWARD_DOMAINS="**.google.com,**.example.com"
./devconfeat

# Run without tunnel (stub mode - direct connections)
export FORWARD_DOMAINS="**.example.com"
./devconfeat
```

## Code Architecture

```
devconfeat/
├── main.go              # Entry point, iptables setup, TCP proxy
├── tunnel.go            # TunnelClient interface definition
├── tunnel_stub.go       # StubTunnelClient (direct connections)
├── tunnel_connectrpc.go # ConnectRPCTunnelClient (tunneld)
├── tunnel_conn.go       # tunnelConn net.Conn implementation
├── logging.go           # Configurable slog-based logging
├── sockopt_linux.go     # Linux SO_ORIGINAL_DST support
├── sockopt_other.go     # Non-Linux stub
├── dns/
│   └── server.go        # DNS server with pattern matching
├── ippool/
│   └── pool.go          # IP address pool allocator
└── conntrack/
    └── registry.go      # Connection tracking registry
```

### Component Responsibilities

| Component            | Responsibility                                                 |
|----------------------|----------------------------------------------------------------|
| `dns.Server`         | Intercept DNS, match patterns, allocate IPs, register mappings |
| `ippool.Pool`        | Manage CIDR block, allocate/release IPs                        |
| `conntrack.Registry` | Map proxy IPs to hostname/real IP pairs                        |
| `TCP Proxy`          | Look up registry, forward connections through tunnel           |
| `TunnelClient`       | Interface for tunnel implementations (stub or real)            |

## Building

### Development Build

```bash
cd devconfeat
go build -o devconfeat .
```

### Cross-Compile for Linux

```bash
# For amd64
GOOS=linux GOARCH=amd64 go build -o devconfeat-linux-amd64 .

# For arm64
GOOS=linux GOARCH=arm64 go build -o devconfeat-linux-arm64 .
```

## Limitations

- Only TCP traffic is forwarded (DNS uses UDP but is handled separately)
- Requires `NET_ADMIN` capability for iptables
- Linux only (uses Linux-specific socket options and iptables)
- IPv4 only (IPv6 not currently supported)
- Maximum ~65,000 concurrent forwarded connections (limited by IP pool size)
