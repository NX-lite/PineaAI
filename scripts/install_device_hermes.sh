#!/usr/bin/env bash
set -euo pipefail

# Install and benchmark official NousResearch/hermes-agent on MaixCAM2 (aarch64, 447 MiB RAM, 0 Swap).
# Supports --local (on-device execution) or remote SSH via PINEA_HOST / PINEA_SSH_PASS (sshpass -e).

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT_NAME="$(basename "${BASH_SOURCE[0]}")"

PINEA_HOST="${PINEA_HOST:-${HOST:-192.0.2.10}}"
SSH_USER="${SSH_USER:-root}"
SSH_PORT="${SSH_PORT:-22}"

LOCAL_MODE=0
DO_INSTALL=0
DO_BENCH=0
PROXY_URL=""
TARBALL_PATH=""
BENCH_MODE="auto"
BENCH_LIMIT_MIB="150"

PINEA_BIN_DIR="/root/.pinea/bin"
HERMES_ROOT="/root/.pinea/hermes"
HERMES_SRC="$HERMES_ROOT/src"
HERMES_VENV="$HERMES_ROOT/venv"
HERMES_PYTHON_DIR="$HERMES_ROOT/python"
HERMES_UV_CACHE="$HERMES_ROOT/uv-cache"
UV_BIN="$PINEA_BIN_DIR/uv"
HERMES_BIN="$PINEA_BIN_DIR/hermes"

UV_TARBALL_URL="https://github.com/astral-sh/uv/releases/latest/download/uv-aarch64-unknown-linux-gnu.tar.gz"
HERMES_LATEST_URL="https://github.com/NousResearch/hermes-agent/releases/latest"
HERMES_MAIN_TARBALL="https://github.com/NousResearch/hermes-agent/archive/refs/heads/main.tar.gz"

usage() {
  cat <<'EOF'
Usage: install_device_hermes.sh [options]

Options:
  --local                 Run directly on MaixCAM2 without SSH wrapper
  --host <ip>             Target device IP or hostname (default: $PINEA_HOST or 192.0.2.10)
  --user <name>           SSH username (default: root)
  --port <port>           SSH port (default: 22)
  --proxy <url>           HTTP/HTTPS/ALL proxy URL for downloads and verification
  --tarball <path>        Use local NousResearch/hermes-agent source archive (.tar.gz)
  --install               Install or update Hermes Agent (default if --bench is omitted)
  --bench                 Run 20ms /proc RSS/RssAnon memory benchmark on device
  --bench-mode <mode>     Benchmark mode: auto | live | dry-run (default: auto)
  --limit-mib <num>       Peak RssAnon/VmHWM threshold in MiB (default: 150)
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
    --install)
      DO_INSTALL=1
      shift
      ;;
    --bench)
      DO_BENCH=1
      shift
      ;;
    --bench-mode)
      BENCH_MODE="$2"
      shift 2
      ;;
    --limit-mib)
      BENCH_LIMIT_MIB="$2"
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

if [[ "$DO_INSTALL" -eq 0 && "$DO_BENCH" -eq 0 ]]; then
  DO_INSTALL=1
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
  REMOTE_STAGE="$REMOTE_BASE_TMP/pinea_hermes_stage_$$"
  REMOTE_SCRIPT="$REMOTE_STAGE/$SCRIPT_NAME"
  REMOTE_TARBALL=""

  cleanup_remote() {
    run_ssh "rm -rf '$REMOTE_STAGE'" >/dev/null 2>&1 || true
  }
  trap cleanup_remote EXIT

  run_ssh "mkdir -p '$REMOTE_STAGE'"
  run_scp "$SCRIPT_DIR/$SCRIPT_NAME" "$SSH_USER@$PINEA_HOST:$REMOTE_SCRIPT"

  REMOTE_ARGS=(--local --bench-mode "$BENCH_MODE" --limit-mib "$BENCH_LIMIT_MIB")
  if [[ "$DO_INSTALL" -eq 1 ]]; then
    REMOTE_ARGS+=(--install)
  fi
  if [[ "$DO_BENCH" -eq 1 ]]; then
    REMOTE_ARGS+=(--bench)
  fi
  if [[ -n "$PROXY_URL" ]]; then
    REMOTE_ARGS+=(--proxy "$PROXY_URL")
  fi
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

