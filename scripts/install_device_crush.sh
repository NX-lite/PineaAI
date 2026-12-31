#!/usr/bin/env bash
set -euo pipefail

# Install charmbracelet/crush ARM64 binary on MaixCAM2 (aarch64, Linux 4.19, 447 MiB RAM, 0 Swap).
# Supports --local or remote SSH via PINEA_HOST / PINEA_SSH_PASS (sshpass -e).

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT_NAME="$(basename "${BASH_SOURCE[0]}")"

PINEA_HOST="${PINEA_HOST:-${HOST:-192.0.2.10}}"
SSH_USER="${SSH_USER:-root}"
SSH_PORT="${SSH_PORT:-22}"

LOCAL_MODE=0
PROXY_URL=""
TARBALL_PATH=""
VERSION="${CRUSH_VERSION:-v1.1.0}"

PINEA_BIN_DIR="/root/.pinea/bin"
CRUSH_BIN="$PINEA_BIN_DIR/crush"

usage() {
  cat <<'EOF'
Usage: install_device_crush.sh [options]

Options:
  --local                 Run directly on MaixCAM2 without SSH wrapper
  --host <ip>             Target device IP or hostname (default: $PINEA_HOST or 192.0.2.10)
  --user <name>           SSH username (default: root)
  --port <port>           SSH port (default: 22)
  --proxy <url>           HTTP/HTTPS/ALL proxy URL for downloads
  --tarball <path>        Local crush_Linux_arm64.tar.gz archive path
  --version <ver>         Release tag to install (default: v1.1.0)
  -h, --help              Show this help message

Environment:
  PINEA_HOST              Target device IP or hostname
  PINEA_SSH_PASS          Optional SSH password used via sshpass -e
  PINEA_TMPDIR            eMMC temporary directory (default: /root/.pinea/.tmp)
EOF
}

require_arg() {
  if [[ "$2" -lt 2 ]]; then
    echo "Error: $1 requires an argument." >&2
    usage >&2
    exit 2
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --local)
      LOCAL_MODE=1
      shift
      ;;
    --host)
      require_arg "$1" "$#"
      PINEA_HOST="$2"
      shift 2
      ;;
    --user)
      require_arg "$1" "$#"
      SSH_USER="$2"
      shift 2
      ;;
    --port)
      require_arg "$1" "$#"
      SSH_PORT="$2"
      shift 2
      ;;
    --proxy)
      require_arg "$1" "$#"
      PROXY_URL="$2"
      shift 2
      ;;
    --tarball)
      require_arg "$1" "$#"
      TARBALL_PATH="$2"
      shift 2
      ;;
    --version)
      require_arg "$1" "$#"
      VERSION="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

VERSION="v${VERSION#v}"
VERSION_NUM="${VERSION#v}"
CRUSH_URL="https://github.com/charmbracelet/crush/releases/download/${VERSION}/crush_${VERSION_NUM}_Linux_arm64.tar.gz"

SSH_OPTS=(-o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -p "$SSH_PORT")
SCP_OPTS=(-o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -P "$SSH_PORT")

run_ssh() {
  if [[ -n "${PINEA_SSH_PASS:-}" ]]; then
    if ! command -v sshpass >/dev/null 2>&1; then
      echo "Error: PINEA_SSH_PASS is set but sshpass is not installed." >&2
      exit 1
    fi
    SSHPASS="$PINEA_SSH_PASS" sshpass -e ssh "${SSH_OPTS[@]}" "$SSH_USER@$PINEA_HOST" "$@"
  else
    ssh -o BatchMode=yes "${SSH_OPTS[@]}" "$SSH_USER@$PINEA_HOST" "$@"
  fi
}

run_scp() {
  if [[ -n "${PINEA_SSH_PASS:-}" ]]; then
    if ! command -v sshpass >/dev/null 2>&1; then
      echo "Error: PINEA_SSH_PASS is set but sshpass is not installed." >&2
      exit 1
    fi
    SSHPASS="$PINEA_SSH_PASS" sshpass -e scp "${SCP_OPTS[@]}" "$@"
  else
    scp -o BatchMode=yes "${SCP_OPTS[@]}" "$@"
  fi
}

