#!/usr/bin/env bash
set -euo pipefail

# Deploy device-app + pinea-gud (Architecture B, default/--arch-b) or legacy bundle (--legacy)
# to MaixCAM2 (/maixapp/apps/pinea_agent/).
# Requires explicit target host via --host <ip> or HOST=<ip> (no silent production IP default).
# Authentication uses SSH keys or PINEA_SSH_PASS (never hardcoded credentials).
# Never modifies /boot/configs during deployment.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
DEVICE_APP_DIR="$REPO_ROOT/device-app"
DIST_GUD_BIN="$REPO_ROOT/dist/pinea-gud-arm64"
DIST_LEGACY_CORE_BIN="$REPO_ROOT/dist/pinea-core-arm64"

HOST="${HOST:-}"
SSH_USER="${SSH_USER:-root}"
SSH_PORT="${SSH_PORT:-22}"
REMOTE_APP_DIR="${REMOTE_APP_DIR:-/maixapp/apps/pinea_agent}"
ARCH_MODE="b"
SKIP_BUILD=0
VERIFY_HEADLESS=0
RESTART_LAUNCHER=1
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: deploy.sh --host <ip> [options]

Options:
  --host <ip>            Target device IP or hostname (required unless HOST env is set)
  --user <user>          SSH username (default: $SSH_USER or root)
  --port <port>          SSH port (default: $SSH_PORT or 22)
  --arch-b               Deploy Architecture B bundle: device-app + pinea-gud ONLY (default)
  --legacy               Deploy legacy bundle including pinea-core (deprecated)
  --skip-build           Skip building ARM64 Go binaries before staging
  --verify-headless      Start temporary headless smoke check on device and stop it
  --no-restart-launcher  Skip restarting the device launcher service after updating app.info
  --dry-run              Print planned build/stage/deploy actions without running SSH/SCP
  -h, --help             Show this help message

Environment:
  HOST                   Target device IP or hostname (explicitly required).
  PINEA_SSH_PASS         Optional SSH password used via sshpass when key auth is unavailable.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host)
      if [[ $# -lt 2 ]]; then
        echo "Error: --host requires an argument" >&2
        exit 2
      fi
      HOST="$2"
      shift 2
      ;;
    --user)
      if [[ $# -lt 2 ]]; then
        echo "Error: --user requires an argument" >&2
        exit 2
      fi
      SSH_USER="$2"
      shift 2
      ;;
    --port)
      if [[ $# -lt 2 ]]; then
        echo "Error: --port requires an argument" >&2
        exit 2
      fi
      SSH_PORT="$2"
      shift 2
      ;;
    --arch-b)
      ARCH_MODE="b"
      shift
      ;;
    --legacy)
      ARCH_MODE="legacy"
      shift
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    --verify-headless)
      VERIFY_HEADLESS=1
      shift
      ;;
    --no-restart-launcher)
      RESTART_LAUNCHER=0
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      if [[ "$1" != -* && -z "$HOST" ]]; then
        HOST="$1"
        shift
      else
        echo "Unknown option: $1" >&2
        usage >&2
        exit 2
      fi
      ;;
  esac
done

if [[ -z "$HOST" ]]; then
  echo "Error: explicit target host is required (--host <ip> or HOST=<ip>)." >&2
  usage >&2
  exit 2
fi

if [[ "$DRY_RUN" -eq 1 ]]; then
  echo "[dry-run] arch_mode=$ARCH_MODE target=$SSH_USER@$HOST:$SSH_PORT remote_dir=$REMOTE_APP_DIR"
  if [[ "$ARCH_MODE" == "b" ]]; then
    echo "[dry-run] build_target=build-b-arm64 bundle=device-app + pinea-gud (excluding pinea-core)"
    echo "[dry-run] smoke_check=gateway :8080/api/v1/status (no --core-bin, no :4096/health)"
  else
    echo "[dry-run] build_target=build-all-arm64-legacy bundle=device-app + pinea-gud + pinea-core"
    echo "[dry-run] smoke_check=gateway :8080/api/v1/status + legacy core :4096/health"
  fi
  exit 0
fi

SSH_OPTS=(-o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -p "$SSH_PORT")
SCP_OPTS=(-o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -P "$SSH_PORT")

