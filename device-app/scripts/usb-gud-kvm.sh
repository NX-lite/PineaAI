#!/usr/bin/env bash
set -euo pipefail

# Standalone ConfigFS + FunctionFS setup for MaixCAM2 GUD KVM mode (0x1d50:0x614d).
# Does NOT modify /opt/scripts/usb-gadget.sh.
#
# Endpoint budget on DWC3 (7 IN / 7 OUT max):
#   hid.GS0  : 1 IN, 1 OUT  (keyboard, 8-byte boot report)
#   hid.GS1  : 1 IN, 1 OUT  (mouse, 4-byte relative report)
#   hid.GS2  : 1 IN, 1 OUT  (touchpad, 6-byte absolute report)
#   ffs.gud  : 0 IN, 1 OUT  (USB Display EP0 control + bulk OUT frame endpoint)
#   Total    : 3 IN / 4 OUT (no NCM/RNDIS virtual NIC)

CONFIGFS_ROOT="${CONFIGFS_ROOT:-/sys/kernel/config}"
GADGET_NAME="${GADGET_NAME:-g_pinea_gud}"
GADGET_DIR="${GADGET_DIR:-${CONFIGFS_ROOT}/usb_gadget/${GADGET_NAME}}"
FFS_DIR="${FFS_DIR:-/dev/usb-ffs/gud}"
PINEA_GUD_BIN="${PINEA_GUD_BIN:-/maixapp/apps/pinea_agent/pinea-gud}"
PINEA_GUD_LISTEN="${PINEA_GUD_LISTEN:-127.0.0.1:4097}"
PINEA_GUD_PROTOCOL="${PINEA_GUD_PROTOCOL:-auto}"
PINEA_GUD_PID_FILE="${PINEA_GUD_PID_FILE:-/run/pinea-gud.pid}"
PINEA_GUD_LOG="${PINEA_GUD_LOG:-/tmp/pinea-gud.log}"
USB_VID="${USB_VID:-0x1d50}"
USB_PID="${USB_PID:-0x614d}"

DRY_RUN=0
ACTION=""

usage() {
  cat <<'EOF'
Usage: usb-gud-kvm.sh [--dry-run] [start|stop|status]

Sets up a standalone ConfigFS + FunctionFS USB gadget (0x1d50:0x614d) with:
  - hid.GS0  (1 IN, 1 OUT, 8-byte keyboard)
  - hid.GS1  (1 IN, 1 OUT, 4-byte mouse)
  - hid.GS2  (1 IN, 1 OUT, 6-byte touchpad)
  - ffs.gud  (0 IN, 1 OUT, mounted at /dev/usb-ffs/gud; passes --ffs-dir to pinea-gud)
Total endpoint budget: 3 IN / 4 OUT (within DWC3 7 IN / 7 OUT limit; zero NCM/RNDIS NIC).

Options:
  --dry-run   Print planned ConfigFS, FunctionFS, and pinea-gud actions without executing.
  -h, --help  Show this help message.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    start|stop|status)
      if [[ -n "$ACTION" ]]; then
        echo "Error: multiple actions specified" >&2
        exit 2
      fi
      ACTION="$1"
      shift
      ;;
    *)
      echo "Error: unknown argument '$1'" >&2
      usage >&2
      exit 2
      ;;
  esac
done

ACTION="${ACTION:-start}"

if [[ "$DRY_RUN" -eq 1 ]]; then
  echo "[dry-run] Action: $ACTION"
  echo "[dry-run] Gadget: $GADGET_DIR (VID=$USB_VID PID=$USB_PID)"
  echo "[dry-run] FunctionFS mount: $FFS_DIR"
  echo "[dry-run] GUD daemon: $PINEA_GUD_BIN --ffs-dir $FFS_DIR --listen $PINEA_GUD_LISTEN --protocol $PINEA_GUD_PROTOCOL"
  echo "[dry-run] Functions: hid.GS0/1/2 (3I/3O) + ffs.gud (0I/1O) = 3 IN / 4 OUT"
  exit 0
fi

if [[ "$ACTION" == "status" ]]; then
  udc=""
  if [[ -f "$GADGET_DIR/UDC" ]]; then
    udc="$(cat "$GADGET_DIR/UDC" 2>/dev/null || true)"
  fi
  pid=""
  if [[ -f "$PINEA_GUD_PID_FILE" ]]; then
    pid="$(cat "$PINEA_GUD_PID_FILE" 2>/dev/null || true)"
  fi
  echo "gadget_dir=$GADGET_DIR"
  echo "udc=${udc:-unbound}"
  echo "ffs_dir=$FFS_DIR"
  echo "pinea_gud_pid=${pid:-none}"
  exit 0
fi

if [[ $EUID -ne 0 ]]; then
  echo "Error: usb-gud-kvm.sh $ACTION requires root privileges (or use --dry-run)" >&2
  exit 1
fi

stop_gud_daemon() {
  if [[ -f "$PINEA_GUD_PID_FILE" ]]; then
    local pid
    pid="$(cat "$PINEA_GUD_PID_FILE" 2>/dev/null || true)"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      for _ in $(seq 1 20); do
        if ! kill -0 "$pid" 2>/dev/null; then
          break
        fi
        sleep 0.1
      done
      kill -9 "$pid" 2>/dev/null || true
    fi
    rm -f "$PINEA_GUD_PID_FILE"
  fi
}

