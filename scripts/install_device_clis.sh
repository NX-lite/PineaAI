#!/usr/bin/env bash
set -euo pipefail

# Install or probe standalone CLI binaries on MaixCAM2 (aarch64, Linux 4.19, 447 MiB RAM, 0 Swap).
# Supports --local or remote SSH via PINEA_HOST / PINEA_SSH_PASS (sshpass -e).

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT_NAME="$(basename "${BASH_SOURCE[0]}")"

PINEA_HOST="${PINEA_HOST:-${HOST:-192.0.2.10}}"
SSH_USER="${SSH_USER:-root}"
SSH_PORT="${SSH_PORT:-22}"

LOCAL_MODE=0
DO_CODEX=0
DO_AGY=0
DO_QODER=0
DO_PROBE=0
PROXY_URL=""
TARBALL_PATH=""

PINEA_BIN_DIR="/root/.pinea/bin"
CODEX_URL="https://github.com/openai/codex/releases/latest/download/codex-aarch64-unknown-linux-musl.tar.gz"
AGY_MANIFEST_URL="https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_arm64.json"
QODER_NPM_META_URL="https://registry.npmjs.org/@qoder-ai/qodercli-linux-arm64/latest"

usage() {
  cat <<'EOF'
Usage: install_device_clis.sh [options]

Selectors (at least one required):
  --codex                 Install and verify codex-aarch64-unknown-linux-musl
  --agy                   Install and probe cli_linux_arm64.tar.gz compatibility on Linux 4.19
  --qoder                 Safely probe @qoder-ai/qodercli-linux-arm64 compatibility
  --probe                 Probe device kernel/glibc/memory and any installed /root/.pinea/bin CLIs

Options:
  --local                 Run directly on MaixCAM2 without SSH wrapper
  --host <ip>             Target device IP or hostname (default: $PINEA_HOST or 192.0.2.10)
  --user <name>           SSH username (default: root)
  --port <port>           SSH port (default: 22)
  --proxy <url>           HTTP/HTTPS/ALL proxy URL for downloads
  --tarball <path>        Local tarball archive for --codex, --agy, or --qoder
  -h, --help              Show this help message

Environment:
  PINEA_HOST              Target device IP or hostname
  PINEA_SSH_PASS          Optional SSH password used via sshpass -e
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --local)
      LOCAL_MODE=1
      shift
      ;;
    --host)
      PINEA_HOST="$2"
      shift 2
      ;;
    --user)
      SSH_USER="$2"
      shift 2
      ;;
    --port)
      SSH_PORT="$2"
      shift 2
      ;;
    --proxy)
      PROXY_URL="$2"
      shift 2
      ;;
    --tarball)
      TARBALL_PATH="$2"
      shift 2
      ;;
    --codex)
      DO_CODEX=1
      shift
      ;;
    --agy)
      DO_AGY=1
      shift
      ;;
    --qoder)
      DO_QODER=1
      shift
      ;;
    --probe)
      DO_PROBE=1
      shift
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

if [[ "$DO_CODEX" -eq 0 && "$DO_AGY" -eq 0 && "$DO_QODER" -eq 0 && "$DO_PROBE" -eq 0 ]]; then
  echo "Error: select at least one action (--codex, --agy, --qoder, or --probe)." >&2
  usage >&2
  exit 2
fi

if [[ -n "$TARBALL_PATH" && $((DO_CODEX + DO_AGY + DO_QODER)) -gt 1 ]]; then
  echo "Error: --tarball can only be combined with a single CLI selector." >&2
  exit 2
fi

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
  REMOTE_STAGE="$REMOTE_BASE_TMP/pinea_clis_stage_$$"
  REMOTE_SCRIPT="$REMOTE_STAGE/$SCRIPT_NAME"

  cleanup_remote() {
    run_ssh "rm -rf '$REMOTE_STAGE'" >/dev/null 2>&1 || true
  }
  trap cleanup_remote EXIT

  run_ssh "mkdir -p '$REMOTE_STAGE'"
  run_scp "$SCRIPT_DIR/$SCRIPT_NAME" "$SSH_USER@$PINEA_HOST:$REMOTE_SCRIPT"

  REMOTE_ARGS=(--local)
  if [[ "$DO_CODEX" -eq 1 ]]; then REMOTE_ARGS+=(--codex); fi
  if [[ "$DO_AGY" -eq 1 ]]; then REMOTE_ARGS+=(--agy); fi
  if [[ "$DO_QODER" -eq 1 ]]; then REMOTE_ARGS+=(--qoder); fi
  if [[ "$DO_PROBE" -eq 1 ]]; then REMOTE_ARGS+=(--probe); fi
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
  run_ssh "chmod +x '$REMOTE_SCRIPT' && bash '$REMOTE_SCRIPT'$QUOTED_ARGS"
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

