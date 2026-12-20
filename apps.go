package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Install recipes. Nothing is preinstalled: each app is installed on demand
// from its official source when the user presses Install.

type appInput struct {
	Label       string `json:"label"`
	Placeholder string `json:"placeholder"`
	Secret      bool   `json:"secret"`
	pattern     *regexp.Regexp
	hint        string
}

type appAction struct {
	ID     string    `json:"id"`
	Label  string    `json:"label"`
	Input  *appInput `json:"input,omitempty"`
	script string
}

// resources: estimates for the Enzo (i.MX6Q, 2 GB RAM, 16 GB SD card)
type resources struct {
	RAM  string `json:"ram"`
	Disk string `json:"disk"`
	CPU  string `json:"cpu"`
}

type app struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Ports       []string    `json:"ports"`
	WebPort     string      `json:"webPort,omitempty"` // "80/admin/" -> link on the device address
	WebScheme   string      `json:"webScheme,omitempty"`
	WebPath     string      `json:"webPath,omitempty"` // served by this WebUI at /apps/<id>/ (see proxy)
	Res         resources   `json:"resources"`
	Note        string      `json:"note,omitempty"`
	Available   bool        `json:"available"`
	Actions     []appAction `json:"actions"`
	Updatable   bool        `json:"updatable"` // has an update script
	marker      []string    // any of these paths exists -> installed
	service     string
	check       string // prints "<installed> <latest>" (see updates.go)
	update      string // updates the app in place
	proxy       string // "127.0.0.1:port": the app's local web interface, shown at WebPath for admins only
	install     string
	remove      string
}

// common shell prelude for every script
const prelude = `set -eo pipefail
export DEBIAN_FRONTEND=noninteractive
step() { echo; echo "==> $*"; }
need() {
  local miss=()
  for p in "$@"; do dpkg -s "$p" >/dev/null 2>&1 || miss+=("$p"); done
  if [ ${#miss[@]} -gt 0 ]; then
    step "Installing ${miss[*]}"
    apt-get update -q
    apt-get install -y --no-install-recommends "${miss[@]}"
  fi
}
# "<installed> <candidate>" of a Debian package
aptver() {
  apt-cache policy "$1" 2>/dev/null | awk '$1 == "Installed:" { i = $2 } $1 == "Candidate:" { c = $2 }
    END { print (i == "" ? "?" : i), (c == "" ? "?" : c) }'
}
# upgrades only these packages; changed configuration files are kept
upgrade_pkgs() {
  step "Upgrading $*"
  apt-get update -q
  apt-get install -y --only-upgrade -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold "$@"
}
purge_installed() {
  local have=()
  for p in "$@"; do dpkg -s "$p" >/dev/null 2>&1 && have+=("$p"); done
  if [ ${#have[@]} -gt 0 ]; then
    step "Removing ${have[*]}"
    apt-get purge -y --autoremove "${have[@]}"
  fi
}
`

var passwordInput = &appInput{Label: "New password", Placeholder: "at least 8 characters", Secret: true,
	pattern: regexp.MustCompile(`^[^\x00-\x1f]{8,64}$`), hint: "8 to 64 characters"}

