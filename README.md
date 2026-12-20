# Enzo WebUI

The web interface of the AMX Enzo (NMX-MM-1000) running Debian 13: network
ports and VLANs, firewall, users, apps on demand and system settings, on
`https://<device>:9090`. One Go binary with the pages built in.

Login uses the device's Linux accounts; only members of the `sudo` group can
change anything.

## Updates

Every push to `main` is tested, built for 32-bit ARM and published as a
release (`enzo-webui-armv7`, `VERSION`, `SHA256SUMS`). On the Enzo:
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
