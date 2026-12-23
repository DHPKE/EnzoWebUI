#!/usr/bin/env bash
# pke-node-setup.sh: turns a fresh Raspberry Pi OS Lite or Debian 13 (trixie) into a PKE node:
#   1. slims the OS down (documentation, unused services and packages, the swap file, kernels
#      for other boards, kernel headers, Wi-Fi firmware for USB adapters, camera drivers; on
#      Raspberry Pi OS with desktop also the desktop and its applications)
#   2. installs what the node needs (systemd-networkd/-resolved, nftables, zram swap, ...)
#   3. installs the WebUI (HTTPS on port 9090); it logs in with the system's own sudo users
#      (the user set in Raspberry Pi Imager). No user or password is created or changed.
#   4. installs apps, only those named with --apps (otherwise on demand on the Apps page)
#   5. sets up the board (Raspberry Pi CM4: USB host, I2C for the OLED)
#   6. hands the network to systemd-networkd and names the wired ports lan1 ... lanN (the
#      on-board port is lan1, then PCIe ports, then USB adapters), then
#      reboots. If the port you are connected through has no address after the reboot, the
#      old network setup is put back and the device reboots once more.
#
# Download and run it (as root; it asks before changing anything):
#   curl -fsSLO https://github.com/DHPKE/EnzoWebUI/releases/latest/download/pke-node-setup.sh
#   sudo bash pke-node-setup.sh
# Options:
#   --check            only show what it would do, change nothing
#   --yes              no questions (needed when there is no terminal to ask on)
#   --hostname NAME    set the host name (answers as NAME.local); default: keep it
#   --apps a,b         also install these apps (ids as on the Apps page, e.g. mosquitto,nodered)
#   --poe-plus         load the Raspberry Pi PoE+ HAT overlay (fan control) explicitly
#   --keep-bluetooth   do not remove the Bluetooth stack
#   --no-slim          skip step 1
#   --no-network       skip step 6 (NetworkManager keeps the network; the WebUI cannot change it)
#   --reboot           reboot at the end without asking
#   --repo OWNER/NAME  where the WebUI releases come from (default: DHPKE/EnzoWebUI)
# A log is written to /var/log/pke-node-setup.log. Running it again is safe.
set -euo pipefail

REPO=DHPKE/EnzoWebUI
HOSTNAME_NEW=
APPS=
YES=0 CHECK=0 SLIM=1 NETWORK=1 REBOOT=0 POE_PLUS=0 KEEP_BT=0
STATE=/var/lib/pke-node-setup
BACKUP=/var/backups/pke-node-setup
LOG=/var/log/pke-node-setup.log
MARK_BEGIN="# >>> pke-node (managed by pke-node-setup.sh)"
MARK_END="# <<< pke-node"

say() { printf '\n==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit "${1:-0}"; }
have() { dpkg -s "$1" >/dev/null 2>&1; }
booted() { [ -d /run/systemd/system ]; }   # false in a chroot: nothing is started or restarted there

while [ $# -gt 0 ]; do
  case "$1" in
    --yes|-y) YES=1 ;;
    --check) CHECK=1 ;;
    --hostname) HOSTNAME_NEW=${2:?--hostname needs a name}; shift ;;
    --apps) APPS=${2:?--apps needs a list}; shift ;;
    --repo) REPO=${2:?--repo needs owner/name}; shift ;;
    --poe-plus) POE_PLUS=1 ;;
    --keep-bluetooth) KEEP_BT=1 ;;
    --no-slim) SLIM=0 ;;
    --no-network) NETWORK=0 ;;
    --reboot) REBOOT=1 ;;
    -h|--help) usage ;;
    *) printf 'unknown option %s\n\n' "$1" >&2; usage 2 ;;
  esac
  shift
done

# ---- checks -------------------------------------------------------------------------------

[ "$(id -u)" -eq 0 ] || die "run it as root: sudo bash $0"
[[ "$REPO" =~ ^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$ ]] || die "--repo must be owner/name"
[ -z "$HOSTNAME_NEW" ] || [[ "$HOSTNAME_NEW" =~ ^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$ ]] ||
  die "--hostname: letters, digits and -, at most 63"
[ -z "$APPS" ] || [[ "$APPS" =~ ^[a-z0-9-]+(,[a-z0-9-]+)*$ ]] || die "--apps: ids separated by commas"

. /etc/os-release
[ "${VERSION_CODENAME:-}" = trixie ] || die "made for Debian 13 (trixie) and Raspberry Pi OS based on it; this is ${PRETTY_NAME:-unknown}"
ARCH=$(dpkg --print-architecture)
case "$ARCH" in
  arm64) ASSET=enzo-webui-arm64 ;;
  armhf) ASSET=enzo-webui-armv7 ;;
  *) die "the WebUI is built for arm64 and armhf, this is $ARCH" ;;
