#!/usr/bin/env bash
set -euo pipefail

DRY_RUN=0
NO_LOAD=0

usage() {
  cat <<'EOF'
Usage: install-macos.sh [--dry-run] [--no-load]

Options:
  --dry-run   Print planned build, plist content, and launchctl commands without changing disk or launchd.
  --no-load   Compile pinea-vdisplay and write the LaunchAgent plist without loading it into launchd.
  -h, --help  Show this help message.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --no-load)
      NO_LOAD=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Error: unknown argument '$1'" >&2
      usage >&2
      exit 2
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
SWIFT_SRC="${REPO_ROOT}/host-bridge/macos/pinea-vdisplay.swift"
CACHE_DIR="${HOME}/.cache/pinea-host"
VDISP_BIN="${CACHE_DIR}/pinea-vdisplay"
PLIST_LABEL="com.pinea.display"
LAUNCH_AGENTS_DIR="${HOME}/Library/LaunchAgents"
PLIST_PATH="${LAUNCH_AGENTS_DIR}/${PLIST_LABEL}.plist"
LOG_PATH="/tmp/pinea-display.log"
PYTHON_BIN="$(command -v python3 || true)"
SWIFTC_BIN="$(command -v swiftc || true)"
DOMAIN_TARGET="gui/$(id -u)"

if [[ ! -f "${SWIFT_SRC}" ]]; then
  echo "Error: missing ${SWIFT_SRC}" >&2
  exit 1
fi
if [[ -z "${PYTHON_BIN}" ]]; then
  echo "Error: python3 not found in PATH" >&2
  exit 1
fi
if [[ "${DRY_RUN}" -eq 0 && -z "${SWIFTC_BIN}" ]]; then
  echo "Error: swiftc not found; install Xcode Command Line Tools" >&2
  exit 1
fi

PLIST_CONTENT="$(cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>${PLIST_LABEL}</string>
  <key>ProgramArguments</key>
  <array>
    <string>${PYTHON_BIN}</string>
    <string>-m</string>
    <string>pinea_host.cli</string>
    <string>display</string>
    <string>--watch</string>
    <string>--virtual</string>
    <string>--fps</string>
    <string>10</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PYTHONPATH</key>
    <string>${REPO_ROOT}/host-bridge/src</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>${REPO_ROOT}</string>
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
)"

if [[ "${DRY_RUN}" -eq 1 ]]; then
  echo "[dry-run] swiftc -O ${SWIFT_SRC} -o ${VDISP_BIN}"
  echo "[dry-run] write ${PLIST_PATH}:"
  printf '%s\n' "${PLIST_CONTENT}"
  if [[ "${NO_LOAD}" -eq 0 ]]; then
    echo "[dry-run] launchctl bootout ${DOMAIN_TARGET}/${PLIST_LABEL} || true"
    echo "[dry-run] launchctl bootstrap ${DOMAIN_TARGET} ${PLIST_PATH}"
  fi
  exit 0
fi

mkdir -p "${CACHE_DIR}" "${LAUNCH_AGENTS_DIR}"
"${SWIFTC_BIN}" -O "${SWIFT_SRC}" -o "${VDISP_BIN}"
printf '%s\n' "${PLIST_CONTENT}" > "${PLIST_PATH}"

echo "Compiled virtual display helper: ${VDISP_BIN}"
echo "Wrote LaunchAgent plist: ${PLIST_PATH}"

if [[ "${NO_LOAD}" -eq 0 ]]; then
  launchctl bootout "${DOMAIN_TARGET}/${PLIST_LABEL}" >/dev/null 2>&1 || true
  launchctl bootstrap "${DOMAIN_TARGET}" "${PLIST_PATH}"
  echo "Loaded LaunchAgent ${PLIST_LABEL} into ${DOMAIN_TARGET}"
fi