run_ssh() {
  if [[ -n "${PINEA_SSH_PASS:-}" ]]; then
    if ! command -v sshpass >/dev/null 2>&1; then
      echo "Error: PINEA_SSH_PASS is set but sshpass is not installed." >&2
      exit 1
    fi
    SSHPASS="$PINEA_SSH_PASS" sshpass -e ssh "${SSH_OPTS[@]}" "$SSH_USER@$HOST" "$@"
  else
    ssh -o BatchMode=yes "${SSH_OPTS[@]}" "$SSH_USER@$HOST" "$@"
  fi
}

run_scp() {
  if [[ -n "${PINEA_SSH_PASS:-}" ]]; then
    SSHPASS="$PINEA_SSH_PASS" sshpass -e scp "${SCP_OPTS[@]}" "$@"
  else
    scp -o BatchMode=yes "${SCP_OPTS[@]}" "$@"
  fi
}

if [[ "$SKIP_BUILD" -eq 0 ]]; then
  if [[ "$ARCH_MODE" == "b" ]]; then
    echo "Building Architecture B binary (pinea-gud-arm64)..."
    make -C "$REPO_ROOT" build-b-arm64
  else
    echo "Building legacy binaries (pinea-core-arm64 and pinea-gud-arm64)..."
    make -C "$REPO_ROOT" build-all-arm64-legacy
  fi
fi

if [[ ! -f "$DIST_GUD_BIN" ]]; then
  echo "Error: missing binary $DIST_GUD_BIN" >&2
  exit 1
fi
if [[ "$ARCH_MODE" == "legacy" && ! -f "$DIST_LEGACY_CORE_BIN" ]]; then
  echo "Error: missing legacy binary $DIST_LEGACY_CORE_BIN" >&2
  exit 1
fi

echo "Staging deployment bundle (arch=$ARCH_MODE)..."
STAGE_DIR="$(mktemp -d /tmp/pinea_deploy.XXXXXX)"
trap 'rm -rf "$STAGE_DIR"' EXIT

cp "$DEVICE_APP_DIR/app.yaml" "$STAGE_DIR/"
cp "$DEVICE_APP_DIR/icon.png" "$STAGE_DIR/"
cp "$DEVICE_APP_DIR/main.py" "$STAGE_DIR/"
cp -R "$DEVICE_APP_DIR/pinea_hw" "$STAGE_DIR/"
cp -R "$DEVICE_APP_DIR/scripts" "$STAGE_DIR/"
cp "$DIST_GUD_BIN" "$STAGE_DIR/pinea-gud"
chmod +x "$STAGE_DIR/pinea-gud" "$STAGE_DIR/scripts/"*.sh

if [[ "$ARCH_MODE" == "legacy" ]]; then
  cp "$DIST_LEGACY_CORE_BIN" "$STAGE_DIR/pinea-core"
  chmod +x "$STAGE_DIR/pinea-core"
fi

if [[ -f "$REPO_ROOT/configs/pinea-agent.example.yaml" ]]; then
  mkdir -p "$STAGE_DIR/configs"
  cp "$REPO_ROOT/configs/pinea-agent.example.yaml" "$STAGE_DIR/configs/"
fi

# Strip python caches and macOS AppleDouble files from staging bundle.
find "$STAGE_DIR" -name '__pycache__' -type d -exec rm -rf {} +
find "$STAGE_DIR" -name '._*' -delete

echo "Uploading to $SSH_USER@$HOST:$REMOTE_APP_DIR ..."
run_ssh "mkdir -p '$REMOTE_APP_DIR' /root/.pinea/data"
if command -v tar >/dev/null 2>&1; then
  BUNDLE_TGZ="$STAGE_DIR/bundle.tgz"
  COPYFILE_DISABLE=1 tar -C "$STAGE_DIR" --exclude="bundle.tgz" -czf "$BUNDLE_TGZ" .
  REMOTE_TGZ="/tmp/pinea_deploy_bundle_$$.tgz"
  run_scp "$BUNDLE_TGZ" "$SSH_USER@$HOST:$REMOTE_TGZ"
  run_ssh "tar -C '$REMOTE_APP_DIR' -xzf '$REMOTE_TGZ' && rm -f '$REMOTE_TGZ'"
else
  run_scp -r "$STAGE_DIR/"* "$SSH_USER@$HOST:$REMOTE_APP_DIR/"
fi