esac
MODEL=$(tr -d '\0' 2>/dev/null </proc/device-tree/model || echo unknown)
if tr -d '\0' 2>/dev/null </proc/device-tree/compatible | grep -qi 'imx6\|enzo'; then
  die "this is an Enzo: it has its own image (ENZO/ in ENZO_Armbian), do not run this here"
fi
IS_PI=0; IS_CM4=0
case "$MODEL" in *"Raspberry Pi"*) IS_PI=1 ;; esac
case "$MODEL" in *"Compute Module 4"*) IS_CM4=1 ;; esac

# The WebUI logs in with the system's own accounts; members of group sudo may change things.
# This script creates no user and sets no password: the system must already have one.
ADMINS=$(getent group sudo | cut -d: -f4 | tr ',' ' ')
[ -n "$ADMINS" ] || die "no user in group sudo to log in to the WebUI: create one first (Raspberry Pi Imager settings, or adduser + usermod -aG sudo)"

# Network checks (step 6): which ports become lan1/lan2, and is it safe to switch over?
driver() { basename "$(readlink -f "/sys/class/net/$1/device/driver")"; }
idpath() { udevadm info -q property -p "/sys/class/net/$1" 2>/dev/null | sed -n 's/^ID_PATH=//p'; }
# Raspberry Pi 1-3 have their Ethernet on the internal USB hub (smsc95xx; lan78xx on the 3B+),
# always at the same USB position; a USB adapter plugged in from outside is never there.
onboard_usb() {
  [ "$IS_PI" = 1 ] || return 1
  case "$(driver "$1")" in smsc95xx|lan78xx) ;; *) return 1 ;; esac
  case "$(idpath "$1")" in *-usb-0:1.1:1.0|*-usb-0:1.1.1:1.0) return 0 ;; esac
  return 1
}
# Wired Ethernet ports (not Wi-Fi, not virtual) as "<order> <USB/PCI path> <name>": the on-board port
# first (0), then PCIe and other built-in ports (1), then USB adapters (2), each by its position.
wired() {
  local d n o
  for d in /sys/class/net/*; do
    n=${d##*/}
    [ -e "$d/device" ] && [ ! -e "$d/wireless" ] && [ ! -e "$d/phy80211" ] || continue
    [ "$(cat "$d/type")" = 1 ] || continue
    if [ "$(driver "$n")" = bcmgenet ] || onboard_usb "$n"; then o=0
    else case "$(readlink -f "$d/device")" in */usb*) o=2 ;; *) o=1 ;; esac; fi
    echo "$o $(idpath "$n") $n"
  done | sort -k1,1n -k2,2
}

MAXPORTS=8                 # the WebUI manages lan1 ... lan8
PORTS=() TARGET=() GUARD_IF=lan1 RENAME=0
if [ "$NETWORK" = 1 ]; then
  mapfile -t WIRED < <(wired)
  mapfile -t PORTS < <(printf '%s\n' "${WIRED[@]}" | awk 'NF {print $NF}')
  [ ${#PORTS[@]} -gt 0 ] || die "no wired Ethernet port found (use --no-network to keep the current network setup)"
  # Ports already named lanN keep their name (a re-run); the others get the next free number, in order.
  used=" "
  for n in "${PORTS[@]}"; do [[ "$n" =~ ^lan[1-8]$ ]] && used+="$n "; done
  for n in "${PORTS[@]}"; do
    if [[ "$n" =~ ^lan[1-8]$ ]]; then TARGET+=("$n"); continue; fi
    t=''
    for k in $(seq 1 $MAXPORTS); do case "$used" in *" lan$k "*) ;; *) t=lan$k; break ;; esac; done
    if [ -z "$t" ]; then warn "more than $MAXPORTS wired ports: $n is left as it is"; TARGET+=("$n"); continue; fi
    used+="$t "; TARGET+=("$t"); RENAME=1
  done
  builtin=$(printf '%s\n' "${WIRED[@]}" | awk '$1 != 2' | grep -c .)   # not USB adapters
  if [ "$IS_CM4" = 1 ] && [ "$builtin" -lt 2 ]; then
    warn "only one built-in wired port found. On the CM4 router board the second one is the RTL8111E (driver"
    warn "r8169): check 'dmesg | grep -i r8169' (missing firmware: firmware-realtek). It can be named later by running this again."
  fi
  # the port this connection runs over must work afterwards: the rollback guard watches it
  DEV=$(ip -4 route show default 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit }}')
  if [ -n "$DEV" ]; then
    for i in "${!PORTS[@]}"; do [ "${PORTS[$i]}" = "$DEV" ] && GUARD_IF=${TARGET[$i]}; done
    case " ${PORTS[*]} " in
      *" $DEV "*) ;;
      *) die "the network runs over $DEV, which is not a wired port; connect a cable or use --no-network" ;;
    esac
    if [ "$RENAME" = 1 ] && ! ip -4 -o addr show dev "$DEV" | grep -q dynamic; then
      die "$DEV has a fixed address; the node starts with DHCP. Switch it to DHCP first, or use --no-network and set the address in the WebUI later"
    fi
  fi