resolve_pinea_tmpdir() {
  if [[ -n "${PINEA_TMPDIR:-}" ]]; then
    mkdir -p "$PINEA_TMPDIR"
    echo "$PINEA_TMPDIR"
    return 0
  fi
  if mkdir -p /root/.pinea/.tmp 2>/dev/null && [[ -w /root/.pinea/.tmp ]]; then
    echo "/root/.pinea/.tmp"
    return 0
  fi
  local fallback="${TMPDIR:-/tmp}/pinea_tmp"
  mkdir -p "$fallback"
  echo "$fallback"
}

PINEA_TMPDIR="$(resolve_pinea_tmpdir)"
export PINEA_TMPDIR
export TMPDIR="$PINEA_TMPDIR"
export TEMP="$PINEA_TMPDIR"
export TMP="$PINEA_TMPDIR"

CLEANUP_DIRS=()
cleanup_local() {
  local d
  for d in "${CLEANUP_DIRS[@]:-}"; do
    if [[ -n "$d" ]]; then
      rm -rf "$d" || true
    fi
  done
  return 0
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

fetch_stdout() {
  local url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 --connect-timeout 15 --max-time 30 "$url"
  else
    wget -q --timeout=30 -O - "$url"
  fi
}

probe_binary_rss() {
  local bin_path="$1"
  local arg1="${2:---version}"
  local max_rss_mib="${3:-250}"

  if command -v python3 >/dev/null 2>&1; then
    python3 - "$bin_path" "$arg1" "$max_rss_mib" <<'PYEOF'
import os
import subprocess
import sys
import time

bin_path = sys.argv[1]
arg1 = sys.argv[2]
max_rss_kb = int(float(sys.argv[3]) * 1024)

def mem_avail_kb():
    try:
        with open("/proc/meminfo", "r", encoding="utf-8") as f:
            for line in f:
                if line.startswith("MemAvailable:"):
                    return int(line.split()[1])
    except OSError:
        pass
    return 0

def proc_mem(pid):
    out = {}
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as f:
            for line in f:
                for k in ("VmRSS", "VmHWM", "RssAnon", "RssFile"):
                    if line.startswith(k + ":"):
                        tok = line.split(":", 1)[1].strip().split()
                        if tok and tok[0].isdigit():
                            out[k] = int(tok[0])
    except OSError:
        pass
    return out

if mem_avail_kb() < 80 * 1024:
    print("ABORT_LOW_MEM: MemAvailable < 80 MiB before launch")
    sys.exit(2)

peaks = {"VmRSS": 0, "VmHWM": 0, "RssAnon": 0, "RssFile": 0}
aborted = ""
t0 = time.monotonic()
proc = subprocess.Popen([bin_path, arg1], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

while True:
    rc = proc.poll()
    st = proc_mem(proc.pid)
    for k in peaks:
        if st.get(k, 0) > peaks[k]:
            peaks[k] = st[k]
    if peaks["VmRSS"] > max_rss_kb:
        aborted = f"ABORT_RSS_CAP>{max_rss_kb // 1024}MiB"
        proc.kill()
        break
    avail = mem_avail_kb()
    if avail > 0 and avail < 64 * 1024:
        aborted = "ABORT_LOW_MEM<64MiB"
        proc.kill()
        break
    if rc is not None:
        break
    if time.monotonic() - t0 > 15.0:
        aborted = "TIMEOUT_15S"
        proc.kill()
        break
    time.sleep(0.02)

out, err = proc.communicate()
rc = -1 if aborted else proc.returncode
print(
    f"exit={rc} VmHWM={peaks['VmHWM']/1024:.2f}MiB RssAnon={peaks['RssAnon']/1024:.2f}MiB "
    f"VmRSS={peaks['VmRSS']/1024:.2f}MiB" + (f" ({aborted})" if aborted else "")
)
if out.strip():
    print("stdout:", out.strip().splitlines()[0])
if err.strip():
    print("stderr:", err.strip().splitlines()[0])
PYEOF
  else
    timeout 15 "$bin_path" "$arg1" 2>&1 | head -n 3 || true
  fi
}

print_ldd_status() {
  local bin_path="$1"
  if command -v ldd >/dev/null 2>&1; then
    ldd "$bin_path" 2>&1 | head -n 20 || true
  else
    echo "ldd not installed"
  fi
}

install_codex() {
  mkdir -p "$PINEA_BIN_DIR"
  local workdir archive_file
  workdir="$(mktemp -d "$PINEA_TMPDIR/pinea_codex.XXXXXX")"
  CLEANUP_DIRS+=("$workdir")
  trap cleanup_local EXIT

  if [[ -n "$TARBALL_PATH" ]]; then
    archive_file="$TARBALL_PATH"
    echo "Installing Codex CLI from local tarball: $archive_file"
  else
    archive_file="$workdir/codex.tar.gz"
    echo "Downloading Codex CLI from $CODEX_URL..."
    fetch_url "$CODEX_URL" "$archive_file"
  fi

  tar -xzf "$archive_file" -C "$workdir"
  local bin_found
  bin_found="$(find "$workdir" -type f \( -name 'codex' -o -name 'codex-aarch64-unknown-linux-musl' \) | head -n 1 || true)"
  if [[ -z "$bin_found" ]]; then
    echo "Error: codex binary not found in archive." >&2
    exit 1
  fi

  cp "$bin_found" "$workdir/codex.new"
  chmod +x "$workdir/codex.new"
  mv -f "$workdir/codex.new" "$PINEA_BIN_DIR/codex"

  echo "Installed $PINEA_BIN_DIR/codex ($(ls -lh "$PINEA_BIN_DIR/codex" | awk '{print $5}'))"
  print_ldd_status "$PINEA_BIN_DIR/codex"
  "$PINEA_BIN_DIR/codex" --version
  probe_binary_rss "$PINEA_BIN_DIR/codex" "--version" 200 || true

  local tmp_home
  tmp_home="$(mktemp -d "$PINEA_TMPDIR/pinea_codex_home.XXXXXX")"
  CLEANUP_DIRS+=("$tmp_home")
  echo "Checking codex login status with isolated CODEX_HOME..."
  CODEX_HOME="$tmp_home" "$PINEA_BIN_DIR/codex" login status || true
  rm -rf "$tmp_home"
}

probe_agy() {
  mkdir -p "$PINEA_BIN_DIR"
  local workdir archive_file expected_sha="" agy_url="" agy_ver=""
  workdir="$(mktemp -d "$PINEA_TMPDIR/pinea_agy.XXXXXX")"
  CLEANUP_DIRS+=("$workdir")
  trap cleanup_local EXIT

  if [[ -n "$TARBALL_PATH" ]]; then
    archive_file="$TARBALL_PATH"
    echo "Probing Antigravity CLI from local tarball: $archive_file"
  else
    echo "Fetching Antigravity linux_arm64 manifest..."
    local manifest_json
    manifest_json="$(fetch_stdout "$AGY_MANIFEST_URL")"
    agy_ver="$(echo "$manifest_json" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    agy_url="$(echo "$manifest_json" | sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    expected_sha="$(echo "$manifest_json" | sed -n 's/.*"sha512"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    if [[ -z "$agy_url" ]]; then
      echo "Error: failed to parse url from $AGY_MANIFEST_URL" >&2
      exit 1
    fi
    archive_file="$workdir/cli_linux_arm64.tar.gz"
    echo "Downloading Antigravity CLI $agy_ver from $agy_url..."
    fetch_url "$agy_url" "$archive_file"
    if [[ -n "$expected_sha" ]] && command -v sha512sum >/dev/null 2>&1; then
      local actual_sha
      actual_sha="$(sha512sum "$archive_file" | awk '{print $1}')"
      if [[ "$actual_sha" != "$expected_sha" ]]; then
        echo "Error: sha512 mismatch for cli_linux_arm64.tar.gz" >&2
        exit 1
      fi
      echo "sha512 verified."
    fi
  fi

  tar -xzf "$archive_file" -C "$workdir"
  local bin_found
  bin_found="$(find "$workdir" -type f \( -name 'antigravity' -o -name 'agy' \) | head -n 1 || true)"
  if [[ -z "$bin_found" ]]; then
    echo "Error: antigravity/agy binary not found in archive." >&2
    exit 1
  fi

  cp "$bin_found" "$workdir/agy.new"
  chmod +x "$workdir/agy.new"
  mv -f "$workdir/agy.new" "$PINEA_BIN_DIR/agy"

  local kernel size_hr ldd_out probe_out verdict
  kernel="$(uname -r)"
  size_hr="$(ls -lh "$PINEA_BIN_DIR/agy" | awk '{print $5}')"
  echo "=== Antigravity CLI (agy) Linux $kernel Probe ==="
  echo "Binary: $PINEA_BIN_DIR/agy (size=$size_hr)"
  ldd_out="$(print_ldd_status "$PINEA_BIN_DIR/agy")"
  echo "$ldd_out"
  probe_out="$(probe_binary_rss "$PINEA_BIN_DIR/agy" "--version" 240 || true)"
  echo "Runtime probe: $probe_out"

  verdict="COMPATIBLE"
  if echo "$ldd_out" | grep -qiE "not found|GLIBC_2\.(3[6-9]|[4-9][0-9])"; then
    verdict="INCOMPATIBLE_GLIBC"
  elif echo "$probe_out" | grep -q "exit=0"; then
    local anon_val
    anon_val="$(echo "$probe_out" | sed -n 's/.*RssAnon=\([0-9.]*\)MiB.*/\1/p')"
    if [[ -n "$anon_val" ]] && awk "BEGIN {exit !($anon_val > 150.0)}"; then
      verdict="COMPATIBLE_WITH_HIGH_RAM (${anon_val} MiB RssAnon > 150 MiB)"
    fi
  else
    verdict="INCOMPATIBLE_RUNTIME_OR_KERNEL ($kernel)"
  fi
  echo "Verdict: $verdict"
}

probe_qoder() {
  mkdir -p "$PINEA_BIN_DIR"
  local avail_kb
  avail_kb="$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo 2>/dev/null || echo 0)"
  if [[ "$avail_kb" -gt 0 && "$avail_kb" -lt 122880 ]]; then
    echo "Error: MemAvailable below 120 MiB; skipping qoder probe to protect system stability." >&2
    exit 1
  fi

  local workdir archive_file qoder_url=""
  workdir="$(mktemp -d "$PINEA_TMPDIR/pinea_qoder.XXXXXX")"
  CLEANUP_DIRS+=("$workdir")
  trap cleanup_local EXIT

  if [[ -n "$TARBALL_PATH" ]]; then
    archive_file="$TARBALL_PATH"
    echo "Probing @qoder-ai/qodercli-linux-arm64 from local tarball: $archive_file"
  else
    echo "Querying npm metadata: $QODER_NPM_META_URL..."
    local meta_json
    meta_json="$(fetch_stdout "$QODER_NPM_META_URL")"
    qoder_url="$(echo "$meta_json" | sed -n 's/.*"tarball"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    if [[ -z "$qoder_url" ]]; then
      echo "Error: failed to resolve npm tarball URL for @qoder-ai/qodercli-linux-arm64." >&2
      exit 1
    fi
    archive_file="$workdir/qoder.tgz"
    echo "Downloading $qoder_url..."
    fetch_url "$qoder_url" "$archive_file"
  fi

  tar -xzf "$archive_file" -C "$workdir"
  local bin_found
  bin_found="$(find "$workdir" -type f \( -name 'qoder' -o -name 'qodercli' \) | head -n 1 || true)"
  if [[ -z "$bin_found" ]]; then
    bin_found="$(find "$workdir" -type f -perm -111 | head -n 1 || true)"
  fi
  if [[ -z "$bin_found" ]]; then
    echo "Error: executable binary not found inside qoder archive." >&2
    exit 1
  fi

  chmod +x "$bin_found"
  echo "=== Qoder CLI Probe ==="
  echo "Candidate: $(basename "$bin_found") (size=$(ls -lh "$bin_found" | awk '{print $5}'))"
  print_ldd_status "$bin_found"
  local probe_out
  probe_out="$(probe_binary_rss "$bin_found" "--version" 220 || true)"
  echo "Runtime probe: $probe_out"

  if echo "$probe_out" | grep -q "exit=0"; then
    cp "$bin_found" "$workdir/qoder.new"
    chmod +x "$workdir/qoder.new"
    mv -f "$workdir/qoder.new" "$PINEA_BIN_DIR/qoder"
    echo "Installed $PINEA_BIN_DIR/qoder"
    echo "Verdict: LAUNCH_OK"
  else
    echo "Verdict: INCOMPATIBLE_OR_ABORTED (not installed to $PINEA_BIN_DIR/qoder)"
  fi
}

run_probe() {
  echo "=== Device System Probe ==="
  uname -a
  if command -v ldd >/dev/null 2>&1; then
    ldd --version 2>&1 | head -n 1 || true
  fi
  awk '/^(MemTotal|MemAvailable|SwapTotal):/ {printf "%s %.1f MiB\n", $1, $2/1024}' /proc/meminfo 2>/dev/null || true

  echo ""
  echo "=== Installed CLIs under $PINEA_BIN_DIR ==="
  for name in uv hermes codex agy qoder; do
    local p="$PINEA_BIN_DIR/$name"
    if [[ -x "$p" ]]; then
      echo "[$name] path=$p size=$(ls -lh "$p" | awk '{print $5}')"
      probe_binary_rss "$p" "--version" 220 || true
    else
      echo "[$name] not installed"
    fi
  done
}

if [[ "$DO_PROBE" -eq 1 ]]; then
  run_probe
fi
if [[ "$DO_CODEX" -eq 1 ]]; then
  install_codex
fi
if [[ "$DO_AGY" -eq 1 ]]; then
  probe_agy
fi
if [[ "$DO_QODER" -eq 1 ]]; then
  probe_qoder
fi
exit 0