echo "Verifying remote binaries and Python imports..."
if [[ "$ARCH_MODE" == "b" ]]; then
  run_ssh "
    set -e
    cd '$REMOTE_APP_DIR'
    find '$REMOTE_APP_DIR' -name '._*' -delete
    rm -f '$REMOTE_APP_DIR/pinea-core'
    chown -R root:root '$REMOTE_APP_DIR'
    chmod -R a+rX '$REMOTE_APP_DIR'
    chmod +x '$REMOTE_APP_DIR/pinea-gud' '$REMOTE_APP_DIR/scripts/'*.sh
    ./pinea-gud --help >/dev/null 2>&1 || true
    python3 -c 'import pinea_hw; print(\"pinea_hw import ok\")'
    if [ ! -f /root/.pinea/pinea-agent.yaml ] && [ -f '$REMOTE_APP_DIR/configs/pinea-agent.example.yaml' ]; then
      cp '$REMOTE_APP_DIR/configs/pinea-agent.example.yaml' /root/.pinea/pinea-agent.yaml
    fi
    if [ -f /maixapp/apps/gen_app_info.py ]; then
      python3 /maixapp/apps/gen_app_info.py /maixapp/apps && sync
    fi
    if [ '$RESTART_LAUNCHER' -eq 1 ]; then
      systemctl restart launcher || true
    fi
    echo '--- Device memory ---'
    free -m
  "
else
  run_ssh "
    set -e
    cd '$REMOTE_APP_DIR'
    find '$REMOTE_APP_DIR' -name '._*' -delete
    chown -R root:root '$REMOTE_APP_DIR'
    chmod -R a+rX '$REMOTE_APP_DIR'
    chmod +x '$REMOTE_APP_DIR/pinea-core' '$REMOTE_APP_DIR/pinea-gud' '$REMOTE_APP_DIR/scripts/'*.sh
    ./pinea-core --help >/dev/null 2>&1 || true
    ./pinea-gud --help >/dev/null 2>&1 || true
    python3 -c 'import pinea_hw; print(\"pinea_hw import ok\")'
    if [ ! -f /root/.pinea/pinea-agent.yaml ] && [ -f '$REMOTE_APP_DIR/configs/pinea-agent.example.yaml' ]; then
      cp '$REMOTE_APP_DIR/configs/pinea-agent.example.yaml' /root/.pinea/pinea-agent.yaml
    fi
    if [ -f /maixapp/apps/gen_app_info.py ]; then
      python3 /maixapp/apps/gen_app_info.py /maixapp/apps && sync
    fi
    if [ '$RESTART_LAUNCHER' -eq 1 ]; then
      systemctl restart launcher || true
    fi
    echo '--- Device memory ---'
    free -m
  "
fi

if [[ "$VERIFY_HEADLESS" -eq 1 ]]; then
  echo "Running temporary headless smoke check (arch=$ARCH_MODE)..."
  if [[ "$ARCH_MODE" == "b" ]]; then
    run_ssh "
      set -e
      cd '$REMOTE_APP_DIR'
      python3 main.py --headless >/tmp/pinea_smoke.log 2>&1 &
      PID=\$!
      trap 'kill \$PID 2>/dev/null || true; wait \$PID 2>/dev/null || true' EXIT
      for i in \$(seq 1 20); do
        if curl -sf http://127.0.0.1:8080/api/v1/status >/dev/null; then
          break
        fi
        sleep 0.5
      done
      echo 'Gateway /api/v1/status:'
      curl -sf http://127.0.0.1:8080/api/v1/status
      echo
      ps -o pid,rss,comm -p \$PID || true
    "
  else
    run_ssh "
      set -e
      cd '$REMOTE_APP_DIR'
      python3 main.py --headless --core-bin '$REMOTE_APP_DIR/pinea-core' >/tmp/pinea_smoke.log 2>&1 &
      PID=\$!
      trap 'kill \$PID 2>/dev/null || true; wait \$PID 2>/dev/null || true' EXIT
      for i in \$(seq 1 20); do
        if curl -sf http://127.0.0.1:4096/health >/dev/null && curl -sf http://127.0.0.1:8080/api/v1/status >/dev/null; then
          break
        fi
        sleep 0.5
      done
      echo 'Core /health:'
      curl -sf http://127.0.0.1:4096/health
      echo
      echo 'Gateway /api/v1/status:'
      curl -sf http://127.0.0.1:8080/api/v1/status
      echo
      ps -o pid,rss,comm -p \$PID || true
      ps -o pid,rss,comm | grep pinea-core || true
    "
  fi
fi

echo "Deployment to $HOST:$REMOTE_APP_DIR complete."