fi
port_map() {   # "eth0 -> lan1, eth1 -> lan2"
  local i out=''
  for i in "${!PORTS[@]}"; do
    if [ "${PORTS[$i]}" = "${TARGET[$i]}" ]; then out+="${out:+, }${TARGET[$i]}"; else out+="${out:+, }${PORTS[$i]} -> ${TARGET[$i]}"; fi
  done
  echo "$out"
}

echo "PKE node setup on $MODEL, ${PRETTY_NAME} ($ARCH)"
echo "  1. slim the OS                $([ $SLIM = 1 ] && echo yes || echo skipped)"
echo "  2. dependencies               yes"
echo "  3. WebUI from github.com/$REPO, login: $ADMINS"
echo "  4. apps                       ${APPS:-none (install them on the Apps page)}"
echo "  5. board                      $([ $IS_CM4 = 1 ] && echo 'CM4: USB host, I2C' || { [ $IS_PI = 1 ] && echo 'Raspberry Pi: I2C' || echo 'nothing to do'; })"
if [ "$NETWORK" = 1 ]; then
  echo "  6. network                    systemd-networkd, $(port_map), then reboot"
else
  echo "  6. network                    skipped"
fi
if [ "$CHECK" = 1 ]; then echo "(--check: nothing changed)"; exit 0; fi
if [ "$YES" != 1 ]; then
  { : </dev/tty; } 2>/dev/null || die "no terminal to ask on: run it with --yes"
  read -rp "Go ahead? [y/N] " a </dev/tty
  case "$a" in y|Y|yes) ;; *) echo "Nothing changed."; exit 0 ;; esac
fi

mkdir -p "$STATE" "$BACKUP"
exec > >(tee -a "$LOG") 2>&1
echo "---- $(date -Is) pke-node-setup.sh $*"
export DEBIAN_FRONTEND=noninteractive
APT=(apt-get -y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold)