if [[ "$LOCAL_MODE" -eq 0 ]]; then
  if [[ -n "$TARBALL_PATH" && ! -f "$TARBALL_PATH" ]]; then
    echo "Error: local tarball not found: $TARBALL_PATH" >&2
    exit 1
  fi

  REMOTE_BASE_TMP="${PINEA_TMPDIR:-/root/.pinea/.tmp}"
  REMOTE_STAGE="$REMOTE_BASE_TMP/pinea_crush_stage_$$"
  REMOTE_SCRIPT="$REMOTE_STAGE/$SCRIPT_NAME"

  cleanup_remote() {
    run_ssh "rm -rf '$REMOTE_STAGE'" >/dev/null 2>&1 || true
  }
  trap cleanup_remote EXIT

  run_ssh "mkdir -p '$REMOTE_STAGE'"
  run_scp "$SCRIPT_DIR/$SCRIPT_NAME" "$SSH_USER@$PINEA_HOST:$REMOTE_SCRIPT"

  REMOTE_ARGS=(--local --version "$VERSION")
  if [[ -n "$PROXY_URL" ]]; then REMOTE_ARGS+=(--proxy "$PROXY_URL"); fi
  if [[ -n "$TARBALL_PATH" ]]; then
    REMOTE_TARBALL="$REMOTE_STAGE/$(basename "$TARBALL_PATH")"
    run_scp "$TARBALL_PATH" "$SSH_USER@$PINEA_HOST:$REMOTE_TARBALL"
    REMOTE_ARGS+=(--tarball "$REMOTE_TARBALL")
  fi

  QUOTED_ARGS=""
  for arg in "${REMOTE_ARGS[@]}"; do
    QUOTED_ARGS+=" $(printf '%q' "$arg")"
  done

  echo "Running $SCRIPT_NAME on $SSH_USER@$PINEA_HOST..."
  run_ssh "chmod +x '$REMOTE_SCRIPT' && PINEA_TMPDIR='$REMOTE_BASE_TMP' bash '$REMOTE_SCRIPT'$QUOTED_ARGS"
  exit $?
fi

if [[ -n "$PROXY_URL" ]]; then
  export HTTP_PROXY="$PROXY_URL"
  export HTTPS_PROXY="$PROXY_URL"
  export ALL_PROXY="$PROXY_URL"
  export http_proxy="$PROXY_URL"
  export https_proxy="$PROXY_URL"
  export all_proxy="$PROXY_URL"
fi

# Always stage archives on eMMC rather than RAM-backed /tmp tmpfs.
PINEA_TMPDIR="${PINEA_TMPDIR:-/root/.pinea/.tmp}"
mkdir -p "$PINEA_TMPDIR"
if [[ ! -w "$PINEA_TMPDIR" ]]; then
  echo "Error: eMMC temp directory is not writable: $PINEA_TMPDIR" >&2
  exit 1
fi
export PINEA_TMPDIR
export TMPDIR="$PINEA_TMPDIR"
export TEMP="$PINEA_TMPDIR"
export TMP="$PINEA_TMPDIR"

WORKDIR="$(mktemp -d "$PINEA_TMPDIR/pinea_crush.XXXXXX")"
cleanup_local() {
  rm -rf "$WORKDIR" || true
}
trap cleanup_local EXIT

fetch_url() {
  local url="$1"
  local dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 --connect-timeout 15 --max-time 300 -o "$dest" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -q --timeout=30 -O "$dest" "$url"
  else
    echo "Error: curl or wget is required." >&2
    exit 1
  fi
}

mkdir -p "$PINEA_BIN_DIR"

if [[ -n "$TARBALL_PATH" ]]; then
  if [[ ! -f "$TARBALL_PATH" ]]; then
    echo "Error: tarball not found: $TARBALL_PATH" >&2
    exit 1
  fi
  ARCHIVE_FILE="$TARBALL_PATH"
  echo "Installing crush from local tarball: $ARCHIVE_FILE"
else
  ARCHIVE_FILE="$WORKDIR/crush_${VERSION_NUM}_Linux_arm64.tar.gz"
  echo "Downloading crush $VERSION from $CRUSH_URL..."
  fetch_url "$CRUSH_URL" "$ARCHIVE_FILE"
fi

tar -xzf "$ARCHIVE_FILE" -C "$WORKDIR"
BIN_FOUND="$(find "$WORKDIR" -type f -name 'crush' | head -n 1 || true)"
if [[ -z "$BIN_FOUND" ]]; then
  echo "Error: crush binary not found in archive." >&2
  exit 1
fi

cp "$BIN_FOUND" "$WORKDIR/crush.new"
chmod 0755 "$WORKDIR/crush.new"
mv -f "$WORKDIR/crush.new" "$CRUSH_BIN"

echo "Installed $CRUSH_BIN ($(ls -lh "$CRUSH_BIN" | awk '{print $5}'))"
"$CRUSH_BIN" --version
