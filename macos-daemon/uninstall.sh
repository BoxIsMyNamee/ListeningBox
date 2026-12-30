#!/usr/bin/env bash
set -euo pipefail

LABEL="com.boxismynamee.listeningbox"
PLIST_PATH="$HOME/Library/LaunchAgents/$LABEL.plist"
SCRIPT_PATH="$HOME/.local/bin/listeningbox_mac.py"

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}" "$PLIST_PATH" 2>/dev/null || true
rm -f "$PLIST_PATH" "$SCRIPT_PATH"

echo "ListeningBox macOS daemon stopped and removed."
echo "Config/cache kept at ~/.config/listeningbox (delete manually if desired)."