purge_installed() {
  local have=() p
  for p in "$@"; do have "$p" && have+=("$p"); done
  if [ ${#have[@]} -gt 0 ]; then
    echo "removing ${have[*]}"
    "${APT[@]}" purge --autoremove "${have[@]}"
  fi
}
# writes a file only when its content changes; prints the path when it does
put() {
  local f=$1 mode=${2:-0644} tmp
  tmp=$(mktemp)
  cat >"$tmp"
  if ! cmp -s "$tmp" "$f" 2>/dev/null; then
    install -D -m "$mode" "$tmp" "$f"
    echo "  wrote $f"
  fi
  rm -f "$tmp"
}
# replaces the pke-node block of a file (config.txt and friends)
put_block() {
  local f=$1 body
  body=$(cat)
  [ -f "$f" ] || touch "$f"
  { sed "/^$MARK_BEGIN\$/,/^$MARK_END\$/d" "$f"; printf '%s\n%s\n%s\n' "$MARK_BEGIN" "$body" "$MARK_END"; } | put "$f"
}

# ---- 1. slim the OS ------------------------------------------------------------------------

if [ "$SLIM" = 1 ]; then
  say "1. Slimming the OS"
  # no documentation, man pages or translations from now on (copyright files stay)
  put /etc/dpkg/dpkg.cfg.d/90-pke-nodoc <<'EOF'
# PKE node: no documentation, man pages or translations (pke-node-setup.sh)
path-exclude=/usr/share/doc/*
path-include=/usr/share/doc/*/copyright
path-exclude=/usr/share/man/*
path-exclude=/usr/share/info/*
path-exclude=/usr/share/locale/*
path-include=/usr/share/locale/locale.alias
path-exclude=/usr/share/lintian/*
EOF
  put /etc/apt/apt.conf.d/90-pke-norecommends <<'EOF'
// PKE node: only what a package needs (pke-node-setup.sh)
APT::Install-Recommends "false";
APT::Install-Suggests "false";
EOF
  # and away with what is already there
  find /usr/share/doc -mindepth 2 ! -type d ! -name copyright -delete 2>/dev/null || true
  find /usr/share/doc -mindepth 1 -type d -empty -delete 2>/dev/null || true
  rm -rf /usr/share/man/* /usr/share/info/* /usr/share/lintian/*
  find /usr/share/locale -mindepth 1 -maxdepth 1 ! -name locale.alias -exec rm -rf {} + 2>/dev/null || true

  # Unused on an appliance. Never the running kernel, the bootloader (rpi-eeprom) or raspi-config.
  # A swap file wears the eMMC/SD card: zram replaces it (step 2).
  purge_installed triggerhappy modemmanager man-db manpages manpages-dev apt-listchanges \
    unattended-upgrades rsyslog nfs-common rpcbind ntfs-3g dphys-swapfile \
    rpi-connect-lite rpicam-apps-lite rpicam-apps mkvtoolnix v4l-utils gdb strace udisks2
  [ "$KEEP_BT" = 1 ] || purge_installed bluez pi-bluetooth bluez-firmware
  # Wi-Fi firmware for USB adapters (~190 MB). The Pi's own Wi-Fi (firmware-brcm80211) and
  # Realtek (Ethernet adapters, firmware-realtek) stay.
  purge_installed firmware-atheros firmware-mediatek firmware-libertas
  # Raspberry Pi OS installs a kernel for every board (Pi 3/4/CM4 and Pi 5): keep the running one.
  # Headers (and the compiler they pull in) only build kernel modules: kept when DKMS is there.
  installed() { dpkg-query -W -f '${db:Status-Abbrev}${Package}\n' "$@" 2>/dev/null | awk '/^ii/ {print substr($0, 4)}'; }
  kernel=$(uname -r) old=()
  case $kernel in
    *+rpt-rpi-*)
      for p in $(installed 'linux-image-*'); do
        case $p in *-"${kernel#*+rpt-}") ;; *rpi-*) old+=("$p") ;; esac
      done ;;
  esac
  have dkms || mapfile -t -O "${#old[@]}" old < <(installed 'linux-headers-*')
  [ ${#old[@]} -eq 0 ] || purge_installed "${old[@]}"
  # Raspberry Pi OS with desktop instead of Lite: take the desktop, its applications, printing, sound
  # server, VNC and the compiler away, with everything that only they needed. Packages installed on
  # purpose (apps, tools) stay: apt removes only what was pulled in automatically.
  mapfile -t desktop < <(installed 'rpd-*' 'lightdm*' 'xserver-xorg*' 'realvnc-*' wayvnc)
  if [ ${#desktop[@]} -gt 0 ]; then
    echo "removing the desktop"
    # what the desktop packages may have brought along, but a node uses
    mapfile -t keep < <(installed git jq lsof apparmor busybox bzip2 xz-utils zstd polkitd rfkill iw \
      wireless-regdb alsa-utils alsa-ucm-conf alsa-topology-conf usb-modeswitch cloud-init rpi-cloud-init-mods)
    mapfile -t -O "${#desktop[@]}" desktop < <(installed 'cups*' 'libgtk-3-0*' 'libgtk-4-1' gcr gcr4 \
      pinentry-gnome3 'xfonts-*' x11-common 'fonts-*' adwaita-icon-theme hicolor-icon-theme \
      pipewire wireplumber packagekit build-essential libmtp-runtime rpi-usb-gadget rpi-update)
    # NetworkManager is the way back of step 6: only once the new network setup was confirmed
    if [ -e "$STATE/old-units.done" ] && [ ! -e "$STATE/net-guard" ]; then
      mapfile -t -O "${#desktop[@]}" desktop < <(installed network-manager avahi-daemon)
    fi
    slim=("${APT[@]}" -o APT::AutoRemove::RecommendsImportant=false -o APT::AutoRemove::SuggestsImportant=false
      purge --autoremove "${desktop[@]}" "${keep[@]/%/+}")
    # look first: nothing the node cannot do without may be on the list
    plan=$("${slim[@]}" -s)
    vital=$(awk '$1 == "Purg" || $1 == "Remv" {print $2}' <<<"$plan" | grep -xE \
      "openssh-server|sudo|systemd|systemd-sysv|systemd-resolved|udev|iproute2|curl|nftables|initramfs-tools|raspi-firmware|linux-image-${kernel//+/\\+}|firmware-realtek|nodejs|mosquitto|iperf3|zerotier-one|tailscale" || true)
    if [ -n "$vital" ]; then
      warn "the desktop stays: removing it would also remove $(xargs <<<"$vital")"
    else
      "${slim[@]}"
      [ "$(systemctl get-default)" != graphical.target ] || systemctl set-default multi-user.target
    fi
  fi
  mkdir -p /opt   # goes with the last desktop package in it; apps install there
  # Tools a node does not use; an app that needs one installs it. git stays for AvaNTPServerPorts' updater.
  purge_installed build-essential gcc g++ make gdb p7zip-full cifs-utils pkg-config debconf-utils rpi-keyboard-config rpi-keyboard-fw-update
  [ -e /opt/avantp ] || purge_installed git
  # cloud-init did its work (Raspberry Pi Imager settings) at the first boot. It and netplan belong to
  # the way back of step 6: only once the new network setup was confirmed (a second run of this script).
  if [ -e "$STATE/old-units.done" ] && [ ! -e "$STATE/net-guard" ]; then
    purge_installed cloud-init rpi-cloud-init-mods netplan.io
  fi
  # apt: compressed package lists in one language, no second copy of its cache (saves ~200 MB)
  put /etc/apt/apt.conf.d/91-pke-small-cache <<'EOF'
// PKE node: small package lists and cache (pke-node-setup.sh)
Acquire::GzipIndexes "true";
Acquire::CompressionTypes::Order:: "gz";
Acquire::Languages "none";
Dir::Cache::srcpkgcache "";
EOF
  # Raspberry Pi OS also lists all 32-bit packages: not when none is installed
  if [ "$ARCH" = arm64 ] && dpkg --print-foreign-architectures | grep -x armhf >/dev/null &&
    ! dpkg-query -W -f '${Architecture}\n' | grep -x armhf >/dev/null; then
    dpkg --remove-architecture armhf
  fi
  rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin   # step 2 fetches the lists again
  # Files inside packages that stay: Wi-Fi firmware for Realtek PCIe/USB 6 and 7 adapters, Node.js
  # headers (only for compiling), bootloader images for the Raspberry Pi 5 on other boards
  exclude=(/usr/lib/firmware/rtw89 /usr/include/node)
  case "$MODEL" in
    *"Raspberry Pi 5"*|*"Compute Module 5"*) ;;
    *"Raspberry Pi"*) exclude+=(/usr/lib/firmware/raspberrypi/bootloader-2712) ;;
  esac
  { echo "# PKE node: unused files of packages that stay (pke-node-setup.sh)"
    printf 'path-exclude=%s/*\n' "${exclude[@]}"; } | put /etc/dpkg/dpkg.cfg.d/91-pke-unused
  rm -rf "${exclude[@]}"
  # ext4 reserves 5 % for root (~350 MB on the CM4's eMMC, shown as used): 1 % is enough
  root=$(findmnt -no SOURCE / || true)
  if [ "$(findmnt -no FSTYPE / || true)" = ext4 ] && [ -b "$root" ]; then tune2fs -m 1 "$root" || true; fi
  # Raspberry Pi OS: zram only, no swap file (rpi-swap removes /var/swap at the next boot)
  if have rpi-swap; then
    put /etc/rpi/swap.conf.d/90-pke-node.conf <<'EOF'
# PKE node: compressed swap in RAM only, no swap file on the eMMC/SD card (pke-node-setup.sh)
[Main]
Mechanism=zram
EOF
  fi
  # Raspberry Pi: no camera and video-codec drivers (the camera ports are switched off in step 5)
  [ "$IS_PI" = 1 ] && put /etc/modprobe.d/pke-node-slim.conf <<'EOF'
# PKE node: unused camera and video-codec drivers (pke-node-setup.sh)
blacklist bcm2835_v4l2
blacklist bcm2835_codec
blacklist bcm2835_isp
blacklist bcm2835_mmal_vchiq
blacklist rpi_hevc_dec
EOF
  "${APT[@]}" autoremove --purge
  "${APT[@]}" clean
  # no unattended apt runs (updates come from the WebUI), no scrubbing, no dpkg database copies
  systemctl disable apt-daily.timer apt-daily-upgrade.timer dpkg-db-backup.timer man-db.timer \
    e2scrub_all.timer e2scrub_reap.service 2>/dev/null || true
  booted && systemctl stop apt-daily.timer apt-daily-upgrade.timer 2>/dev/null || true
fi

# ---- 2. dependencies ------------------------------------------------------------------------

say "2. Installing what the node needs"
# systemd-resolved comes with the network switch (step 6): installed while NetworkManager
# runs, it takes over /etc/resolv.conf before NetworkManager feeds it, and downloads would fail
need=(curl ca-certificates iproute2 nftables sudo openssh-server)
have chrony || have ntpsec || need+=(systemd-timesyncd)
# compressed swap in RAM, unless the OS has its own (Raspberry Pi OS: rpi-swap)
ZRAM=0
if ! have rpi-swap && [ ! -e /etc/systemd/zram-generator.conf ] && [ ! -e /usr/lib/systemd/zram-generator.conf ]; then
  need+=(systemd-zram-generator); ZRAM=1
fi
[ "$IS_PI" = 1 ] && need+=(i2c-tools)
"${APT[@]}" update
"${APT[@]}" install --no-install-recommends "${need[@]}"
[ "$ZRAM" = 1 ] && put /etc/systemd/zram-generator.conf <<'EOF'
# Compressed swap in RAM: half the memory, at most 1 GiB (pke-node-setup.sh)
[zram0]
zram-size = min(ram / 2, 1024)
EOF
put /etc/systemd/journald.conf.d/pke-node.conf <<'EOF'
# Persistent journal (kept across reboots for crash analysis), capped for eMMC/SD (pke-node-setup.sh)
[Journal]
Storage=persistent
SystemMaxUse=64M
RuntimeMaxUse=16M
EOF
mkdir -p /var/log/journal
put /etc/sysctl.d/90-pke-node.conf <<'EOF'
# Appliance: a kernel oops/panic reboots after 10 s (pke-node-setup.sh)
kernel.panic = 10
kernel.panic_on_oops = 1
# swap is zram only: prefer it over dropping page cache
vm.swappiness = 100
EOF
put /etc/systemd/system.conf.d/pke-node-watchdog.conf <<'EOF'
# Hardware watchdog: reboots the node when systemd hangs (pke-node-setup.sh)
[Manager]
RuntimeWatchdogSec=30s
EOF
systemctl enable ssh 2>/dev/null || true

# ---- 3. WebUI and login ---------------------------------------------------------------------

say "3. Installing the WebUI from github.com/$REPO"
tmp=$(mktemp -d /var/tmp/pke-node-setup.XXXXXX)
trap 'rm -rf "$tmp"' EXIT
# every file from one release (GitHub caches each releases/latest/download link on its own)
url=$(curl -fsSL --retry 3 --max-time 30 -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
  die "github.com/$REPO cannot be reached"
tag=${url##*/}
case $tag in '' | *[!A-Za-z0-9._-]* | latest) die "no latest release found at github.com/$REPO" ;; esac
base=https://github.com/$REPO/releases/download/$tag
for f in VERSION SHA256SUMS "$ASSET"; do
  curl -fsSL --retry 3 --max-time 300 -o "$tmp/$f" "$base/$f"
