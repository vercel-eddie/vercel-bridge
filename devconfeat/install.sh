#!/bin/bash
set -e

echo "Installing devconfeat (DevConfeat Tunnel Client)..."

# Install iptables if not present
if ! command -v iptables &> /dev/null; then
    echo "Installing iptables..."
    if command -v apt-get &> /dev/null; then
        apt-get update && apt-get install -y iptables
    elif command -v apk &> /dev/null; then
        apk add --no-cache iptables
    elif command -v yum &> /dev/null; then
        yum install -y iptables
    else
        echo "WARNING: Could not install iptables. Outbound traffic interception will not work."
    fi
fi

# Determine architecture
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)
        GOARCH="amd64"
        ;;
    aarch64|arm64)
        GOARCH="arm64"
        ;;
    *)
        echo "Unsupported architecture: $ARCH"
        exit 1
        ;;
esac

FEATURE_DIR="$(dirname "$0")"

# Check if pre-built binary exists
if [ -f "${FEATURE_DIR}/devconfeat-linux-${GOARCH}" ]; then
    echo "Using pre-built binary for linux/${GOARCH}..."
    cp "${FEATURE_DIR}/devconfeat-linux-${GOARCH}" /usr/local/bin/devconfeat
    chmod +x /usr/local/bin/devconfeat
elif [ -f "${FEATURE_DIR}/devconfeat-linux" ]; then
    echo "Using pre-built binary..."
    cp "${FEATURE_DIR}/devconfeat-linux" /usr/local/bin/devconfeat
    chmod +x /usr/local/bin/devconfeat
else
    echo "No pre-built binary found, building from source..."

    # Install Go if not present
    if ! command -v go &> /dev/null; then
        echo "Installing Go..."
        GO_VERSION="1.21.5"
        curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GOARCH}.tar.gz" | tar -C /usr/local -xzf -
        export PATH=$PATH:/usr/local/go/bin
    fi

    # Build devconfeat
    cd "${FEATURE_DIR}"
    echo "Building devconfeat..."
    CGO_ENABLED=0 GOOS=linux GOARCH=${GOARCH} go build -o /usr/local/bin/devconfeat .
fi

# Write env vars from feature options to /etc/environment for system-wide availability
# Options are passed as uppercase env vars: TUNNELDADDR, LOCALTARGET, VERCELFUNCTIONURL, FORWARDDOMAINS
{
    echo "TUNNELD_ADDR=${TUNNELDADDR:-}"
    echo "LOCAL_TARGET=${LOCALTARGET:-127.0.0.1:8000}"
    echo "VERCEL_FUNCTION_URL=${VERCELFUNCTIONURL:-}"
    echo "FORWARD_DOMAINS=${FORWARDDOMAINS:-}"
} >> /etc/environment

# Also write to /etc/profile.d for shell login sessions
cat > /etc/profile.d/devconfeat.sh << PROFILE_EOF
export TUNNELD_ADDR="${TUNNELDADDR:-}"
export LOCAL_TARGET="${LOCALTARGET:-127.0.0.1:8000}"
export VERCEL_FUNCTION_URL="${VERCELFUNCTIONURL:-}"
export FORWARD_DOMAINS="${FORWARDDOMAINS:-}"
PROFILE_EOF

# Create entrypoint wrapper script
cat > /usr/local/bin/devconfeat-entrypoint.sh << 'ENTRYPOINT_EOF'
#!/bin/bash

# DevConfeat entrypoint wrapper
# Starts devconfeat in the background if TUNNELD_ADDR is configured

# Source profile in case env vars aren't inherited
[ -f /etc/profile.d/devconfeat.sh ] && source /etc/profile.d/devconfeat.sh

# Check if we should start (TUNNELD_ADDR must be set)
if [ -z "$TUNNELD_ADDR" ]; then
    echo "devconfeat: TUNNELD_ADDR not set, skipping startup"
    exit 0
fi

echo "Starting devconfeat..."

# Build arguments
ARGS=""

if [ -n "$TUNNELD_ADDR" ]; then
    ARGS="$ARGS -tunneld-addr $TUNNELD_ADDR"
fi

if [ -n "$LOCAL_TARGET" ]; then
    ARGS="$ARGS -local-target $LOCAL_TARGET"
fi

if [ -n "$FORWARD_DOMAINS" ]; then
    ARGS="$ARGS -forward-domains $FORWARD_DOMAINS"
fi

# Start devconfeat in background
/usr/local/bin/devconfeat $ARGS &
DEVCONFEAT_PID=$!
echo "devconfeat started with PID $DEVCONFEAT_PID"

# Give it a moment to start
sleep 1

# Check if it's still running
if ! kill -0 $DEVCONFEAT_PID 2>/dev/null; then
    echo "WARNING: devconfeat failed to start"
fi

# Execute the original command if provided
if [ $# -gt 0 ]; then
    exec "$@"
fi
ENTRYPOINT_EOF
chmod +x /usr/local/bin/devconfeat-entrypoint.sh

# Create convenience startup script for manual use
cat > /usr/local/bin/devconfeat-start << 'START_EOF'
#!/bin/bash

# Manual devconfeat startup script
# Usage: devconfeat-start [options]

show_help() {
    cat << HELP
DevConfeat Tunnel Client

Connects to tunneld via connectrpc to forward traffic between the container
and external services.

Usage: devconfeat-start [options]

Options:
  -a, --tunneld-addr ADDR    Address of tunneld server (required)
  -l, --local-target ADDR    Local target to forward requests to (default: 127.0.0.1:8000)
  -f, --forward-domains LIST Comma-separated domain patterns to forward through tunnel
  -h, --help                 Show this help message

Environment Variables:
  TUNNELD_ADDR          Address of tunneld server
  LOCAL_TARGET          Local forward target
  FORWARD_DOMAINS       Comma-separated domain patterns to forward
  LOG_OUTPUT            Where to log: file, stdout, stderr, or combinations (default: file)
  LOG_FILE              Log file path (default: /var/log/devconfeat.log)
  LOG_LEVEL             Log level: debug, info, warn, error (default: info)

Examples:
  # Using environment variable
  export TUNNELD_ADDR=tunneld.example.com:443
  devconfeat-start

  # Using command line arguments
  devconfeat-start -a tunneld.example.com:443 -l 127.0.0.1:3000

  # With domain forwarding
  devconfeat-start -a tunneld.example.com:443 -f "**.google.com,api.example.com"

  # With debug logging to stdout
  LOG_OUTPUT=stdout LOG_LEVEL=debug devconfeat-start -a tunneld.example.com:443
HELP
}

# Parse arguments
ARGS=""
while [ $# -gt 0 ]; do
    case "$1" in
        -h|--help)
            show_help
            exit 0
            ;;
        -a|--tunneld-addr)
            ARGS="$ARGS -tunneld-addr $2"
            shift 2
            ;;
        -l|--local-target)
            ARGS="$ARGS -local-target $2"
            shift 2
            ;;
        -f|--forward-domains)
            ARGS="$ARGS -forward-domains $2"
            shift 2
            ;;
        *)
            echo "Unknown option: $1"
            show_help
            exit 1
            ;;
    esac
done

exec /usr/local/bin/devconfeat $ARGS
START_EOF
chmod +x /usr/local/bin/devconfeat-start

echo "devconfeat installed successfully!"
echo ""
echo "Usage:"
echo "  export TUNNELD_ADDR=tunneld.example.com:443"
echo "  devconfeat-start"
echo ""
echo "Or use devconfeat-entrypoint.sh for automatic startup."
