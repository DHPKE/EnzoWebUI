#!/usr/bin/env bash
# pke-node-setup.sh: turns a fresh Raspberry Pi OS Lite or Debian 13 (trixie) into a PKE node:
#   1. slims the OS down (documentation, unused services and packages)
#   2. installs what the node needs (systemd-networkd/-resolved, nftables, zram swap, ...)
#   3. installs the WebUI (HTTPS on port 9090) and the login user
#   4. installs apps, only those named with --apps (otherwise on demand on the Apps page)
#   5. sets up the board (Raspberry Pi CM4: USB host, I2C for the OLED)
#   6. hands the network to systemd-networkd: the on-board port becomes lan1, the second
#      wired port lan2 (as on the Enzo), then reboots. If no address comes up after the
#      reboot, the old network setup is put back and the device reboots once more.
#
# Download and run it (as root; it asks before changing anything):
#   curl -fsSLO https://github.com/DHPKE/EnzoWebUI/releases/latest/download/pke-node-setup.sh
#   sudo bash pke-node-setup.sh
# Options:
#   --yes              no questions (the login password then comes from PKE_PASS or PKE_PASS_HASH)
#   --hostname NAME    set the host name (answers as NAME.local); default: keep it
#   --user NAME        WebUI/SSH login with sudo, created if missing (default: pkenode)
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
NODE_USER=pkenode
HOSTNAME_NEW=
APPS=
YES=0 SLIM=1 NETWORK=1 REBOOT=0 POE_PLUS=0 KEEP_BT=0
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
    --hostname) HOSTNAME_NEW=${2:?--hostname needs a name}; shift ;;
    --user) NODE_USER=${2:?--user needs a name}; shift ;;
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
[[ "$NODE_USER" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "--user: lower-case letters, digits, - and _"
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

# The login: an existing user keeps its password. A new one gets PKE_PASS / PKE_PASS_HASH or asks.
NEW_USER=0
id "$NODE_USER" >/dev/null 2>&1 || NEW_USER=1
PASS_HASH=${PKE_PASS_HASH:-}
if [ "$NEW_USER" = 1 ] && [ -z "$PASS_HASH" ] && [ -z "${PKE_PASS:-}" ]; then
  if [ "$YES" = 1 ] || [ ! -r /dev/tty ]; then
    die "user $NODE_USER does not exist: give its password in PKE_PASS (sudo PKE_PASS='...' bash $0 ...)"
  fi
  while :; do
    read -rsp "Password for the new user $NODE_USER (WebUI and SSH): " p1 </dev/tty; echo
    read -rsp "Again: " p2 </dev/tty; echo
    [ "$p1" = "$p2" ] && [ ${#p1} -ge 8 ] && break
    echo "They differ or are shorter than 8 characters, again."
  done
  PKE_PASS=$p1; unset p1 p2
fi

# Network checks (step 6): which ports become lan1/lan2, and is it safe to switch over?
wired() {   # on-board and PCIe Ethernet, not Wi-Fi, not USB, not virtual
  local d n
  for d in /sys/class/net/*; do
    n=${d##*/}
    [ -e "$d/device" ] && [ ! -e "$d/wireless" ] && [ ! -e "$d/phy80211" ] || continue
    [ "$(cat "$d/type")" = 1 ] || continue
    case "$(readlink -f "$d/device")" in */usb*) continue ;; esac
    echo "$n"
  done
}
driver() { basename "$(readlink -f "/sys/class/net/$1/device/driver")"; }
idpath() { udevadm info -q property -p "/sys/class/net/$1" 2>/dev/null | sed -n 's/^ID_PATH=//p'; }

LAN1='' LAN2=''
if [ "$NETWORK" = 1 ]; then
  mapfile -t PORTS < <(wired)
  for n in "${PORTS[@]}"; do [ "$(driver "$n")" = bcmgenet ] && LAN1=$n; done   # Raspberry Pi on-board port
  for n in "${PORTS[@]}"; do   # the others in order: lan1 if still free, then lan2 (52Pi board: the RTL8111E)
    [ "$n" = "$LAN1" ] && continue
    if [ -z "$LAN1" ]; then LAN1=$n; elif [ -z "$LAN2" ]; then LAN2=$n; fi
  done
  [ -n "$LAN1" ] || die "no wired Ethernet port found (use --no-network to keep the current network setup)"
  if [ "$IS_CM4" = 1 ] && [ -z "$LAN2" ]; then
    warn "only one wired port found. On the CM4 router board the second one is the RTL8111E (driver r8169):"
    warn "check 'dmesg | grep -i r8169' (missing firmware: firmware-realtek). Continuing with lan1 only."
  fi
  if [ "$LAN1" != lan1 ]; then   # not switched over yet
    DEV=$(ip -4 route show default 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit }}')
    if [ -n "$DEV" ] && [ "$DEV" != "$LAN1" ] && [ "$DEV" != "$LAN2" ]; then
      die "the network runs over $DEV, which the WebUI does not manage; connect a cable to $LAN1 or use --no-network"
    fi
    if [ -n "$DEV" ] && ! ip -4 -o addr show dev "$DEV" | grep -q dynamic; then
      die "$DEV has a fixed address; the node starts with DHCP. Switch it to DHCP first, or use --no-network and set the address in the WebUI later"
    fi
  fi
fi

echo "PKE node setup on $MODEL, ${PRETTY_NAME} ($ARCH)"
echo "  1. slim the OS                $([ $SLIM = 1 ] && echo yes || echo skipped)"
echo "  2. dependencies               yes"
echo "  3. WebUI from github.com/$REPO, login $NODE_USER$([ $NEW_USER = 1 ] && echo ' (new)')"
echo "  4. apps                       ${APPS:-none (install them on the Apps page)}"
echo "  5. board                      $([ $IS_CM4 = 1 ] && echo 'CM4: USB host, I2C' || { [ $IS_PI = 1 ] && echo 'Raspberry Pi: I2C' || echo 'nothing to do'; })"
if [ "$NETWORK" = 1 ]; then
  echo "  6. network                    systemd-networkd, ${LAN1} -> lan1${LAN2:+, $LAN2 -> lan2}, then reboot"
else
  echo "  6. network                    skipped"
fi
if [ "$YES" != 1 ] && [ -r /dev/tty ]; then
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

  # Unused on an appliance. Never the kernel, firmware, bootloader or raspi-config.
  # A swap file wears the eMMC/SD card: zram replaces it (step 2).
  purge_installed triggerhappy modemmanager man-db manpages manpages-dev apt-listchanges \
    unattended-upgrades rsyslog nfs-common rpcbind ntfs-3g dphys-swapfile \
    rpi-connect-lite rpicam-apps-lite rpicam-apps
  [ "$KEEP_BT" = 1 ] || purge_installed bluez pi-bluetooth bluez-firmware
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
base=https://github.com/$REPO/releases/latest/download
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

if [ "$NEW_USER" = 1 ]; then
  groups=sudo
  for g in dialout audio video i2c gpio plugdev; do getent group "$g" >/dev/null && groups+=",$g"; done
  useradd -m -s /bin/bash -G "$groups" "$NODE_USER"
  if [ -n "$PASS_HASH" ]; then
    printf '%s:%s\n' "$NODE_USER" "$PASS_HASH" | chpasswd -e
  else
    printf '%s:%s\n' "$NODE_USER" "$PKE_PASS" | chpasswd
  fi
  unset PKE_PASS PASS_HASH
  echo "created user $NODE_USER (sudo)"
else
  usermod -aG sudo "$NODE_USER"
  echo "user $NODE_USER exists: password unchanged, in group sudo"
fi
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
  if [ -f "$cfg" ]; then put_block "$cfg" <<<"$lines"; else warn "no config.txt found: board settings skipped"; fi
  # Debian's raspi-firmware regenerates config.txt; its extra lines live here
  [ -e /etc/default/raspi-firmware ] && put_block /etc/default/raspi-firmware-custom <<<"$lines"
  put /etc/modules-load.d/pke-i2c.conf <<<"i2c-dev"
fi

# ---- 6. network ---------------------------------------------------------------------------

NEED_REBOOT=0
if [ "$NETWORK" = 1 ]; then
  say "6. Network: systemd-networkd with lan1${LAN2:+ and lan2}"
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
  # stable names: the on-board port is lan1, the second wired port lan2 (as the WebUI expects)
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
  [ "$LAN1" = lan1 ] || { name_port "$LAN1" lan1; NEED_REBOOT=1; }
  [ -z "$LAN2" ] || [ "$LAN2" = lan2 ] || { name_port "$LAN2" lan2; NEED_REBOOT=1; }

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
  [ -e /etc/systemd/network/20-lan1.network ] || port_net 20-lan1.network lan1 100 "Port 1: primary network (default route preferred)"
  [ -e /etc/systemd/network/21-lan2.network ] || port_net 21-lan2.network lan2 200 "Port 2: second, independent network (default route only as fallback)"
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

  # Way back: if lan1 has no address 3 minutes after the reboot, the old setup returns.
  put /usr/local/sbin/pke-net-guard 0755 <<'EOF'
#!/bin/sh
# One-shot after pke-node-setup.sh switched the network to systemd-networkd: keeps the new setup
# when lan1 (the renamed on-board port) gets an address, otherwise restores the old one and reboots.
STATE=/var/lib/pke-node-setup BACKUP=/var/backups/pke-node-setup
i=0
while [ $i -lt 36 ]; do
  if [ -e /sys/class/net/lan1 ] && ip -4 -o addr show dev lan1 scope global | grep -q inet; then
    rm -f "$STATE/net-guard"; mv -f "$STATE/old-units" "$STATE/old-units.done"; systemctl disable pke-net-guard.service
    logger -t pke-net-guard "lan1 has an address: the new network setup stays"
    exit 0
  fi
  sleep 5; i=$((i + 1))
done
logger -t pke-net-guard "lan1 missing or without an address after 3 minutes: restoring the previous network setup"
rm -f /etc/systemd/network/10-pke-lan1.link /etc/systemd/network/10-pke-lan2.link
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
echo "WebUI:  https://$host.local:9090  (or https://<address>:9090), login $NODE_USER"
echo "Log:    $LOG"
if [ "$NEED_REBOOT" = 1 ]; then
  echo "After the reboot the ports are lan1${LAN2:+ and lan2}, managed in the WebUI. If lan1 has no address"
  echo "within 3 minutes, the previous network setup is restored and the node reboots once more."
  if [ "$REBOOT" = 1 ]; then
    booted && systemctl reboot
  elif [ "$YES" != 1 ] && [ -r /dev/tty ]; then
    read -rp "Reboot now? [Y/n] " a </dev/tty
    case "$a" in n|N|no) echo "Reboot later: sudo reboot" ;; *) booted && systemctl reboot ;; esac
  else
    echo "Reboot to finish: sudo reboot"
  fi
fi
