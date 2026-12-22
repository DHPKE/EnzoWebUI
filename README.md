# PKE Node WebUI

The web interface of PKE nodes running Debian 13: network ports and VLANs,
firewall, users, apps on demand and system settings, on
`https://<device>:9090`. One Go binary with the pages built in, for 32-bit and
64-bit ARM. It runs on a Raspberry Pi, for example a CM4 on the 52Pi CM4 Router
Board, set up with `pke-node-setup.sh` (below), and on the two AMX Enzos, which
have their own SD card image.

## Ports: separate or switch

The wired ports are `lan1` ... `lanN`. With two or more ports, **Network → Port
mode** switches between

- **Separate ports**: each port is its own network interface with its own
  address, VLANs and firewall zone, and nothing passes between them;
- **Switch**: all ports join one bridge (`br0`) with one address; devices on any
  port are in the same network, VLAN-tagged traffic passes through, STP is on.

Switching back takes the ports out of the bridge and restores their own
settings. Like every network change, it is undone after 2 minutes unless you
confirm it from the new address.

## Raspberry Pi: setup script

Start from Raspberry Pi OS Lite (64-bit, based on Debian 13) or Debian 13 for the
Raspberry Pi, with SSH and a network cable on the on-board port. Then:

```sh
curl -fsSLO https://github.com/DHPKE/EnzoWebUI/releases/latest/download/pke-node-setup.sh
sudo bash pke-node-setup.sh            # --help lists the options
```

It shows what it will do and asks first, then:

1. slims the OS: no documentation or man pages, no swap file, no unused
   services (Bluetooth too, unless `--keep-bluetooth`), only the running kernel
   and no kernel headers, no Wi-Fi firmware for USB adapters, no camera or
   video-codec drivers (HDMI stays). On a Pi 3 this freed 1.3 GB of storage;
2. installs what the node needs: nftables, zram swap (unless the OS has its own,
   as Raspberry Pi OS does), a persistent but capped journal, the hardware watchdog;
3. installs the WebUI from the latest release (checksums verified). It logs in
   with the Pi's own users (members of `sudo`, e.g. the one set in Raspberry Pi
   Imager); the script creates no user and sets no password;
4. installs apps only when named with `--apps`, otherwise use the Apps page;
5. sets up the board: I2C (OLED), and USB host mode on a CM4;
6. hands the network from NetworkManager to systemd-networkd and -resolved (DNS,
   mDNS for `<hostname>.local`) and names the wired ports `lan1` ... `lanN` (up
   to 8): the on-board port is `lan1`, then PCIe ports (the CM4
   router board's RTL8111E), then USB adapters, each by its position, so the names
   stay put. The WebUI shows every port with its own address, VLANs and firewall
   zone; switch mode bridges all of them in software. One port with VLANs works
   as well. Then it reboots. If the port you are connected through has no address
   within 3 minutes, the previous network setup is restored and the Pi reboots
   once more. The WebUI keeps the DHCP client identity
   NetworkManager used (the MAC), so the Pi keeps its address.

Running it again is safe; a log is kept in `/var/log/pke-node-setup.log`.
AvaScan runs on 32-bit (armhf) and 64-bit ARM (arm64); its installer picks the build.

Login uses the device's Linux accounts; only members of the `sudo` group can
change anything.

## Updates

Every push to `main` is tested, built for 32-bit and 64-bit ARM and published
as a release (`enzo-webui-armv7`, `enzo-webui-arm64`, `pke-node-setup.sh`,
`VERSION`, `SHA256SUMS`). Each device fetches the build for its processor:
**System → Updates → Update WebUI**. The device downloads the latest release,
checks the checksums, swaps the binary and restarts the WebUI; if the new
version does not answer within about 20 seconds, the previous one is put back.

The repository it updates from is set with `-update-repo owner/name`
(see `updateRepo` in `updates.go`).

The Apps page checks the installed apps for updates and updates them from
where they came from: Debian packages, Pi-hole's updater, the Node-RED
installer, or the apps' GitHub repositories and releases.

## Building

```sh
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags "-s -w -X main.version=dev" -o enzo-webui .
```

It runs as root (it edits the network configuration and installs packages):
`enzo-webui -listen :9090 -state /var/lib/enzo-webui`.