cleanup_gadget() {
  if [[ -d "$GADGET_DIR" ]]; then
    if [[ -f "$GADGET_DIR/UDC" ]]; then
      echo "" > "$GADGET_DIR/UDC" 2>/dev/null || true
    fi
    rm -f "$GADGET_DIR/configs/c.1/hid.GS0" \
          "$GADGET_DIR/configs/c.1/hid.GS1" \
          "$GADGET_DIR/configs/c.1/hid.GS2" \
          "$GADGET_DIR/configs/c.1/ffs.gud" 2>/dev/null || true
    rmdir "$GADGET_DIR/configs/c.1/strings/0x409" 2>/dev/null || true
    rmdir "$GADGET_DIR/configs/c.1" 2>/dev/null || true
    rmdir "$GADGET_DIR/functions/hid.GS0" \
          "$GADGET_DIR/functions/hid.GS1" \
          "$GADGET_DIR/functions/hid.GS2" \
          "$GADGET_DIR/functions/ffs.gud" 2>/dev/null || true
    rmdir "$GADGET_DIR/strings/0x409" 2>/dev/null || true
    rmdir "$GADGET_DIR" 2>/dev/null || true
  fi
}

if [[ "$ACTION" == "stop" ]]; then
  if [[ -f "$GADGET_DIR/UDC" ]]; then
    echo "" > "$GADGET_DIR/UDC" 2>/dev/null || true
  fi
  stop_gud_daemon
  if mountpoint -q "$FFS_DIR" 2>/dev/null; then
    umount "$FFS_DIR" 2>/dev/null || true
  fi
  cleanup_gadget
  echo "Stopped Pinea GUD KVM gadget."
  exit 0
fi

# ACTION == start
if [[ ! -d "${CONFIGFS_ROOT}/usb_gadget" ]]; then
  modprobe libcomposite 2>/dev/null || true
  mount -t configfs none "$CONFIGFS_ROOT" 2>/dev/null || true
fi
if [[ ! -d "${CONFIGFS_ROOT}/usb_gadget" ]]; then
  echo "Error: USB ConfigFS not available at ${CONFIGFS_ROOT}/usb_gadget" >&2
  exit 1
fi

if [[ ! -x "$PINEA_GUD_BIN" ]]; then
  echo "Error: pinea-gud binary not executable at $PINEA_GUD_BIN" >&2
  exit 1
fi

UDC_DEV="${UDC_DEV:-$(ls /sys/class/udc 2>/dev/null | head -n 1 || true)}"
if [[ -z "$UDC_DEV" ]]; then
  echo "Error: no UDC controller found in /sys/class/udc" >&2
  exit 1
fi

# Unbind any active gadget on the UDC without altering /opt/scripts/usb-gadget.sh.
for g in "${CONFIGFS_ROOT}/usb_gadget/"*; do
  if [[ -f "$g/UDC" ]]; then
    cur_udc="$(cat "$g/UDC" 2>/dev/null || true)"
    if [[ -n "$cur_udc" ]]; then
      echo "" > "$g/UDC" 2>/dev/null || true
    fi
  fi
done

stop_gud_daemon
if mountpoint -q "$FFS_DIR" 2>/dev/null; then
  umount "$FFS_DIR" 2>/dev/null || true
fi
cleanup_gadget

mkdir -p "$GADGET_DIR"
echo "$USB_VID" > "$GADGET_DIR/idVendor"
echo "$USB_PID" > "$GADGET_DIR/idProduct"
echo 0x0100 > "$GADGET_DIR/bcdDevice"
echo 0x0200 > "$GADGET_DIR/bcdUSB"
echo 0x00 > "$GADGET_DIR/bDeviceClass"
echo 0x00 > "$GADGET_DIR/bDeviceSubClass"
echo 0x00 > "$GADGET_DIR/bDeviceProtocol"

SERIAL_NUM="pineacam-gud-01"
if [[ -r /proc/device-tree/serial-number ]]; then
  raw_sn="$(tr -d '\0\n\r ' < /proc/device-tree/serial-number 2>/dev/null || true)"
  if [[ -n "$raw_sn" ]]; then
    SERIAL_NUM="$raw_sn"
  fi
fi

mkdir -p "$GADGET_DIR/strings/0x409"
echo "$SERIAL_NUM" > "$GADGET_DIR/strings/0x409/serialnumber"
echo "PineaCAM" > "$GADGET_DIR/strings/0x409/manufacturer"
echo "PineaCAM GUD KVM" > "$GADGET_DIR/strings/0x409/product"

mkdir -p "$GADGET_DIR/configs/c.1/strings/0x409"
echo "USB Display + HID" > "$GADGET_DIR/configs/c.1/strings/0x409/configuration"
echo 250 > "$GADGET_DIR/configs/c.1/MaxPower"