# Limit uv concurrency and keep temp/cache on eMMC to avoid 224 MiB tmpfs / OOM spikes.
export UV_CONCURRENT_DOWNLOADS=2
export UV_CONCURRENT_INSTALLS=1
export UV_CONCURRENT_BUILDS=1
export UV_PYTHON_INSTALL_DIR="$HERMES_PYTHON_DIR"
export UV_CACHE_DIR="$HERMES_UV_CACHE"
export UV_TEMP_DIR="$PINEA_TMPDIR/uv-tmp"
mkdir -p "$UV_TEMP_DIR"

CLEANUP_DIRS=("$UV_TEMP_DIR")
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

fetch_file() {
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

install_uv() {
  if [[ -x "$UV_BIN" ]]; then
    echo "Using existing uv: $("$UV_BIN" --version 2>/dev/null || echo "$UV_BIN")"
    return 0
  fi

  local arch
  arch="$(uname -m)"
  if [[ "$arch" != "aarch64" && "$arch" != "arm64" ]]; then
    echo "Warning: expected aarch64 host, detected $arch; fetching $UV_TARBALL_URL anyway." >&2
  fi

  local workdir
  workdir="$(mktemp -d "$PINEA_TMPDIR/pinea_uv.XXXXXX")"
  CLEANUP_DIRS+=("$workdir")
  trap cleanup_local EXIT

  echo "Downloading uv (aarch64-unknown-linux-gnu)..."
  fetch_file "$UV_TARBALL_URL" "$workdir/uv.tar.gz"
  tar -xzf "$workdir/uv.tar.gz" -C "$workdir"

  local found_uv
  found_uv="$(find "$workdir" -type f -name uv | head -n 1 || true)"
  if [[ -z "$found_uv" ]]; then
    echo "Error: uv binary missing from downloaded archive." >&2
    exit 1
  fi

  mkdir -p "$PINEA_BIN_DIR"
  cp "$found_uv" "$workdir/uv.new"
  chmod +x "$workdir/uv.new"
  mv -f "$workdir/uv.new" "$UV_BIN"

  local found_uvx
  found_uvx="$(find "$workdir" -type f -name uvx | head -n 1 || true)"
  if [[ -n "$found_uvx" ]]; then
    cp "$found_uvx" "$workdir/uvx.new"
    chmod +x "$workdir/uvx.new"
    mv -f "$workdir/uvx.new" "$PINEA_BIN_DIR/uvx"
  fi
  echo "Installed uv: $("$UV_BIN" --version)"
}

resolve_hermes_tarball_url() {
  local location=""
  if command -v curl >/dev/null 2>&1; then
    location="$(curl -fsSI --connect-timeout 10 --max-time 20 "$HERMES_LATEST_URL" 2>/dev/null \
      | tr -d '\r' | awk 'tolower($1)=="location:" {print $2}' | tail -n 1 || true)"
  fi
  local tag=""
  if [[ "$location" == */releases/tag/* ]]; then
    tag="${location##*/releases/tag/}"
  fi
  if [[ -n "$tag" ]]; then
    echo "https://github.com/NousResearch/hermes-agent/archive/refs/tags/${tag}.tar.gz"
  else
    echo "$HERMES_MAIN_TARBALL"
  fi
}

install_hermes() {
  mkdir -p "$PINEA_BIN_DIR" "$HERMES_ROOT" "$HERMES_PYTHON_DIR" "$HERMES_UV_CACHE"
  install_uv

  echo "Installing CPython 3.14 via uv..."
  "$UV_BIN" python install 3.14

  local workdir archive_file
  workdir="$(mktemp -d "$PINEA_TMPDIR/pinea_hermes_dl.XXXXXX")"
  CLEANUP_DIRS+=("$workdir")
  trap cleanup_local EXIT

  if [[ -n "$TARBALL_PATH" ]]; then
    if [[ ! -f "$TARBALL_PATH" ]]; then
      echo "Error: tarball not found: $TARBALL_PATH" >&2
      exit 1
    fi
    archive_file="$TARBALL_PATH"
    echo "Using local Hermes archive: $archive_file"
  else
    local src_url
    src_url="$(resolve_hermes_tarball_url)"
    archive_file="$workdir/hermes-agent.tar.gz"
    echo "Downloading NousResearch/hermes-agent from $src_url..."
    if ! fetch_file "$src_url" "$archive_file"; then
      if [[ "$src_url" != "$HERMES_MAIN_TARBALL" ]]; then
        echo "Tag archive fetch failed, falling back to $HERMES_MAIN_TARBALL..."
        fetch_file "$HERMES_MAIN_TARBALL" "$archive_file"
      else
        echo "Error: failed to download NousResearch/hermes-agent archive." >&2
        exit 1
      fi
    fi
  fi

  local unpack_dir="$workdir/src"
  mkdir -p "$unpack_dir"
  tar -xzf "$archive_file" --strip-components=1 -C "$unpack_dir"
  if [[ ! -f "$unpack_dir/pyproject.toml" ]]; then
    echo "Error: unpacked archive missing pyproject.toml." >&2
    exit 1
  fi

  rm -rf "$HERMES_SRC"
  mv "$unpack_dir" "$HERMES_SRC"

  echo "Creating Python 3.14 virtual environment at $HERMES_VENV..."
  "$UV_BIN" venv --python 3.14 --clear "$HERMES_VENV"

  echo "Installing hermes-agent core package (editable, excluding browser/computer-use extras)..."
  "$UV_BIN" pip install --python "$HERMES_VENV/bin/python" -e "$HERMES_SRC"

  # Reclaim uv download cache on embedded eMMC after installation.
  "$UV_BIN" cache clean >/dev/null 2>&1 || rm -rf "$HERMES_UV_CACHE"

  local wrapper_tmp="$workdir/hermes.wrapper"
  cat >"$wrapper_tmp" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
export HERMES_HOME="${HERMES_HOME:-$HOME/.hermes}"
export PATH="/root/.pinea/hermes/venv/bin:/root/.pinea/bin:$PATH"
if mkdir -p /root/.pinea/.tmp 2>/dev/null && [[ -w /root/.pinea/.tmp ]]; then
  export TMPDIR="${TMPDIR:-/root/.pinea/.tmp}"
  export UV_TEMP_DIR="${UV_TEMP_DIR:-/root/.pinea/.tmp/uv-tmp}"
  export UV_CACHE_DIR="${UV_CACHE_DIR:-/root/.pinea/hermes/uv-cache}"
fi
if [[ -x /root/.pinea/hermes/venv/bin/hermes ]]; then
  exec /root/.pinea/hermes/venv/bin/hermes "$@"
fi
exec /root/.pinea/hermes/venv/bin/python -m hermes_cli.main "$@"
EOF
  chmod +x "$wrapper_tmp"
  mv -f "$wrapper_tmp" "$HERMES_BIN"

  install_google_plugin "$workdir"

  echo "Enabling official google plugin..."
  if "$HERMES_BIN" plugins enable google >/dev/null 2>&1; then
    echo "google plugin enabled."
  else
    echo "google plugin enable skipped or already built in; verifying CLI..."
  fi

  echo "Verifying hermes CLI:"
  "$HERMES_BIN" --version
  "$HERMES_BIN" auth --help >/dev/null
  echo "hermes auth --help: OK"
}

install_google_plugin() {
  local workdir="$1"
  local catalog_file="$HERMES_SRC/plugin-catalog/google.yaml"
  local target_dir="$HERMES_SRC/plugins/model-providers/google"

  if [[ -d "$target_dir" ]] && [[ -n "$(ls -A "$target_dir" 2>/dev/null || true)" ]]; then
    echo "google plugin already present at $target_dir."
    return 0
  fi

  local plugin_spec
  plugin_spec="$("$HERMES_VENV/bin/python" - "$catalog_file" <<'PYEOF'
import os
import sys

catalog_path = sys.argv[1]
repo = "NousResearch/hermes-official-plugins"
sha = "035163ebd1e1163f5ae3bb9a4510781372ace7ca"
subdir = "google"

if os.path.isfile(catalog_path):
    try:
        from ruamel.yaml import YAML
        data = YAML(typ="safe").load(open(catalog_path, "r", encoding="utf-8")) or {}
        if isinstance(data, dict):
            repo = str(data.get("repo") or data.get("repository") or repo).strip()
            sha = str(data.get("sha") or data.get("commit") or data.get("ref") or sha).strip()
            subdir = str(data.get("subdir") or data.get("path") or subdir).strip()
    except Exception:
        with open(catalog_path, "r", encoding="utf-8") as f:
            for line in f:
                s = line.strip()
                if ":" not in s or s.startswith("#"):
                    continue
                k, v = s.split(":", 1)
                k = k.strip()
                v = v.strip().strip("'\"")
                if k in ("repo", "repository") and v:
                    repo = v
                elif k in ("sha", "commit", "ref") and v:
                    sha = v
                elif k in ("subdir", "path") and v:
                    subdir = v

for prefix in ("https://github.com/", "http://github.com/"):
    if repo.startswith(prefix):
        repo = repo[len(prefix):]
if repo.endswith(".git"):
    repo = repo[:-4]
repo = repo.strip("/")
subdir = subdir.strip("/") or "google"
print(f"{repo}\t{sha}\t{subdir}")
PYEOF
)"

  local plugin_repo plugin_sha plugin_subdir
  IFS=$'\t' read -r plugin_repo plugin_sha plugin_subdir <<<"$plugin_spec"
  local plugin_url="https://github.com/${plugin_repo}/archive/${plugin_sha}.tar.gz"
  local plugin_tgz="$workdir/google-plugin.tar.gz"
  local plugin_extract="$workdir/google-plugin-src"

  echo "Installing official google plugin without git from $plugin_url (subdir: $plugin_subdir)..."
  if ! fetch_file "$plugin_url" "$plugin_tgz"; then
    echo "Warning: failed to download google plugin from $plugin_url" >&2
    return 0
  fi

  mkdir -p "$plugin_extract"
  tar -xzf "$plugin_tgz" --strip-components=1 -C "$plugin_extract"

  local src_subdir="$plugin_extract/$plugin_subdir"
  if [[ ! -d "$src_subdir" ]]; then
    src_subdir="$(find "$plugin_extract" -maxdepth 3 -type d -name google | head -n 1 || true)"
  fi
  if [[ -z "$src_subdir" || ! -d "$src_subdir" ]]; then
    echo "Warning: subdir '$plugin_subdir' not found inside google plugin archive." >&2
    return 0
  fi

  mkdir -p "$(dirname "$target_dir")"
  rm -rf "$target_dir"
  cp -R "$src_subdir" "$target_dir"
  echo "Installed google plugin to $target_dir"
}

bench_hermes() {
  if [[ ! -x "$HERMES_BIN" ]]; then
    echo "Error: $HERMES_BIN not found. Run without --bench first to install Hermes." >&2
    exit 1
  fi

  local py_bin="$HERMES_VENV/bin/python"
  if [[ ! -x "$py_bin" ]]; then
    py_bin="$(command -v python3)"
  fi

  "$py_bin" - "$HERMES_BIN" "$HERMES_VENV/bin/python" "$BENCH_MODE" "$BENCH_LIMIT_MIB" <<'PYEOF'
import os
import subprocess
import sys
import time

hermes_bin = sys.argv[1]
venv_py = sys.argv[2]
requested_mode = sys.argv[3]
limit_mib = float(sys.argv[4])

def read_meminfo():
    out = {}
    try:
        with open("/proc/meminfo", "r", encoding="utf-8") as f:
            for line in f:
                parts = line.split(":", 1)
                if len(parts) != 2:
                    continue
                val = parts[1].strip().split()[0]
                if val.isdigit():
                    out[parts[0]] = int(val)
    except OSError:
        pass
    return out

def read_proc_status(pid):
    vals = {}
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as f:
            for line in f:
                for key in ("VmRSS", "VmHWM", "RssAnon", "RssFile"):
                    if line.startswith(key + ":"):
                        toks = line.split(":", 1)[1].strip().split()
                        if toks and toks[0].isdigit():
                            vals[key] = int(toks[0])
    except OSError:
        pass
    return vals

def collect_tree_pids(root_pid):
    pids = [root_pid]
    try:
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            pid = int(entry)
            if pid == root_pid:
                continue
            try:
                with open(f"/proc/{pid}/stat", "r", encoding="utf-8") as f:
                    raw = f.read()
                rparen = raw.rfind(")")
                if rparen != -1:
                    fields = raw[rparen + 2 :].split()
                    if len(fields) >= 2 and int(fields[1]) == root_pid:
                        pids.append(pid)
            except OSError:
                continue
    except OSError:
        pass
    return pids

def has_auth():
    for env_key in ("GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY"):
        if os.environ.get(env_key, "").strip():
            return True
    hermes_home = os.environ.get("HERMES_HOME") or os.path.join(os.path.expanduser("~"), ".hermes")
    for name in ("auth.json", "credentials.json", ".env"):
        p = os.path.join(hermes_home, name)
        if os.path.isfile(p) and os.path.getsize(p) > 2:
            return True
    return False

def sample_command(cmd, timeout_s):
    base_mem = read_meminfo()
    base_avail_kb = base_mem.get("MemAvailable", 0)
    min_avail_kb = base_avail_kb if base_avail_kb > 0 else 0
    peaks = {"VmRSS": 0, "VmHWM": 0, "RssAnon": 0, "RssFile": 0}

    t0 = time.monotonic()
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    timed_out = False

    while True:
        ret = proc.poll()
        snap = {"VmRSS": 0, "VmHWM": 0, "RssAnon": 0, "RssFile": 0}
        for pid in collect_tree_pids(proc.pid):
            st = read_proc_status(pid)
            for k in snap:
                snap[k] += st.get(k, 0)
        for k in peaks:
            if snap[k] > peaks[k]:
                peaks[k] = snap[k]

        mem = read_meminfo()
        avail = mem.get("MemAvailable", 0)
        if avail > 0 and (min_avail_kb == 0 or avail < min_avail_kb):
            min_avail_kb = avail

        if ret is not None:
            break
        if time.monotonic() - t0 > timeout_s:
            timed_out = True
            proc.kill()
            break
        time.sleep(0.02)

    stdout, stderr = proc.communicate()
    elapsed = time.monotonic() - t0
    return {
        "exit_code": -1 if timed_out else proc.returncode,
        "timed_out": timed_out,
        "elapsed_s": elapsed,
        "total_kb": base_mem.get("MemTotal", 0),
        "swap_kb": base_mem.get("SwapTotal", 0),
        "base_avail_kb": base_avail_kb,
        "min_avail_kb": min_avail_kb,
        "peaks_kb": peaks,
        "stdout": (stdout or "").strip(),
        "stderr": (stderr or "").strip(),
    }

authenticated = has_auth()
if requested_mode == "live":
    run_mode = "REAL_TURN"
elif requested_mode == "dry-run":
    run_mode = "UNAUTH_DRY_RUN"
else:
    run_mode = "REAL_TURN" if authenticated else "UNAUTH_DRY_RUN"

chat_cmd = [hermes_bin, "chat", "-q", "reply OK", "--format", "stream-json", "--safe-mode"]
probe_code = (
    "import importlib, sys; "
    "mods = ['hermes_cli', 'openai', 'httpx', 'pydantic', 'cryptography', 'ruamel.yaml', 'prompt_toolkit', 'jinja2']; "
    "loaded = []; "
    "\nfor m in mods:\n"
    "    try:\n"
    "        importlib.import_module(m); loaded.append(m)\n"
    "    except Exception:\n"
    "        pass\n"
    "print('loaded:' + ','.join(loaded))"
)
probe_cmd = [venv_py, "-c", probe_code]

if run_mode == "REAL_TURN":
    res = sample_command(chat_cmd, timeout_s=90.0)
else:
    chat_res = sample_command(chat_cmd, timeout_s=20.0)
    probe_res = sample_command(probe_cmd, timeout_s=20.0)
    # Keep the higher footprint between unauth chat attempt and core runtime import probe.
    if probe_res["peaks_kb"]["RssAnon"] >= chat_res["peaks_kb"]["RssAnon"]:
        res = probe_res
    else:
        res = chat_res
    res["note"] = f"chat_exit={chat_res['exit_code']}, probe_exit={probe_res['exit_code']}"

def kb_to_mib(kb):
    return kb / 1024.0

peak_anon_mib = kb_to_mib(res["peaks_kb"]["RssAnon"])
peak_hwm_mib = kb_to_mib(res["peaks_kb"]["VmHWM"])
peak_rss_mib = kb_to_mib(res["peaks_kb"]["VmRSS"])
peak_file_mib = kb_to_mib(res["peaks_kb"]["RssFile"])
within_budget = (peak_anon_mib <= limit_mib) and (peak_hwm_mib <= limit_mib)

print("=== Hermes Device Memory Benchmark ===")
print(f"{'Metric':<24} | {'Value':<24}")
print("-" * 51)
print(f"{'Mode':<24} | {run_mode:<24}")
print(f"{'Exit Code':<24} | {res['exit_code']:<24}")
print(f"{'Duration (s)':<24} | {res['elapsed_s']:<24.2f}")
print(f"{'MemTotal (MiB)':<24} | {kb_to_mib(res['total_kb']):<24.1f}")
print(f"{'SwapTotal (MiB)':<24} | {kb_to_mib(res['swap_kb']):<24.1f}")
print(f"{'Baseline MemAvail (MiB)':<24} | {kb_to_mib(res['base_avail_kb']):<24.1f}")
print(f"{'Min MemAvail (MiB)':<24} | {kb_to_mib(res['min_avail_kb']):<24.1f}")
print(f"{'Peak VmRSS (MiB)':<24} | {peak_rss_mib:<24.2f}")
print(f"{'Peak VmHWM (MiB)':<24} | {peak_hwm_mib:<24.2f}")
print(f"{'Peak RssAnon (MiB)':<24} | {peak_anon_mib:<24.2f}")
print(f"{'Peak RssFile (MiB)':<24} | {peak_file_mib:<24.2f}")
print(f"{'Budget <= ' + str(int(limit_mib)) + ' MiB':<24} | {'PASS' if within_budget else 'FAIL':<24}")
if "note" in res:
    print(f"{'Detail':<24} | {res['note']:<24}")

if not within_budget:
    sys.exit(1)
PYEOF
}

if [[ "$DO_INSTALL" -eq 1 ]]; then
  install_hermes
fi

if [[ "$DO_BENCH" -eq 1 ]]; then
  bench_hermes
fi