done
# both files must be listed in the checksums: a list without the binary is refused
(cd "$tmp" && grep -E "^[0-9a-f]{64}  (VERSION|$ASSET)\$" SHA256SUMS >sums &&
  [ "$(wc -l <sums)" -eq 2 ] && sha256sum -c --strict sums) || die "the download does not match its checksums"
chmod 0755 "$tmp/$ASSET"
echo "WebUI $("$tmp/$ASSET" -version)"
install -m 0755 "$tmp/$ASSET" /usr/local/sbin/enzo-webui
put /etc/systemd/system/enzo-webui.service <<'EOF'
[Unit]
Description=PKE node WebUI (HTTPS on port 9090)
Documentation=https://github.com/DHPKE/EnzoWebUI
After=network.target systemd-networkd.service
Wants=network.target

[Service]
# Runs as root: it edits the network configuration, manages users and
# installs packages. Login is restricted to Linux accounts; only members of
# the sudo group may change anything.
ExecStart=/usr/local/sbin/enzo-webui -listen :9090 -state /var/lib/enzo-webui -dhcp-client-id mac
StateDirectory=enzo-webui
StateDirectoryMode=0700
Restart=always
RestartSec=3
# installs can run long; do not let a stop kill a running apt
KillMode=mixed
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
EOF
put /etc/systemd/system/enzo-firewall.service <<'EOF'
[Unit]
Description=PKE node firewall (rules from the WebUI)
Documentation=https://github.com/DHPKE/EnzoWebUI
DefaultDependencies=no
After=local-fs.target
Before=network-pre.target shutdown.target
Wants=network-pre.target
Conflicts=shutdown.target
ConditionPathExists=/var/lib/enzo-webui/firewall.nft
ConditionPathExists=/usr/sbin/nft

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /var/lib/enzo-webui/firewall.nft

