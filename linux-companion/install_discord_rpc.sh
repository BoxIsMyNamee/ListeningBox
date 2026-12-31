#!/usr/bin/env bash
set -euo pipefail

RAW_BASE="https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion"
BIN_DIR="$HOME/.local/bin"
SCRIPT_PATH="$BIN_DIR/listeningbox_discord_rpc.py"
UNIT_DIR="$HOME/.config/systemd/user"
UNIT_PATH="$UNIT_DIR/listeningbox-discord-rpc.service"
LB_USER="${1:-HarperSeemsCool}"

mkdir -p "$BIN_DIR" "$UNIT_DIR"

echo "Downloading listeningbox_discord_rpc.py..."
curl -fsSL "$RAW_BASE/discord_rpc_bridge.py" -o "$SCRIPT_PATH"
chmod +x "$SCRIPT_PATH"

cat > "$UNIT_PATH" <<EOF
[Unit]
Description=ListeningBox ListenBrainz -> Discord Rich Presence Bridge
After=network-online.target graphical-session.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/bin/python3 $SCRIPT_PATH --username $LB_USER
Restart=always
RestartSec=5
Environment=PYTHONUNBUFFERED=1

[Install]
WantedBy=default.target
EOF

systemctl --user daemon-reload
systemctl --user enable --now listeningbox-discord-rpc.service
systemctl --user status listeningbox-discord-rpc.service --no-pager -l | head -n 20

echo ""
echo "Installed & started listeningbox-discord-rpc.service for user '$LB_USER'!"
echo "View live logs anytime with: journalctl --user -u listeningbox-discord-rpc -f"
