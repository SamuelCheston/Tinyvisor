#!/bin/bash
# Minivisor Remote Deployment Script
# Supports Alpine Linux (apk/openrc) and Ubuntu/Debian (apt/systemd)
# Usage: ./deploy_remote.sh [ip] [user] [password]
# Works with a non-root login user: privileged steps then go through "sudo -S".

IP=${1:-""}
USER=${2:-""}
PASS=${3:-""}

SSH_OPTS="-o StrictHostKeyChecking=no"
INSTALL_DIR="/opt/tinyvisor"
# "root" when the login user already is uid 0, "sudo" otherwise. Set in Step 2.
PRIV="root"

run_ssh() {
    sshpass -p "$PASS" ssh $SSH_OPTS "$USER@$IP" "$@"
}

run_scp() {
    sshpass -p "$PASS" scp $SSH_OPTS "$@"
}

run_priv() {
    payload_b64=$(printf '%s\n' "$1" | base64 | tr -d '\n')
    if [ "$PRIV" = "sudo" ]; then
        printf '%s\n' "$PASS" | sshpass -p "$PASS" ssh $SSH_OPTS -o PubkeyAuthentication=no "$USER@$IP" \
            "sudo -S -p '' bash -c 'echo $payload_b64 | base64 -d | bash'"
    else
        run_ssh "bash -c 'echo $payload_b64 | base64 -d | bash'"
    fi
}

upload_priv() {
    # upload_priv <local-file> <remote-path>; stages via /tmp when the login user cannot write there.
    if [ "$PRIV" = "sudo" ]; then
        stage="/tmp/tinyvisor-upload.$$"
        run_scp "$1" "$USER@$IP:$stage" || return 1
        run_priv "mv $stage $2 && chmod 755 $2"
    else
        run_scp "$1" "$USER@$IP:$2"
    fi
}

echo "--- Step 1: Building Minivisor ---"
./build.sh

if [ ! -f "build/tinyvisor" ]; then
    echo "Error: Build failed, binary not found."
    exit 1
fi

echo "--- Step 2: Detecting Remote OS ($IP) ---"
OS_ID=$(run_ssh "cat /etc/os-release 2>/dev/null | grep '^ID=' | cut -d= -f2 | tr -d '\"'")
echo "Detected OS: $OS_ID"

REMOTE_UID=$(run_ssh "id -u")
if [ "$REMOTE_UID" != "0" ]; then
    PRIV="sudo"
    echo "Login user is not root (uid=$REMOTE_UID); privileged steps will use sudo."
    if ! run_priv "true" >/dev/null 2>&1; then
        echo "Error: sudo authentication failed for $USER@$IP."
        exit 1
    fi
fi

case "$OS_ID" in
    alpine)
        echo "--- Step 3: Preparing Remote Environment (Alpine) ---"
        run_priv "apk update
apk add bash ca-certificates shadow tmux
mkdir -p $INSTALL_DIR"
        INIT_TYPE="openrc"
        ;;
    ubuntu|debian)
        echo "--- Step 3: Preparing Remote Environment (Ubuntu/Debian) ---"
        run_priv "apt-get update
apt-get install -y bash ca-certificates tmux
mkdir -p $INSTALL_DIR"
        INIT_TYPE="systemd"
        ;;
    *)
        echo "Error: Unsupported OS '$OS_ID'. Only Alpine and Ubuntu/Debian are supported."
        exit 1
        ;;
esac

echo "--- Step 4: Uploading Binary ---"
if ! upload_priv build/tinyvisor "$INSTALL_DIR/tinyvisor"; then
    echo "Error: Upload failed."
    exit 1
fi

echo "--- Step 5: Cleaning Up Old Service Files ---"
if [ "$INIT_TYPE" = "systemd" ]; then
    # Remove any leftover OpenRC init script to avoid SysV fallback
    run_priv "if [ -f /etc/init.d/tinyvisor ]; then
    echo 'Removing old OpenRC init script...'
    update-rc.d -f tinyvisor remove 2>/dev/null || true
    rm -f /etc/init.d/tinyvisor
fi"
else
    # Remove any leftover systemd unit file
    run_priv "if [ -f /etc/systemd/system/tinyvisor.service ]; then
    echo 'Removing old systemd unit file...'
    systemctl disable tinyvisor 2>/dev/null || true
    rm -f /etc/systemd/system/tinyvisor.service
    systemctl daemon-reload 2>/dev/null || true
fi"
fi

echo "--- Step 6: Installing $INIT_TYPE Service ---"
# Run the installer from the install dir so config.json is created there.
run_priv "chmod +x $INSTALL_DIR/tinyvisor
cd $INSTALL_DIR
./tinyvisor -service-install $INIT_TYPE
# Ensure tinyvisor user owns the directory (best-effort, may fail if user creation failed)
chown -R tinyvisor:tinyvisor $INSTALL_DIR 2>/dev/null || chown -R tinyvisor $INSTALL_DIR 2>/dev/null || true"

if [ "$INIT_TYPE" = "openrc" ]; then
    run_priv "rc-update add tinyvisor default
rc-service tinyvisor restart"
else
    run_priv "systemctl daemon-reload
systemctl enable tinyvisor
systemctl restart tinyvisor"
fi

echo "--- Deployment Complete ---"
echo "Visit: http://$IP:7891"

# Read pairing PIN from remote config
PIN=$(run_ssh "grep pairingPIN $INSTALL_DIR/config.json" | sed 's/.*: *"\([^"]*\)".*/\1/')
if [ -n "$PIN" ]; then
    echo "Pairing PIN: $PIN"
fi