# 1. hid.GS0 - Boot Keyboard (8-byte report, 1 IN, 1 OUT)
mkdir -p "$GADGET_DIR/functions/hid.GS0"
echo 1 > "$GADGET_DIR/functions/hid.GS0/protocol"
echo 1 > "$GADGET_DIR/functions/hid.GS0/subclass"
echo 8 > "$GADGET_DIR/functions/hid.GS0/report_length"
printf '\x05\x01\x09\x06\xa1\x01\x05\x07\x19\xe0\x29\xe7\x15\x00\x25\x01\x75\x01\x95\x08\x81\x02\x95\x01\x75\x08\x81\x03\x95\x05\x75\x01\x05\x08\x19\x01\x29\x05\x91\x02\x95\x01\x75\x03\x91\x03\x95\x06\x75\x08\x15\x00\x25\x65\x05\x07\x19\x00\x29\x65\x81\x00\xc0' \
  > "$GADGET_DIR/functions/hid.GS0/report_desc"

# 2. hid.GS1 - Relative Mouse (4-byte report: [buttons, dx, dy, wheel], 1 IN, 1 OUT)
mkdir -p "$GADGET_DIR/functions/hid.GS1"
echo 2 > "$GADGET_DIR/functions/hid.GS1/protocol"
echo 1 > "$GADGET_DIR/functions/hid.GS1/subclass"
echo 4 > "$GADGET_DIR/functions/hid.GS1/report_length"
printf '\x05\x01\x09\x02\xa1\x01\x09\x01\xa1\x00\x05\x09\x19\x01\x29\x03\x15\x00\x25\x01\x95\x03\x75\x01\x81\x02\x95\x01\x75\x05\x81\x03\x05\x01\x09\x30\x09\x31\x09\x38\x15\x81\x25\x7f\x75\x08\x95\x03\x81\x06\xc0\xc0' \
  > "$GADGET_DIR/functions/hid.GS1/report_desc"

# 3. hid.GS2 - Absolute Touchpad (6-byte report: [buttons, x_lo, x_hi, y_lo, y_hi, wheel], 1 IN, 1 OUT)
mkdir -p "$GADGET_DIR/functions/hid.GS2"
echo 0 > "$GADGET_DIR/functions/hid.GS2/protocol"
echo 0 > "$GADGET_DIR/functions/hid.GS2/subclass"
echo 6 > "$GADGET_DIR/functions/hid.GS2/report_length"
printf '\x05\x01\x09\x02\xa1\x01\x09\x01\xa1\x00\x05\x09\x19\x01\x29\x03\x15\x00\x25\x01\x95\x03\x75\x01\x81\x02\x95\x01\x75\x05\x81\x03\x05\x01\x09\x30\x09\x31\x15\x00\x26\xff\x7f\x35\x00\x46\xff\x7f\x75\x10\x95\x02\x81\x02\x09\x38\x15\x81\x25\x7f\x75\x08\x95\x01\x81\x06\xc0\xc0' \
  > "$GADGET_DIR/functions/hid.GS2/report_desc"

# 4. ffs.gud - FunctionFS USB Display endpoint (0 IN, 1 OUT)
mkdir -p "$GADGET_DIR/functions/ffs.gud"

ln -s "$GADGET_DIR/functions/hid.GS0" "$GADGET_DIR/configs/c.1/hid.GS0"
ln -s "$GADGET_DIR/functions/hid.GS1" "$GADGET_DIR/configs/c.1/hid.GS1"
ln -s "$GADGET_DIR/functions/hid.GS2" "$GADGET_DIR/configs/c.1/hid.GS2"
ln -s "$GADGET_DIR/functions/ffs.gud" "$GADGET_DIR/configs/c.1/ffs.gud"

# Mount FunctionFS and launch pinea-gud so EP0 descriptors & strings are written before UDC bind.
mkdir -p "$FFS_DIR"
mount -t functionfs gud "$FFS_DIR"

"$PINEA_GUD_BIN" --ffs-dir "$FFS_DIR" --listen "$PINEA_GUD_LISTEN" --protocol "$PINEA_GUD_PROTOCOL" > "$PINEA_GUD_LOG" 2>&1 &
GUD_PID=$!
echo "$GUD_PID" > "$PINEA_GUD_PID_FILE"

# Wait for pinea-gud to open ep0 and register FunctionFS endpoints (ep1 appears after descriptor write).
ready=0
for _ in $(seq 1 50); do
  if ! kill -0 "$GUD_PID" 2>/dev/null; then
    echo "Error: pinea-gud exited prematurely; check $PINEA_GUD_LOG" >&2
    cleanup_gadget
    exit 1
  fi
  if [[ -e "$FFS_DIR/ep1" ]]; then
    ready=1
    break
  fi
  sleep 0.1
done

if [[ "$ready" -ne 1 ]]; then
  echo "Error: timed out waiting for $FFS_DIR/ep1 descriptors from pinea-gud" >&2
  stop_gud_daemon
  cleanup_gadget
  exit 1
fi

echo "$UDC_DEV" > "$GADGET_DIR/UDC"
echo "Bound Pinea GUD KVM gadget ($USB_VID:$USB_PID) to $UDC_DEV (pinea-gud PID=$GUD_PID)."