[Install]
WantedBy=sysinit.target
EOF

if [ -n "$HOSTNAME_NEW" ]; then
  if booted; then hostnamectl set-hostname "$HOSTNAME_NEW"; else echo "$HOSTNAME_NEW" >/etc/hostname; fi
  if grep -q '^127\.0\.1\.1' /etc/hosts; then
    sed -i "s/^127\.0\.1\.1.*/127.0.1.1\t$HOSTNAME_NEW/" /etc/hosts
  else
    printf '127.0.1.1\t%s\n' "$HOSTNAME_NEW" >>/etc/hosts
  fi
fi
systemctl daemon-reload 2>/dev/null || true
systemctl enable enzo-webui.service enzo-firewall.service
booted && systemctl restart enzo-webui

# ---- 4. apps ------------------------------------------------------------------------------

if [ -n "$APPS" ]; then
  say "4. Installing apps: $APPS"
  for app in ${APPS//,/ }; do
    /usr/local/sbin/enzo-webui -install-app "$app" || warn "$app could not be installed (see above)"
  done
fi

# ---- 5. board -----------------------------------------------------------------------------

if [ "$IS_PI" = 1 ]; then
  say "5. Board: $MODEL"
  cfg=/boot/firmware/config.txt
  [ -f "$cfg" ] || cfg=/boot/config.txt
  lines=$'[all]\ndtparam=i2c_arm=on'
  # The CM4's USB 2.0 port is off by default. Raspberry Pi OS turns it on with otg_mode=1 (XHCI host);
  # otherwise use the DWC2 controller in host mode, as the 52Pi router board's documentation says.
  if [ "$IS_CM4" = 1 ] && ! sed "/^$MARK_BEGIN\$/,/^$MARK_END\$/d" "$cfg" 2>/dev/null | grep -q '^otg_mode=1'; then
    lines+=$'\n[cm4]\ndtoverlay=dwc2,dr_mode=host\n[all]'
  fi
  # a PoE+ HAT is found by its ID EEPROM; this loads it when the carrier board does not wire that up
  [ "$POE_PLUS" = 1 ] && lines+=$'\ndtoverlay=rpi-poe-plus'
  # slim: no camera or DSI display detection (HDMI keeps working)
  [ "$SLIM" = 1 ] && lines+=$'\ncamera_auto_detect=0\ndisplay_auto_detect=0'
  if [ -f "$cfg" ]; then put_block "$cfg" <<<"$lines"; else warn "no config.txt found: board settings skipped"; fi
  # Debian's raspi-firmware regenerates config.txt; its extra lines live here
  [ -e /etc/default/raspi-firmware ] && put_block /etc/default/raspi-firmware-custom <<<"$lines"
  put /etc/modules-load.d/pke-i2c.conf <<<"i2c-dev"
fi

# ---- 6. network ---------------------------------------------------------------------------

NEED_REBOOT=0
if [ "$NETWORK" = 1 ]; then
  say "6. Network: systemd-networkd with $(port_map)"
  # DNS and mDNS (<hostname>.local, WebUI/SSH announcements) from systemd-resolved; it takes over
  # /etc/resolv.conf, so nothing is downloaded after this
  "${APT[@]}" install --no-install-recommends systemd-resolved
  systemctl enable systemd-resolved.service
  put /etc/systemd/resolved.conf.d/50-pke-mdns.conf <<'EOF'
# mDNS: answers <hostname>.local and announces the services in /etc/systemd/dnssd, on links
# that enable it in their .network file (lan1, lan2, VLANs, USB Ethernet). (pke-node-setup.sh)
[Resolve]
MulticastDNS=yes
EOF
  put /etc/systemd/dnssd/enzo-webui.dnssd <<'EOF'
# Announces the WebUI over mDNS (DNS-SD)
[Service]
Name=%H
Type=_https._tcp
Port=9090
TxtText=path=/
EOF
  put /etc/systemd/dnssd/ssh.dnssd <<'EOF'
# Announces SSH over mDNS (DNS-SD)
[Service]
Name=%H
Type=_ssh._tcp
Port=22
EOF
  # stable names lan1 ... lanN, as the WebUI expects; matched by the port's position (USB/PCI path)
  name_port() {   # name_port <current name> <new name>
    local p
    p=$(idpath "$1")
    {
      echo "# $2: $(driver "$1") port, named by pke-node-setup.sh"
      echo "[Match]"
      if [ -n "$p" ]; then echo "Path=$p"; else echo "PermanentMACAddress=$(cat "/sys/class/net/$1/address")"; fi
      echo "[Link]"
      echo "Name=$2"
    } | put "/etc/systemd/network/10-pke-$2.link"
  }
  for i in "${!PORTS[@]}"; do
    [ "${PORTS[$i]}" = "${TARGET[$i]}" ] || { name_port "${PORTS[$i]}" "${TARGET[$i]}"; NEED_REBOOT=1; }
  done

  # Starting files; the WebUI rewrites them when the network is changed there.
  # ClientIdentifier=mac: the DHCP server sees the same client as before, so the address stays.
  port_net() {   # port_net <file> <name> <metric> <comment>
    put "/etc/systemd/network/$1" <<EOF
# $4
[Match]
Name=$2

[Network]
DHCP=yes
# 169.254.x.x only while no DHCP server answers, and <hostname>.local over mDNS: found on a bare cable too
LinkLocalAddressing=yes
MulticastDNS=yes

[DHCPv4]
ClientIdentifier=mac
RouteMetric=$3

[IPv6AcceptRA]
RouteMetric=$3
EOF
  }
  # lanN: file <19+N>-lanN.network, route metric N*100 (lan1 is the preferred default route), as the WebUI writes them
  for t in "${TARGET[@]}"; do
    [[ "$t" =~ ^lan([1-8])$ ]] || continue
    k=${BASH_REMATCH[1]}
    [ -e "/etc/systemd/network/$((19 + k))-$t.network" ] ||
      port_net "$((19 + k))-$t.network" "$t" $((100 * k)) "Port $k$([ "$k" = 1 ] && echo ': primary network (default route preferred)')"
  done
  put /etc/systemd/network/90-usb-ethernet.network <<'EOF'
# USB Ethernet adapters (fallback)
[Match]
Name=eth* enx* usb*

[Network]
DHCP=yes
LinkLocalAddressing=yes
MulticastDNS=yes

[DHCPv4]
ClientIdentifier=mac
RouteMetric=300
EOF
  put /etc/systemd/system/systemd-networkd-wait-online.service.d/any.conf <<'EOF'
# Online as soon as one port is configured; an unplugged port must not hold up boot
[Service]
ExecStart=
ExecStart=/usr/lib/systemd/systemd-networkd-wait-online --any --timeout=30
EOF

  # What managed the network so far, kept for the way back
  if [ ! -e "$STATE/old-units" ]; then   # first run, or the last switch was confirmed (old-units.done)
    : >"$STATE/old-units"
    # avahi: systemd-resolved answers mDNS now; both on port 5353 do not mix
    for u in NetworkManager.service dhcpcd.service networking.service avahi-daemon.service avahi-daemon.socket; do
      systemctl is-enabled --quiet "$u" 2>/dev/null && echo "$u" >>"$STATE/old-units"
    done
    if compgen -G "/etc/netplan/*.yaml" >/dev/null; then
      mkdir -p "$BACKUP/netplan"
      mv /etc/netplan/*.yaml "$BACKUP/netplan/"   # netplan would generate its own networkd files in /run
    fi
  fi
  # cloud-init (Raspberry Pi Imager settings) must not write a network setup again
  [ -d /etc/cloud/cloud.cfg.d ] && put /etc/cloud/cloud.cfg.d/99-pke-no-network.cfg <<<"network: {config: disabled}"

  # Way back: if the port of this connection ($GUARD_IF) has no address 3 minutes after the reboot,
  # the old setup returns.
  echo "$GUARD_IF" >"$STATE/guard-if"
  put /usr/local/sbin/pke-net-guard 0755 <<'EOF'
#!/bin/sh
# One-shot after pke-node-setup.sh switched the network to systemd-networkd: keeps the new setup
# when the port the setup ran over (renamed, usually lan1) gets an address, otherwise restores the
# old one and reboots.
STATE=/var/lib/pke-node-setup BACKUP=/var/backups/pke-node-setup
IF=$(cat "$STATE/guard-if" 2>/dev/null || echo lan1)
i=0
while [ $i -lt 36 ]; do
  if [ -e "/sys/class/net/$IF" ] && ip -4 -o addr show dev "$IF" scope global | grep -q inet; then
    rm -f "$STATE/net-guard"; mv -f "$STATE/old-units" "$STATE/old-units.done"; systemctl disable pke-net-guard.service
    logger -t pke-net-guard "$IF has an address: the new network setup stays"
    exit 0
  fi
  sleep 5; i=$((i + 1))
done
logger -t pke-net-guard "$IF missing or without an address after 3 minutes: restoring the previous network setup"
rm -f /etc/systemd/network/10-pke-lan*.link
[ -d "$BACKUP/netplan" ] && cp -a "$BACKUP/netplan/." /etc/netplan/
systemctl disable systemd-networkd.service systemd-networkd.socket
while read -r u; do systemctl enable "$u"; done <"$STATE/old-units"
command -v update-initramfs >/dev/null && update-initramfs -u
rm -f "$STATE/net-guard" "$STATE/old-units"; systemctl disable pke-net-guard.service
systemctl reboot
EOF
  put /etc/systemd/system/pke-net-guard.service <<'EOF'
[Unit]
Description=Keep the new network setup only if it works (pke-node-setup.sh)
After=systemd-networkd.service
ConditionPathExists=/var/lib/pke-node-setup/net-guard

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/pke-net-guard

[Install]
WantedBy=multi-user.target
EOF

  # the switch itself: takes effect at the reboot, the running connection stays up until then
  if [ -s "$STATE/old-units" ] || [ "$NEED_REBOOT" = 1 ]; then
    systemctl daemon-reload 2>/dev/null || true
    while read -r u; do systemctl disable "$u" 2>/dev/null || true; done <"$STATE/old-units"
    systemctl disable NetworkManager-wait-online.service 2>/dev/null || true
    systemctl enable systemd-networkd.service pke-net-guard.service
    touch "$STATE/net-guard"
    # the renaming happens in udev, which may already run from the initramfs
    command -v update-initramfs >/dev/null && update-initramfs -u
    NEED_REBOOT=1
  else
    systemctl enable systemd-networkd.service
  fi
fi

# ---- done ---------------------------------------------------------------------------------

host=$(cat /etc/hostname)
say "Done"
echo "WebUI:  https://$host.local:9090  (or https://<address>:9090), login with your user: $ADMINS"
echo "Log:    $LOG"
if [ "$NEED_REBOOT" = 1 ]; then
  echo "After the reboot the ports are $(port_map), managed in the WebUI. If $GUARD_IF has no"
  echo "address within 3 minutes, the previous network setup is restored and the node reboots once more."
  if [ "$REBOOT" = 1 ]; then
    booted && systemctl reboot
  elif [ "$YES" != 1 ] && { : </dev/tty; } 2>/dev/null; then
    read -rp "Reboot now? [Y/n] " a </dev/tty
    case "$a" in n|N|no) echo "Reboot later: sudo reboot" ;; *) booted && systemctl reboot ;; esac
  else
    echo "Reboot to finish: sudo reboot"
  fi
fi
