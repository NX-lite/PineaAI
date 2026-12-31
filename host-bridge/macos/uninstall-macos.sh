#!/usr/bin/env bash
set -euo pipefail

PLIST_LABEL="com.pinea.display"
PLIST_PATH="${HOME}/Library/LaunchAgents/${PLIST_LABEL}.plist"
DOMAIN_TARGET="gui/$(id -u)"

launchctl bootout "${DOMAIN_TARGET}/${PLIST_LABEL}" >/dev/null 2>&1 || true

if [[ -f "${PLIST_PATH}" ]]; then
  rm -f "${PLIST_PATH}"
  echo "Removed LaunchAgent plist: ${PLIST_PATH}"
else
  echo "LaunchAgent plist not found: ${PLIST_PATH}"
fi