// iPerf3 client: "host" or "host:port"; the script splits it.
var iperfHostInput = &appInput{Label: "iPerf3 server", Placeholder: "192.168.1.20 or host.example:5201",
	pattern: regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`), hint: "a host name or IPv4 address, optionally with :port"}

const iperfClient = `host=${INPUT%%:*}; port=5201
case "$INPUT" in *:*) port=${INPUT##*:} ;; esac
step "iPerf3 test against $host port $port"
iperf3 --forceflush -c "$host" -p "$port"`

var ztNetInput = &appInput{Label: "Network ID", Placeholder: "16 hex digits, e.g. 8056c2e21c000001",
	pattern: regexp.MustCompile(`^[0-9a-f]{16}$`), hint: "16 lowercase hex digits"}

// Node-RED's official installer, which also updates
const nodeRedInstaller = `step "Running the official Node-RED installer (takes several minutes)"
curl -fsSL https://github.com/node-red/linux-installers/releases/latest/download/install-update-nodered-deb -o /tmp/nodered-install.sh
bash /tmp/nodered-install.sh --confirm-install --confirm-root --skip-pi --no-init --nodered-user=nodered
rm -f /tmp/nodered-install.sh`

// AVAkiOSC: its app files, straight from the repository (the installer has no version)
const avakioscFiles = `u=https://raw.githubusercontent.com/DHPKE/AVAkiOSC/main
fetch_avakiosc() {
  for f in app/avakiosc.py app/webadmin.py app/screensaver.html app/nodeapps.py app/install-node.sh electron/webadmin/pke-logo.svg; do
    wget -q --no-hsts --tries=3 --timeout=60 -O "$1/${f##*/}" "$u/$f"
  done
}
hash_avakiosc() { (cd "$1" && cat avakiosc.py webadmin.py screensaver.html nodeapps.py install-node.sh pke-logo.svg 2>/dev/null) | sha256sum | cut -c1-12; }`

// AVAkiOSC's own installer does install, update and remove: it records everything it adds or
// changes (/var/lib/avakiosc-install) and --uninstall undoes exactly that.
const avakioscInstaller = `avk_installer() {
  wget -q --no-hsts --tries=3 --timeout=60 -O /tmp/setup-avakiosc.sh https://raw.githubusercontent.com/DHPKE/AVAkiOSC/main/Debian-installer/setup-avakiosc.sh
}`

// AvaScan: its installer from the latest release installs, or updates to that release.
const avascanInstall = `need curl ca-certificates
step "Getting the latest AvaScan release from github.com/DHPKE/AvaScanPorts"
curl -fsSL --retry 3 -o /tmp/avascan-install.sh https://github.com/DHPKE/AvaScanPorts/releases/latest/download/install.sh
sh /tmp/avascan-install.sh </dev/null
rm -f /tmp/avascan-install.sh`

var apps = []*app{
	{
		ID: "pihole", Name: "Pi-hole", Available: true,
		Description: "DNS server with ad and tracker blocking for the whole network, with its own admin page.",
		Ports:       []string{"53/udp", "53/tcp", "80/tcp"}, WebPort: "80/admin/", WebScheme: "http",
		Res:    resources{RAM: "35-60 MB", Disk: "about 120 MB, plus the query log (up to a few hundred MB)", CPU: "under 2 %, short peaks when block lists update"},
		Note:   "Turns off the systemd-resolved stub listener so Pi-hole can use port 53. Answers DNS queries on lan1 and lan2.",
		marker: []string{"/usr/local/bin/pihole"}, service: "pihole-FTL",
		check: `[ -f /etc/pihole/versions ] || { echo "? ?"; exit 0; }
pihole updatechecker >/dev/null 2>&1 || true
v() { x=$(sed -n "s/^$1=//p" /etc/pihole/versions | tr -d '"' | head -n 1); echo "${x:-?}"; }
echo "$(v CORE_VERSION)/$(v WEB_VERSION)/$(v FTL_VERSION) $(v GITHUB_CORE_VERSION)/$(v GITHUB_WEB_VERSION)/$(v GITHUB_FTL_VERSION)"`,
		update: `step "Running the Pi-hole updater (core, web interface and FTL)"
pihole -up </dev/null`,
		install: `need curl ca-certificates
step "Freeing port 53 (systemd-resolved stub listener off)"
mkdir -p /etc/systemd/resolved.conf.d
printf '[Resolve]\nDNSStubListener=no\n' > /etc/systemd/resolved.conf.d/enzo-pihole.conf
systemctl restart systemd-resolved
ln -sf /run/systemd/resolve/resolv.conf /etc/resolv.conf
step "Preparing unattended settings"
mkdir -p /etc/pihole
[ -f /etc/pihole/setupVars.conf ] || cat > /etc/pihole/setupVars.conf <<'EOF'
PIHOLE_INTERFACE=lan1
PIHOLE_DNS_1=1.1.1.1
PIHOLE_DNS_2=9.9.9.9
QUERY_LOGGING=true
INSTALL_WEB_SERVER=true
INSTALL_WEB_INTERFACE=true
LIGHTTPD_ENABLED=true
CACHE_SIZE=10000
DNS_FQDN_REQUIRED=true
DNS_BOGUS_PRIV=true
DNSMASQ_LISTENING=all
BLOCKING_ENABLED=true
EOF
step "Running the official Pi-hole installer"
curl -fsSL https://install.pi-hole.net -o /tmp/pihole-install.sh
PIHOLE_SKIP_OS_CHECK=true bash /tmp/pihole-install.sh --unattended
rm -f /tmp/pihole-install.sh
PW=$(head -c 64 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | cut -c1-14)
pihole setpassword "$PW" >/dev/null 2>&1 || pihole -a -p "$PW" >/dev/null
step "Pi-hole is installed. Admin page: http://<this device>/admin/"
echo "Admin password: $PW  (change it with 'Set admin password')"`,
		remove: `step "Removing Pi-hole"
if command -v pihole >/dev/null; then yes | pihole uninstall || true; fi
rm -rf /etc/pihole /opt/pihole /var/www/html/admin
rm -f /etc/systemd/resolved.conf.d/enzo-pihole.conf
systemctl restart systemd-resolved
ln -sf /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf
step "Pi-hole removed, systemd-resolved is the local DNS resolver again."`,
		Actions: []appAction{{ID: "password", Label: "Set admin password", Input: passwordInput,
			script: `pihole setpassword "$INPUT" >/dev/null 2>&1 || pihole -a -p "$INPUT" >/dev/null
step "Pi-hole admin password changed."`}},
	},
	{
		ID: "mosquitto", Name: "Mosquitto", Available: true,
		Description: "MQTT broker (Eclipse Mosquitto) for control systems, Node-RED and IoT devices.",
		Ports:       []string{"1883/tcp"}, Res: resources{RAM: "3-5 MB", Disk: "about 2 MB", CPU: "under 1 %"},
		Note:   "Listens on port 1883 on all interfaces and accepts clients without a password on the local network.",
		marker: []string{"/usr/sbin/mosquitto"}, service: "mosquitto",
		check:  `aptver mosquitto`,
		update: `upgrade_pkgs mosquitto mosquitto-clients`,
		install: `need mosquitto mosquitto-clients
cat > /etc/mosquitto/conf.d/enzo.conf <<'EOF'
# Written by enzo-webui: MQTT on all interfaces, port 1883, no password.
listener 1883
allow_anonymous true
EOF
systemctl enable mosquitto
systemctl restart mosquitto
step "Mosquitto runs on port 1883."`,
		remove: `systemctl disable --now mosquitto || true
purge_installed mosquitto mosquitto-clients
rm -rf /etc/mosquitto
step "Mosquitto removed."`,
	},
	{
		ID: "nodered", Name: "Node-RED", Available: true,
		Description: "Flow-based programming for control, automation and integrations (OSC, MQTT, serial, HTTP).",
		Ports:       []string{"1880/tcp"}, WebPort: "1880/", WebScheme: "http",
		Res:    resources{RAM: "100 MB idle (measured), 150-300 MB with larger flows", Disk: "about 350 MB (measured: Node.js 188 MB + Node-RED 163 MB)", CPU: "0 % idle, depends on the flows"},
		Note:   "Uses the official Node-RED installer (Node.js from NodeSource). Runs as the user 'nodered', which may use the RS-232 port and the sound card.",
		marker: []string{"/usr/bin/node-red", "/usr/local/bin/node-red"}, service: "nodered",
		check: `cur=$(node -p 'require(process.argv[1]).version' "$(npm root -g 2>/dev/null)/node-red/package.json" 2>/dev/null)
lat=$(npm view node-red version 2>/dev/null | tail -n 1)
echo "${cur:-?} ${lat:-?}"`,
		update: `need curl ca-certificates
` + nodeRedInstaller + `
systemctl try-restart nodered || true`,
		install: `need curl ca-certificates sudo
id -u nodered >/dev/null 2>&1 || useradd -m -s /bin/bash -G dialout,audio nodered
` + nodeRedInstaller + `
systemctl enable nodered
systemctl restart nodered
step "Node-RED is installed: http://<this device>:1880"`,
		remove: `systemctl disable --now nodered || true
rm -f /lib/systemd/system/nodered.service /etc/systemd/system/nodered.service
systemctl daemon-reload
command -v npm >/dev/null && npm uninstall -g node-red || true
rm -f /usr/bin/node-red-start /usr/bin/node-red-stop /usr/bin/node-red-restart /usr/bin/node-red-reload /usr/bin/node-red-log
purge_installed nodejs nsolid
rm -f /etc/apt/sources.list.d/nodesource.list /etc/apt/sources.list.d/nodesource.sources /etc/apt/keyrings/nodesource.gpg /etc/apt/preferences.d/nodejs.pref
step "Node-RED removed. Flows stay in the user's ~/.node-red folder."`,
	},
	{
		ID: "avascan", Name: "AvaScan", Available: true,
		Description: "Network scanner for live production networks (Dante, AES67, NMOS, PTP, Art-Net, sACN, LLDP, VLANs), with test servers and clients and a packet analyzer.",
		Ports:       []string{"none on the network (opens inside this WebUI)"}, WebPath: "/apps/avascan/",
		Res: resources{RAM: "10-60 MB (more while recording packets)", Disk: "about 17 MB", CPU: "5-30 % of one core while scanning, depending on the traffic"},
		Note: "The AvaScan web edition from github.com/DHPKE/AvaScanPorts. It opens inside this WebUI (Apps > AvaScan in the sidebar), for admins only. " +
			"Its test servers (MQTT, iPerf3, HTTP, TFTP, ...) open only the ports you start them on: choose ports Mosquitto or iPerf3 do not use, and allow them in the firewall. " +
			"Updates come from its releases.",
		marker: []string{"/usr/local/bin/avascan-web"}, service: "avascan-web", proxy: "127.0.0.1:8090",
		check: `cur=$(cat /usr/local/share/avascan-web/VERSION 2>/dev/null)
lat=$(curl -fsSL --max-time 20 https://github.com/DHPKE/AvaScanPorts/releases/latest/download/VERSION 2>/dev/null | head -n 1)
echo "${cur:-?} ${lat:-?}"`,
		update: avascanInstall,
		install: avascanInstall + `
step "AvaScan is installed: Apps > AvaScan in the sidebar"`,
		remove: `step "Removing AvaScan"
systemctl disable --now avascan-web.service 2>/dev/null || true
rm -f /etc/systemd/system/avascan-web.service /usr/local/bin/avascan-web
rm -rf /usr/local/share/avascan-web /var/lib/avascan
systemctl daemon-reload
if id avascan >/dev/null 2>&1; then userdel avascan; fi
step "AvaScan removed."`,
	},
	{
		ID: "avakiosc", Name: "AVAkiOSC", Available: true,
		Description: "OSC/UDP-controlled full-screen browser kiosk on the HDMI output, with a web admin page.",
		Ports:       []string{"8080/tcp", "9000/udp", "9100/udp"}, WebPort: "8080/", WebScheme: "http",
		Res: resources{RAM: "150-300 MB (WPE WebKit straight on HDMI, no X server)", Disk: "about 500 MB (WPE WebKit, Python, Node.js runtime for Node.js apps)", CPU: "20-100 % of one or more cores, depending on the web page"},
		Note: "Uses the AVAkiOSC Debian installer in appliance mode: it picks the browser from the hardware (WPE WebKit on the Enzo), shows it full screen on HDMI and checks that its picture really reaches the HDMI output. " +
			"Creates the user 'kiosk' (locked password) with autologin on the HDMI console. Time zone, locale and time sync stay as they are. " +
			"Remove takes away everything the install added and restores what it changed. Default web admin login admin/changeme - change it.",
		marker: []string{"/etc/systemd/system/avakiosc.service"}, service: "avakiosc",
		check: avakioscFiles + `
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
fetch_avakiosc "$t" || { echo "$(hash_avakiosc /opt/avakiosc/app) ?"; exit 0; }
echo "$(hash_avakiosc /opt/avakiosc/app) $(hash_avakiosc "$t")"`,
		update: `need wget ca-certificates
` + avakioscInstaller + `
step "Downloading the latest AVAkiOSC installer"
avk_installer
step "Updating the AVAkiOSC app and service files (settings are kept)"
bash /tmp/setup-avakiosc.sh --update
rm -f /tmp/setup-avakiosc.sh`,
		install: `need wget ca-certificates
` + avakioscInstaller + `
step "Downloading the AVAkiOSC installer"
avk_installer
step "Running it: hardware check, browser, services, HDMI check (takes a while)"
rc=0
bash /tmp/setup-avakiosc.sh --appliance --yes || rc=$?
rm -f /tmp/setup-avakiosc.sh
if [ "$rc" -ne 0 ]; then step "AVAkiOSC could not be installed (the system was put back as it was)"; exit "$rc"; fi
step "AVAkiOSC is installed and shows its page on HDMI; web admin: http://<this device>:8080"`,
		remove: `if [ -f /var/lib/avakiosc-install/setup-avakiosc.sh ]; then
  step "Removing AVAkiOSC with its install record (everything it added, everything it changed)"
  bash /var/lib/avakiosc-install/setup-avakiosc.sh --uninstall
  exit 0
fi
step "No install record (installed by an older installer): removing the known parts"
systemctl disable --now avakiosc.service avakiosc-webadmin.service || true
rm -f /etc/systemd/system/avakiosc.service /etc/systemd/system/avakiosc-webadmin.service
rm -f /etc/systemd/system/getty@tty1.service.d/override.conf
for t in 2 3 4 5 6; do systemctl unmask getty@tty$t.service || true; done
systemctl daemon-reload
rm -rf /opt/avakiosc /etc/avakiosc /etc/chromium/policies/managed/avakiosc_policies.json /etc/opt/chrome/policies/managed/avakiosc_policies.json /etc/sudoers.d/kiosk-limited
if id kiosk >/dev/null 2>&1; then pkill -u kiosk || true; sleep 2; userdel -r kiosk || true; fi
purge_installed chromium xserver-xorg xserver-xorg-legacy xinit openbox x11-xserver-utils unclutter xdotool x11-utils xinput onboard dconf-cli xprintidle
systemctl restart getty@tty1 || true
step "AVAkiOSC removed."`,
	},
	{
		ID: "avantp", Name: "AvaNTPServerPorts", Available: true,
		Description: "NTP time server with timecode (Art-Net, MIDI over RTP) for show networks, with its own web interface on port 8443.",
		Ports:       []string{"8443/tcp", "123/udp", "5004/udp", "5005/udp"}, WebPort: "8443/", WebScheme: "https",
		Res: resources{RAM: "50-80 MB (Python services + chrony)", Disk: "about 40 MB (Python, chrony)", CPU: "1-3 % (timecode at 25-30 fps)"},
		Note: "The Enzo edition of AVAntpServer (its folder SlimPorts-AvaScan): network, VLANs and firewall stay with this WebUI; pick the interfaces for NTP and timecode in its INTERFACES tab. " +
			"Sends Art-Net on UDP 6454. Replaces systemd-timesyncd with chrony. Set its admin password with 'Set admin password' first.",
		marker: []string{"/opt/avantp/avantp"}, service: "avantp-web",
		check: `cur=$(cat /opt/avantp/VERSION 2>/dev/null)
lat=$(curl -fsSL --max-time 20 "https://api.github.com/repos/DHPKE/AVAntpServer/commits?sha=main&path=SlimPorts-AvaScan&per_page=1" 2>/dev/null |
  sed -n 's/^ *"sha": *"\([0-9a-f]\{7,40\}\)".*/\1/p' | head -n 1)
echo "${cur:-?} ${lat:-?}"`,
		update: `step "Running its own updater"
sh /opt/avantp/deploy/update.sh </dev/null`,
		// the same clone its own updater (UPDATE NOW) uses when root owns it. The app is the folder SlimPorts-AvaScan of
		// AVAntpServer; the appliance at the top of that repository is never installed here (it would take over the network).
		install: `need git ca-certificates
src=/root/AvaNTPServerPorts-src
step "Getting AvaNTPServerPorts (AVAntpServer/SlimPorts-AvaScan) from GitHub into $src"
rm -rf "$src"
git clone https://github.com/DHPKE/AVAntpServer "$src"
step "Running its installer"
sh "$src/SlimPorts-AvaScan/deploy/install.sh" </dev/null
step "AvaNTPServerPorts is installed: https://<this device>:8443"
echo "Set its admin password with 'Set admin password'."`,
		remove: `step "Removing AvaNTPServerPorts (its uninstaller brings systemd-timesyncd back)"
sh /opt/avantp/deploy/uninstall.sh </dev/null
rm -rf /root/AvaNTPServerPorts-src
step "AvaNTPServerPorts removed."`,
		Actions: []appAction{{ID: "password", Label: "Set admin password", Input: passwordInput,
			script: `printf '%s\n%s\n' "$INPUT" "$INPUT" | /usr/local/sbin/avantp-passwd --stdin admin >/dev/null
step "Password for 'admin' set."`}},
	},
	{
		ID: "iperf3", Name: "iPerf3", Available: true,
		Description: "Network throughput test: a server other devices can measure against, and a client to test against another iPerf3 server.",
		Ports:       []string{"5201/tcp", "5201/udp"}, Res: resources{RAM: "2-5 MB", Disk: "about 1 MB", CPU: "0 % idle, one core during a test"},
		Note:   "The server runs only while it is started. Both switch ports share one 100 Mbit/s link to the processor, so expect up to about 94 Mbit/s.",
		marker: []string{"/usr/bin/iperf3"}, service: "iperf3",
		check:  `aptver iperf3`,
		update: `upgrade_pkgs iperf3`,
		install: `echo "iperf3 iperf3/start_daemon boolean false" | debconf-set-selections
need iperf3
systemctl disable --now iperf3 2>/dev/null || true
step "iPerf3 is installed. Press Start to run the server on port 5201."`,
		remove: `systemctl disable --now iperf3 2>/dev/null || true
purge_installed iperf3
step "iPerf3 removed."`,
		Actions: []appAction{
			{ID: "upload", Label: "Test upload", Input: iperfHostInput, script: iperfClient + ` -t 10`},
			{ID: "download", Label: "Test download", Input: iperfHostInput, script: iperfClient + ` -t 10 -R`},
			{ID: "bidir", Label: "Test both directions", Input: iperfHostInput, script: iperfClient + ` -t 10 --bidir`},
			{ID: "udp", Label: "UDP test (50 Mbit/s)", Input: iperfHostInput, script: iperfClient + ` -t 10 -u -b 50M`},
		},
	},
	{
		ID: "tailscale", Name: "Tailscale", Available: true,
		Description: "Remote access over a private WireGuard network (tailnet), without opening ports.",
		Ports:       []string{"41641/udp"}, Res: resources{RAM: "25-40 MB", Disk: "about 45 MB", CPU: "about 0 % idle; VPN traffic is limited to roughly 30-50 Mbit/s by the CPU"},
		Note:   "After installing, use 'Log in' and open the link it shows, or connect with an auth key.",
		marker: []string{"/usr/sbin/tailscaled"}, service: "tailscaled",
		check:  `aptver tailscale`,
		update: `upgrade_pkgs tailscale`,
		install: `need curl ca-certificates
step "Running the official Tailscale installer"
curl -fsSL https://tailscale.com/install.sh -o /tmp/tailscale-install.sh
sh /tmp/tailscale-install.sh
rm -f /tmp/tailscale-install.sh
systemctl enable --now tailscaled
step "Tailscale is installed. Use 'Log in' to add this device to your tailnet."`,
		remove: `tailscale logout 2>/dev/null || true
systemctl disable --now tailscaled || true
purge_installed tailscale
rm -f /etc/apt/sources.list.d/tailscale.list /usr/share/keyrings/tailscale-archive-keyring.gpg
rm -rf /var/lib/tailscale
step "Tailscale removed."`,
		Actions: []appAction{
			{ID: "login", Label: "Log in", script: `step "Requesting a login link (open it in your browser)"
tailscale up --timeout=30s || true
tailscale status || true`},
			{ID: "authkey", Label: "Connect with auth key", Input: &appInput{Label: "Auth key", Placeholder: "tskey-auth-...", Secret: true,
				pattern: regexp.MustCompile(`^tskey-[A-Za-z0-9_-]{10,200}$`), hint: "a key starting with tskey-"},
				script: `tailscale up --auth-key="$INPUT" --timeout=60s
tailscale status`},
			{ID: "status", Label: "Status", script: `tailscale status || true; echo; tailscale ip || true`},
			{ID: "logout", Label: "Log out", script: `tailscale logout; step "Logged out of the tailnet."`},
		},
	},
	{
		ID: "zerotier", Name: "ZeroTier", Available: true,
		Description: "Virtual Ethernet network across sites (ZeroTier One).",
		Ports:       []string{"9993/udp"}, Res: resources{RAM: "10-20 MB", Disk: "about 10 MB", CPU: "about 0 % idle; VPN traffic is limited to roughly 30-50 Mbit/s by the CPU"},
		Note:   "The installer script is checked against ZeroTier's GPG signature before it runs. Join a network with its 16-digit ID, then authorize the device in ZeroTier Central.",
		marker: []string{"/usr/sbin/zerotier-one"}, service: "zerotier-one",
		check:  `aptver zerotier-one`,
		update: `upgrade_pkgs zerotier-one`,
		install: `need curl ca-certificates gnupg
step "Fetching and verifying the ZeroTier installer"
export GNUPGHOME=$(mktemp -d)
curl -fsSL 'https://raw.githubusercontent.com/zerotier/ZeroTierOne/main/doc/contact%40zerotier.com.gpg' | gpg --batch --import
curl -fsSL https://install.zerotier.com/ -o /tmp/zt.asc
gpg --batch --output /tmp/zt.sh --decrypt /tmp/zt.asc
rm -rf "$GNUPGHOME" /tmp/zt.asc
step "Running it"
bash /tmp/zt.sh
rm -f /tmp/zt.sh
systemctl enable --now zerotier-one
step "ZeroTier is installed. Use 'Join network'."`,
		remove: `systemctl disable --now zerotier-one || true
purge_installed zerotier-one
rm -f /etc/apt/sources.list.d/zerotier.list /usr/share/keyrings/zerotier*.gpg
rm -rf /var/lib/zerotier-one
step "ZeroTier removed."`,
		Actions: []appAction{
			{ID: "join", Label: "Join network", Input: ztNetInput, script: `zerotier-cli join "$INPUT"
sleep 3; zerotier-cli listnetworks
step "Authorize this device in ZeroTier Central (my.zerotier.com) if the network is private."`},
			{ID: "leave", Label: "Leave network", Input: ztNetInput, script: `zerotier-cli leave "$INPUT"; zerotier-cli listnetworks`},
			{ID: "status", Label: "Status", script: `zerotier-cli info; zerotier-cli listnetworks`},
		},
	},
}

// ---- state ----

type appView struct {
	*app
	Installed bool     `json:"installed"`
	Running   bool     `json:"running"`
	Enabled   bool     `json:"enabled"`
	Conflicts []string `json:"conflicts"`
	Update    *verInfo `json:"update,omitempty"` // from the last update check
}

func init() {
	for _, a := range apps {
		a.Updatable = a.update != ""
	}
}

func (a *app) installed() bool {
	return slices.ContainsFunc(a.marker, func(p string) bool { _, err := os.Stat(p); return err == nil })
}

func unitState(verb, unit string) bool {
	if unit == "" {
		return false
	}
	return exec.Command("systemctl", "--quiet", verb, unit).Run() == nil
}

func appByID(id string) *app {
	for _, a := range apps {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (s *server) handleAppsList(w http.ResponseWriter, _ *http.Request, _ *session) {
	upd := s.updates.status()
	views := make([]appView, 0, len(apps))
	inst := map[string]bool{}
	for _, a := range apps {
		inst[a.ID] = a.installed()
	}
	for _, a := range apps {
		v := appView{app: a, Installed: inst[a.ID], Conflicts: []string{}}
		if v.Installed {
			v.Running = unitState("is-active", a.service)
			v.Enabled = unitState("is-enabled", a.service)
			if u, ok := upd.Apps[a.ID]; ok {
				v.Update = &u
			}
		}
		for _, b := range apps {
			if b == a || !inst[b.ID] {
				continue
			}
			for _, p := range a.Ports {
				if slices.Contains(b.Ports, p) {
					v.Conflicts = append(v.Conflicts, b.Name+" ("+p+")")
				}
			}
		}
		views = append(views, v)
	}
	s.apps.mu.Lock()
	cur := s.apps.current
	s.apps.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"apps": views, "runningJob": cur, "checked": upd.Checked})
}

// ---- jobs ----

type job struct {
	ID       string    `json:"id"`
	App      string    `json:"app"`
	Action   string    `json:"action"`
	Started  time.Time `json:"started"`
	Running  bool      `json:"running"`
	ExitCode int       `json:"exitCode"`
	mu       sync.Mutex
	lines    []string
	dropped  int                    // lines trimmed from the front; line numbers stay absolute
	report   func(line string) bool // takes "@@" lines out of the log (see updates.go)
}

const maxJobLines = 4000

func (j *job) add(line string) {
	j.mu.Lock()
	if len(j.lines) >= maxJobLines {
		cut := len(j.lines) - maxJobLines/2
		j.lines = slices.Clone(j.lines[cut:])
		j.dropped += cut
	}
	j.lines = append(j.lines, line)
	j.mu.Unlock()
}

type appManager struct {
	mu      sync.Mutex
	jobs    map[string]*job
	current string // id of the running job, "" if none
}

func newAppManager() *appManager { return &appManager{jobs: map[string]*job{}} }

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07]*\x07|[\x00-\x08\x0b\x0c\x0e-\x1f]`)

// splitLines splits on \n and \r so progress output does not merge into one line.
func splitLines(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (m *appManager) start(appID, action, script, input string) (*job, error) {
	return m.startJob(appID, action, script, input, nil)
}

// startJob runs script as root; report, if set, receives the job's "@@" lines.
func (m *appManager) startJob(appID, action, script, input string, report func(string) bool) (*job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != "" {
		return nil, errBusy
	}
	j := &job{ID: randomHex(8), App: appID, Action: action, Started: time.Now(), Running: true, report: report}
	m.jobs[j.ID] = j
	m.current = j.ID
	for id, old := range m.jobs { // keep the job list short
		if id != j.ID && time.Since(old.Started) > 24*time.Hour {
			delete(m.jobs, id)
		}
	}
	go m.run(j, script, input)
	return j, nil
}

func (m *appManager) run(j *job, script, input string) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", prelude+script)
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root", "LANG=C.UTF-8", "TERM=dumb", "DEBIAN_FRONTEND=noninteractive",
		"INPUT=" + input,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	j.add("$ " + j.App + " " + j.Action)
	err := cmd.Start()
	if err == nil {
		go func() { _ = cmd.Wait(); pw.Close() }()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		sc.Split(splitLines)
		for sc.Scan() {
			line := ansiRe.ReplaceAllString(sc.Text(), "")
			if j.report != nil && j.report(line) {
				continue
			}
			if strings.TrimSpace(line) != "" {
				j.add(line)
			}
		}
	}
	code := 0
	if err != nil {
		j.add("error: " + err.Error())
		code = -1
	} else if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() == context.DeadlineExceeded {
		j.add("error: stopped after 90 minutes")
	}
	j.mu.Lock()
	j.Running, j.ExitCode = false, code
	j.mu.Unlock()
	m.mu.Lock()
	m.current = ""
	m.mu.Unlock()
}

type busyError struct{}

func (busyError) Error() string {
	return "Another installation is still running. Wait until it has finished."
}

var errBusy = busyError{}

func (s *server) handleAppAction(w http.ResponseWriter, r *http.Request, _ *session) {
	a := appByID(r.PathValue("id"))
	if a == nil {
		fail(w, http.StatusNotFound, "unknown app")
		return
	}
	var req struct {
		Input string `json:"input"`
	}
	if r.ContentLength > 0 {
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
	}
	action := r.PathValue("action")
	installed := a.installed()
	var script string
	switch action {
	case "install":
		if !a.Available {
			fail(w, http.StatusBadRequest, a.Name+" cannot be installed yet.")
			return
		}
		if installed {
			fail(w, http.StatusBadRequest, a.Name+" is already installed.")
			return
		}
		script = a.install
	case "remove":
		if !installed {
			fail(w, http.StatusBadRequest, a.Name+" is not installed.")
			return
		}
		script = a.remove
	case "start", "stop", "restart": // start/stop also switch starting at boot on/off
		if !installed || a.service == "" {
			fail(w, http.StatusBadRequest, a.Name+" is not installed.")
			return
		}
		verb := map[string]string{"start": "enable --now", "stop": "disable --now", "restart": "restart"}[action]
		script = "systemctl " + verb + " " + a.service + "\nsystemctl --no-pager status " + a.service + " | head -5 || true"
	case "update":
		if !installed || a.update == "" {
			fail(w, http.StatusBadRequest, a.Name+" is not installed.")
			return
		}
		j, err := s.apps.startJob(a.ID, action, appUpdateScript(a), "", s.updates.report)
		if err != nil {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": j.ID})
		return
	case "logs":
		if !installed || a.service == "" {
			fail(w, http.StatusBadRequest, a.Name+" is not installed.")
			return
		}
		script = "journalctl -u " + a.service + " -n 200 --no-pager -o short-iso"
	default:
		i := slices.IndexFunc(a.Actions, func(x appAction) bool { return x.ID == action })
		if i < 0 || !installed {
			fail(w, http.StatusBadRequest, "unknown action")
			return
		}
		act := a.Actions[i]
		if act.Input != nil && !act.Input.pattern.MatchString(req.Input) {
			fail(w, http.StatusBadRequest, act.Input.Label+": "+act.Input.hint)
			return
		}
		if act.Input == nil {
			req.Input = ""
		}
		script = act.script
	}
	j, err := s.apps.start(a.ID, action, script, req.Input)
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j.ID})
}

func (s *server) handleJob(w http.ResponseWriter, r *http.Request, _ *session) {
	s.apps.mu.Lock()
	j := s.apps.jobs[r.PathValue("id")]
	s.apps.mu.Unlock()
	if j == nil {
		fail(w, http.StatusNotFound, "unknown job")
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	j.mu.Lock()
	i := min(max(from-j.dropped, 0), len(j.lines))
	lines := slices.Clone(j.lines[i:])
	resp := map[string]any{"id": j.ID, "app": j.App, "action": j.Action, "running": j.Running,
		"exitCode": j.ExitCode, "lines": lines, "next": j.dropped + len(j.lines)}
	j.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}
