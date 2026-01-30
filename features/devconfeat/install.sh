#!/bin/bash
set -e

# Install iptables if not present
if ! command -v iptables &> /dev/null; then
    if command -v apt-get &> /dev/null; then
        apt-get update && apt-get install -y iptables
    elif command -v apk &> /dev/null; then
        apk add --no-cache iptables
    elif command -v yum &> /dev/null; then
        yum install -y iptables
    fi
fi

# Copy binary for architecture
ARCH=$(uname -m)
case "$ARCH" in
    x86_64) GOARCH="amd64" ;;
    aarch64|arm64) GOARCH="arm64" ;;
    *) echo "Unsupported architecture: $ARCH"; exit 1 ;;
esac

cp "$(dirname "$0")/bin/devconfeat-linux-${GOARCH}" /usr/local/bin/devconfeat
chmod +x /usr/local/bin/devconfeat

# Write env vars from feature options (available as TUNNELDADDR, LOCALTARGET, VERCELFUNCTIONURL, FORWARDDOMAINS during install)
# Write to /etc/environment for system-wide availability (read by PAM)
{
    echo "TUNNELD_ADDR=${TUNNELDADDR:-}"
    echo "LOCAL_TARGET=${LOCALTARGET:-127.0.0.1:8000}"
    echo "VERCEL_FUNCTION_URL=${VERCELFUNCTIONURL:-}"
    echo "FORWARD_DOMAINS=${FORWARDDOMAINS:-}"
} >> /etc/environment

# Also write to /etc/profile.d for shell login sessions
cat > /etc/profile.d/devconfeat.sh << EOF
export TUNNELD_ADDR="${TUNNELDADDR:-}"
export LOCAL_TARGET="${LOCALTARGET:-127.0.0.1:8000}"
export VERCEL_FUNCTION_URL="${VERCELFUNCTIONURL:-}"
export FORWARD_DOMAINS="${FORWARDDOMAINS:-}"
EOF

# Entrypoint runs devconfeat with sudo (needed for iptables)
cat > /usr/local/bin/devconfeat-entrypoint.sh << 'EOF'
#!/bin/bash
# Source profile in case env vars aren't inherited
[ -f /etc/profile.d/devconfeat.sh ] && source /etc/profile.d/devconfeat.sh
# Run devconfeat as root (required for iptables), passing env vars explicitly
sudo -E /usr/local/bin/devconfeat &
exec "$@"
EOF
chmod +x /usr/local/bin/devconfeat-entrypoint.sh
