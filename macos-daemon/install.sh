#!/usr/bin/env bash
set -euo pipefail

LABEL="com.boxismynamee.listeningbox"
BIN_DIR="$HOME/.local/bin"
SCRIPT_PATH="$BIN_DIR/listeningbox_mac.py"
CONFIG_DIR="$HOME/.config/listeningbox"
CONFIG_PATH="$CONFIG_DIR/config.json"
PLIST_DIR="$HOME/Library/LaunchAgents"
PLIST_PATH="$PLIST_DIR/$LABEL.plist"
LOG_PATH="$HOME/Library/Logs/ListeningBox.log"
RAW_URL="https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/macos-daemon/listeningbox_mac.py"

mkdir -p "$BIN_DIR" "$CONFIG_DIR" "$PLIST_DIR" "$HOME/Library/Logs"

echo "Downloading ListeningBox macOS daemon..."
curl -fsSL "$RAW_URL" -o "$SCRIPT_PATH"
chmod +x "$SCRIPT_PATH"

PYTHON_BIN="$(command -v python3)"
echo "Using Python: $PYTHON_BIN"

if [[ -f "$CONFIG_PATH" ]]; then
  echo "Existing config found at $CONFIG_PATH (keeping it)."
else
  read -rsp "Paste your ListenBrainz User Token: " LB_TOKEN </dev/tty
  echo ""
  LB_TOKEN="$(printf '%s' "$LB_TOKEN" | tr -d '[:space:]')"
  if [[ -z "$LB_TOKEN" ]]; then
    echo "Error: token cannot be empty." >&2
    exit 1
  fi

  echo "Validating token with ListenBrainz..."
  USERNAME="$("$PYTHON_BIN" - "$LB_TOKEN" <<'PY'
import json, sys, urllib.request
token = sys.argv[1]
req = urllib.request.Request(
    "https://api.listenbrainz.org/1/validate-token",
    headers={"Authorization": f"Token {token}", "User-Agent": "ListeningBox-macOS/1.0.0"},
)
with urllib.request.urlopen(req, timeout=10) as r:
    data = json.loads(r.read().decode())
if not data.get("valid") or not data.get("user_name"):
    sys.exit("Invalid ListenBrainz token.")
print(data["user_name"])
PY
)"
  echo "Connected as: $USERNAME"

  "$PYTHON_BIN" - "$CONFIG_PATH" "$LB_TOKEN" "$USERNAME" <<'PY'
import json, sys
path, token, user = sys.argv[1], sys.argv[2], sys.argv[3]
with open(path, "w", encoding="utf-8") as f:
    json.dump({"listenbrainz_token": token, "username": user}, f, indent=2)
PY
  chmod 600 "$CONFIG_PATH"
fi

cat > "$PLIST_PATH" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>${LABEL}</string>
  <key>ProgramArguments</key>
  <array>
    <string>${PYTHON_BIN}</string>
    <string>${SCRIPT_PATH}</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${LOG_PATH}</string>
  <key>StandardErrorPath</key>
  <string>${LOG_PATH}</string>
</dict>
</plist>
EOF

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}" "$PLIST_PATH" 2>/dev/null || true
launchctl bootstrap "gui/${UID_NUM}" "$PLIST_PATH"
launchctl kickstart -k "gui/${UID_NUM}/${LABEL}"

echo ""
echo "ListeningBox macOS daemon is installed and running at boot!"
echo "Logs: tail -f \"$LOG_PATH\""
echo "(Note: macOS may ask once to allow Terminal/python3 to control Music.app — click Allow.)"
