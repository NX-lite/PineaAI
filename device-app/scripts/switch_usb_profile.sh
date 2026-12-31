#!/usr/bin/env bash
set -euo pipefail

# Switch MaixCAM2 /boot/configs USB gadget profile.
# Profiles:
#   usb-display-hid Pure USB Display + HID KVM profile (0x1d50:0x614d, zero NCM/RNDIS).
#   device-hid      Pure USB Display + HID KVM profile (zero NCM/RNDIS networking).
#   device-gud-kvm  Pure USB Display + HID KVM profile (0x1d50:0x614d via usb-gud-kvm.sh, zero NCM/RNDIS).
#   host-capture    Restore USB UVC/ADB capture profile when connecting peripherals.
#   device-stock    Restore MaixCAM2 stock USB gadget profile (0x359f:0x2200).
# Always creates /boot/configs.bak on first modification and supports --dry-run.

BOOT_CONFIGS="${BOOT_CONFIGS:-/boot/configs}"
BACKUP_PATH="${BOOT_CONFIGS}.bak"
DRY_RUN=0
PROFILE=""

usage() {
  cat <<'EOF'
Usage: switch_usb_profile.sh [--dry-run] <usb-display-hid|device-hid|device-gud-kvm|host-capture|device-stock>

Profiles:
  usb-display-hid Pure USB Display + HID KVM profile (0x1d50:0x614d, zero NCM/RNDIS).
  device-hid      Pure USB Display + HID KVM profile (0x1d50:0x614d, zero NCM/RNDIS).
  device-gud-kvm  Pure USB Display + HID KVM profile (0x1d50:0x614d with usb-gud-kvm.sh, zero NCM/RNDIS).
  host-capture    Restore default USB host/ADB/UVC profile when connecting peripherals to PineaCAM.
  device-stock    Restore MaixCAM2 stock USB gadget profile (0x359f:0x2200).

Options:
  --dry-run       Print planned changes without modifying /boot/configs.
  -h, --help      Show this help message.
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
    usb-display-hid|device-hid|device-gud-kvm|host-capture|device-stock)
      if [[ -n "$PROFILE" ]]; then
        echo "Error: multiple profiles specified" >&2
        exit 2
      fi
      PROFILE="$1"
      shift
      ;;
    *)
      echo "Error: unknown argument '$1'" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$PROFILE" ]]; then
  echo "Error: profile is required (usb-display-hid, device-hid, device-gud-kvm, host-capture, or device-stock)" >&2
  usage >&2
  exit 2
fi

print_profile_entries() {
  local target_profile="$1"
  case "$target_profile" in
    usb-display-hid|device-hid|device-gud-kvm)
      # Pure USB Display + HID KVM profile: zero RNDIS/NCM virtual NIC between controlled host and MaixCAM2.
      printf '%s\n' \
        "pinea_usb_profile=${target_profile}" \
        "pinea_usb_vid=0x1d50" \
        "pinea_usb_pid=0x614d" \
        "pinea_usb_gud=1" \
        "maix_usb_mode=device" \
        "maix_usb_ncm=0" \
        "maix_usb_rndis=0" \
        "maix_usb_uvc=0" \
        "maix_usb_hid_keyboard=1" \
        "maix_usb_hid_mouse=1" \
        "maix_usb_hid_touchpad=1" \
        "maix_usb_hid_adb=0"
      ;;
    host-capture)
      printf '%s\n' \
        "pinea_usb_profile=host-capture" \
        "pinea_usb_gud=0" \
        "maix_usb_mode=device" \
        "maix_usb_ncm=1" \
        "maix_usb_rndis=0" \
        "maix_usb_uvc=1" \
        "maix_usb_hid_keyboard=0" \
        "maix_usb_hid_mouse=0" \
        "maix_usb_hid_touchpad=0" \
        "maix_usb_hid_adb=1"
      ;;
    device-stock)
      # Restores MaixCAM2 stock 0x359f:0x2200 gadget profile.
      printf '%s\n' \
        "pinea_usb_profile=device-stock" \
        "pinea_usb_vid=0x359f" \
        "pinea_usb_pid=0x2200" \
        "pinea_usb_gud=0" \
        "maix_usb_mode=device" \
        "maix_usb_ncm=1" \
        "maix_usb_rndis=0" \
        "maix_usb_uvc=1" \
        "maix_usb_hid_keyboard=0" \
        "maix_usb_hid_mouse=0" \
        "maix_usb_hid_touchpad=0" \
        "maix_usb_hid_adb=1"
      ;;
  esac
}

if [[ ! -f "$BOOT_CONFIGS" ]]; then
  if [[ "$DRY_RUN" -eq 1 ]]; then
    echo "[dry-run] $BOOT_CONFIGS does not exist on this host."
    echo "[dry-run] Would back up $BOOT_CONFIGS -> $BACKUP_PATH before editing."
    echo "[dry-run] Would write MaixCAM2 usb-gadget.sh keys for profile '$PROFILE' to $BOOT_CONFIGS:"
    print_profile_entries "$PROFILE"
    exit 0
  fi
  echo "Error: $BOOT_CONFIGS not found" >&2
  exit 1
fi

apply_profile_content() {
  local current_file="$1"
  local target_profile="$2"
  local line stripped
  while IFS= read -r line || [[ -n "$line" ]]; do
    stripped="${line#"${line%%[![:space:]]*}"}"
    case "$stripped" in
      maix_usb_mode=*|maix_usb_ncm=*|maix_usb_rndis=*|maix_usb_uvc=*|\
      maix_usb_hid_keyboard=*|maix_usb_hid_mouse=*|maix_usb_hid_touchpad=*|maix_usb_hid_adb=*|\
      usb_hid=*|usb_uac=*|usb_ncm=*|usb_rndis=*|usb_adb=*|usb_uvc=*|\
      pinea_usb_profile=*|pinea_usb_vid=*|pinea_usb_pid=*|pinea_usb_gud=*)
        continue
        ;;
    esac
    printf '%s\n' "$line"
  done < "$current_file"
  print_profile_entries "$target_profile"
}

NEW_CONTENT="$(apply_profile_content "$BOOT_CONFIGS" "$PROFILE")"

if [[ "$DRY_RUN" -eq 1 ]]; then
  if [[ ! -f "$BACKUP_PATH" ]]; then
    echo "[dry-run] Would copy $BOOT_CONFIGS -> $BACKUP_PATH"
  else
    echo "[dry-run] Existing backup found at $BACKUP_PATH (would preserve)"
  fi
  echo "[dry-run] Resulting $BOOT_CONFIGS for profile '$PROFILE':"
  printf '%s\n' "$NEW_CONTENT"
  exit 0
fi

if [[ $EUID -ne 0 ]]; then
  echo "Error: modifying $BOOT_CONFIGS requires root privileges (use sudo or --dry-run)" >&2
  exit 1
fi

if [[ ! -f "$BACKUP_PATH" ]]; then
  cp -a "$BOOT_CONFIGS" "$BACKUP_PATH"
  echo "Created backup: $BACKUP_PATH"
fi

TMP_FILE="$(mktemp "${BOOT_CONFIGS}.tmp.XXXXXX")"
printf '%s\n' "$NEW_CONTENT" > "$TMP_FILE"
mv -f "$TMP_FILE" "$BOOT_CONFIGS"
sync
echo "Updated $BOOT_CONFIGS to profile '$PROFILE'. Reboot required to apply USB gadget descriptors."
