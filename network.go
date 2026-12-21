package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The Ethernet ports lan1, lan2, ... lanN: on the Enzo the two ports of its switch chip, on a Raspberry Pi
// the ports pke-node-setup.sh named. Metrics make lan1 the preferred default route (lanN: N*100); VLANs on
// a port get the port's metric + 10.
type portDef struct {
	Name   string
	File   string
	Metric int
}

const maxPorts = 8

var ports = detectPorts("/sys/class/net", isEnzo())

func portNumber(n int) portDef {
	return portDef{fmt.Sprintf("lan%d", n), fmt.Sprintf("%d-lan%d.network", 19+n, n), 100 * n}
}

// detectPorts lists the lanN interfaces that exist. The Enzo always has lan1 and lan2 (they may still be
// coming up when the WebUI starts), and so does a system without any (a test machine).
func detectPorts(sysNet string, enzo bool) []portDef {
	var out []portDef
	for n := 1; n <= maxPorts && !enzo; n++ {
		if _, err := os.Stat(filepath.Join(sysNet, fmt.Sprintf("lan%d", n))); err == nil {
			out = append(out, portNumber(n))
		}
	}
	if len(out) == 0 {
		out = []portDef{portNumber(1), portNumber(2)}
	}
	return out
}

// isEnzo: the AMX Enzo (i.MX6Q with a KSZ8873 switch chip), as opposed to a Raspberry Pi or other board.
func isEnzo() bool {
	b, _ := os.ReadFile("/proc/device-tree/compatible")
	return bytes.Contains(b, []byte("enzo"))
}

func portNames() []string {
	out := make([]string, len(ports))
	for i, p := range ports {
		out[i] = p.Name
	}
	return out
}

// Switch mode: all ports become ports of one bridge, br0, and the device has one interface. On the Enzo the
// KSZ8873 switches between them; it cannot filter VLANs (the driver refuses it), so the bridge passes tagged
// frames between the ports unchanged. Elsewhere the bridge is software. VLANs configured in switch mode are
// interfaces of the device on br0.
const (
	bridgeName        = "br0"
	bridgeMetric      = 100
	bridgeNetdevFile  = "15-enzo-br0.netdev"
	bridgeNetworkFile = "25-enzo-br0.network"
)

const (
	networkdDir    = "/etc/systemd/network"
	vlanFilePrefix = "30-enzo-"       // 30-enzo-lan2.10.netdev / .network
	fallbackDelay  = 20 * time.Second // no DHCP lease this long after link-up -> fallback address
	fallbackMetric = 900
	maxVLANs       = 16 // per port
	managedHeader  = "# Managed by enzo-webui (port 9090). Changes made here are overwritten.\n"
)

// IfCfg is the addressing of one interface (a port or a VLAN).
type IfCfg struct {
	Mode            string   `json:"mode"` // "dhcp", "static" or "off" (ports only: no address, e.g. a pure VLAN trunk)
	Address         string   `json:"address,omitempty"`
	Gateway         string   `json:"gateway,omitempty"`
	DNS             []string `json:"dns,omitempty"`
	Fallback        string   `json:"fallback,omitempty"`
	FallbackGateway string   `json:"fallbackGateway,omitempty"`
}

type VLANCfg struct {
	ID   int    `json:"id"`
	Name string `json:"name,omitempty"`
	IfCfg
}

type PortCfg struct {
	IfCfg
	VLANs []VLANCfg `json:"vlans,omitempty"`
}

type NetCfg struct {
	Mode   string             `json:"mode"`   // "separate" (one interface per port) or "switch" (all ports in br0)
	Ports  map[string]PortCfg `json:"ports"`  // kept in switch mode too, so switching back restores them
	Bridge PortCfg            `json:"bridge"` // br0, used in switch mode
}

func (c NetCfg) switched() bool { return c.Mode == "switch" }

// link is one configured interface: a port (or br0) or a VLAN on it.
type link struct {
	Name   string // lan1, lan2.10, br0, br0.10
	Port   string
	VLAN   int // 0 for the port itself
	Metric int
	Cfg    IfCfg
}

func vlanIfName(port string, id int) string { return fmt.Sprintf("%s.%d", port, id) }

func portLinks(name string, metric int, pc PortCfg) []link {
	out := []link{{Name: name, Port: name, Metric: metric, Cfg: pc.IfCfg}}
	for _, v := range pc.VLANs {
		out = append(out, link{Name: vlanIfName(name, v.ID), Port: name, VLAN: v.ID, Metric: metric + 10, Cfg: v.IfCfg})
	}
	return out
}

// links lists every interface that carries addresses in this configuration, ports first.
func (c NetCfg) links() []link {
	if c.switched() {
		return portLinks(bridgeName, bridgeMetric, c.Bridge)
	}
	var out []link
	for _, p := range ports {
		out = append(out, portLinks(p.Name, p.Metric, c.Ports[p.Name])...)
	}
	return out
}

// netdevs are the interfaces networkd creates for this configuration (VLANs, br0); networkd never deletes them.
func (c NetCfg) netdevs() []string {
	var out []string
	for _, l := range c.links() {
		if l.VLAN != 0 {
			out = append(out, l.Name)
		}
	}
	if c.switched() {
		out = append(out, bridgeName)
	}
	return out
}

type netManager struct {
	mu       sync.Mutex
	path     string // settings (network.json)
	journal  string // previous state while a change is unconfirmed
	cfg      NetCfg
	pending  *pendingChange
	noLease  map[string]time.Time
	fbActive map[string]IfCfg // fallback currently applied, per interface
}

func defaultNetCfg() NetCfg {
	c := NetCfg{Mode: "separate", Ports: map[string]PortCfg{}, Bridge: PortCfg{IfCfg: IfCfg{Mode: "dhcp"}}}
	for _, p := range ports {
		c.Ports[p.Name] = PortCfg{IfCfg: IfCfg{Mode: "dhcp"}}
	}
	return c
}

func newNetManager(path string) *netManager {
	m := &netManager{path: path, journal: strings.TrimSuffix(path, ".json") + ".rollback.json",
		cfg: defaultNetCfg(), noLease: map[string]time.Time{}, fbActive: map[string]IfCfg{}}
	if b, err := os.ReadFile(path); err == nil {
		var c NetCfg
		if json.Unmarshal(b, &c) == nil && c.Ports != nil {
			for _, p := range ports {
				if pc, ok := c.Ports[p.Name]; ok {
					m.cfg.Ports[p.Name] = pc
				}
			}
			if c.switched() {
				m.cfg.Mode = c.Mode
			}
			if c.Bridge.Mode != "" {
				m.cfg.Bridge = c.Bridge
			}
		}
	}
	return m
}

// configuredInterfaces returns the names of all ports and VLANs (for the firewall).
func (m *netManager) configuredInterfaces() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, l := range m.cfg.links() {
		out = append(out, l.Name)
	}
	return out
}

// ---- validation ----

func parseHostPrefix(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 address with prefix, e.g. 192.168.1.10/24", s)
	}
	if p.Bits() < 8 || p.Bits() > 30 {
		return netip.Prefix{}, fmt.Errorf("%q: use a prefix between /8 and /30", s)
	}
	if p.Addr() == p.Masked().Addr() {
		return netip.Prefix{}, fmt.Errorf("%q is the network address, not a host address", s)
	}
	if bcast(p) == p.Addr() {
		return netip.Prefix{}, fmt.Errorf("%q is the broadcast address", s)
	}
	return p, nil
}

func bcast(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]) | host
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

func parseIPv4(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !a.Is4() {
		return netip.Addr{}, fmt.Errorf("%q is not an IPv4 address", s)
	}
	return a, nil
}

// gatewayIn checks that gw is another host inside p.
func gatewayIn(name, label, gw string, p netip.Prefix) (string, error) {
	if gw == "" {
		return "", nil
	}
	g, err := parseIPv4(gw)
	if err != nil || !p.Contains(g) || g == p.Addr() {
		return "", fmt.Errorf("%s %s must be another address inside %s", name, label, p.Masked())
	}
	return g.String(), nil
}

// validateIf normalises one interface's addressing; allowOff permits mode "off".
func validateIf(name string, c *IfCfg, allowOff bool) error {
	switch c.Mode {
	case "off":
		if !allowOff {
			return fmt.Errorf("%s: mode must be dhcp or static", name)
		}
		*c = IfCfg{Mode: "off"}
	case "dhcp":
		c.Address, c.Gateway, c.DNS = "", "", nil
		if c.Fallback == "" {
			c.FallbackGateway = ""
			return nil
		}
		p, err := parseHostPrefix(c.Fallback)
		if err != nil {
			return fmt.Errorf("%s fallback: %v", name, err)
		}
		c.Fallback = p.String()
		if c.FallbackGateway, err = gatewayIn(name, "fallback gateway", c.FallbackGateway, p); err != nil {
			return err
		}
	case "static":
		c.Fallback, c.FallbackGateway = "", ""
		p, err := parseHostPrefix(c.Address)
		if err != nil {
			return fmt.Errorf("%s: %v", name, err)
		}
		c.Address = p.String()
		if c.Gateway, err = gatewayIn(name, "gateway", c.Gateway, p); err != nil {
			return err
		}
		var dns []string
		for _, d := range c.DNS {
			if strings.TrimSpace(d) == "" {
				continue
			}
			a, err := parseIPv4(d)
			if err != nil {
				return fmt.Errorf("%s DNS: %v", name, err)
			}
			dns = append(dns, a.String())
		}
		if len(dns) > 3 {
			return fmt.Errorf("%s: at most 3 DNS servers", name)
		}
		c.DNS = dns
	default:
		return fmt.Errorf("%s: unknown mode %q", name, c.Mode)
	}
	return nil
}

// VLAN names are display labels ("Dante primary", "MA-Net"): letters of any
// language, digits, space and - _ . ( )
var vlanNameRe = regexp.MustCompile(`^[\p{L}\p{N} ._()-]{0,32}$`)

func validatePort(name string, c *PortCfg) error {
	if err := validateIf(name, &c.IfCfg, true); err != nil {
		return err
	}
	if len(c.VLANs) > maxVLANs {
		return fmt.Errorf("%s: at most %d VLANs", name, maxVLANs)
	}
	seen := map[int]bool{}
	for i := range c.VLANs {
		v := &c.VLANs[i]
		if v.ID < 1 || v.ID > 4094 {
			return fmt.Errorf("%s: VLAN ID %d is outside 1-4094", name, v.ID)
		}
		if seen[v.ID] {
			return fmt.Errorf("%s: VLAN %d is listed twice", name, v.ID)
		}
		seen[v.ID] = true
		v.Name = strings.TrimSpace(v.Name)
		if !vlanNameRe.MatchString(v.Name) {
			return fmt.Errorf("%s VLAN %d: the name may have up to 32 letters, digits, spaces and - _ . ( )", name, v.ID)
		}
		if err := validateIf(vlanIfName(name, v.ID), &v.IfCfg, false); err != nil {
			return err
		}
	}
	slices.SortFunc(c.VLANs, func(a, b VLANCfg) int { return a.ID - b.ID })
	return nil
}

// validateNet checks and normalises a whole configuration from the WebUI.
func validateNet(req NetCfg) (NetCfg, error) {
	next := defaultNetCfg()
	switch req.Mode {
	case "", "separate":
	case "switch":
		if len(ports) < 2 {
			return next, fmt.Errorf("switch mode needs at least two ports")
		}
		next.Mode = "switch"
	default:
		return next, fmt.Errorf("unknown port mode %q", req.Mode)
	}
	for _, p := range ports {
		pc, ok := req.Ports[p.Name]
		if !ok {
			return next, fmt.Errorf("missing settings for %s", p.Name)
		}
		if err := validatePort(p.Name, &pc); err != nil {
			return next, err
		}
		next.Ports[p.Name] = pc
	}
	if req.Bridge.Mode != "" {
		br := req.Bridge
		if err := validatePort(bridgeName, &br); err != nil {
			return next, err
		}
		next.Bridge = br
	}
	return next, checkOverlap(next)
}

// checkOverlap rejects two interfaces in the same IPv4 subnet: each port and
// VLAN needs its own network.
func checkOverlap(c NetCfg) error {
	type subnet struct {
		owner string
		p     netip.Prefix
	}
	var seen []subnet
	for _, l := range c.links() {
		for _, s := range []string{l.Cfg.Address, l.Cfg.Fallback} {
			pr, err := netip.ParsePrefix(s)
			if s == "" || err != nil {
				continue
			}
			for _, o := range seen {
				if o.owner != l.Name && o.p.Overlaps(pr) {
					return fmt.Errorf("%s and %s use overlapping subnets (%s, %s); each interface needs its own network",
						o.owner, l.Name, o.p.Masked(), pr.Masked())
				}
			}
			seen = append(seen, subnet{l.Name, pr})
		}
	}
	return nil
}

// ---- systemd-networkd files ----

// dhcpClientID is the DHCPv4 client identifier ("mac"), set with -dhcp-client-id; empty keeps
// networkd's default (DUID). The Raspberry Pi setup sets "mac", so the address it had before
// the switch from NetworkManager stays; the Enzo keeps the default.
var dhcpClientID string

func renderNetwork(name string, metric int, c IfCfg, vlans []string, isVLAN bool) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	fmt.Fprintf(&b, "[Match]\nName=%s\n\n", name)
	if c.Mode == "off" || isVLAN {
		// the default route and wait-online follow lan1/lan2 with an address
		b.WriteString("[Link]\nRequiredForOnline=no\n\n")
	}
	b.WriteString("[Network]\n")
	for _, v := range vlans {
		fmt.Fprintf(&b, "VLAN=%s\n", v)
	}
	if c.Mode == "off" {
		b.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
		return b.String()
	}
	// answer <hostname>.local (systemd-resolved, enabled in resolved.conf.d/50-enzo-mdns.conf)
	b.WriteString("MulticastDNS=yes\n")
	switch c.Mode {
	case "static":
		fmt.Fprintf(&b, "Address=%s\n", c.Address)
		for _, d := range c.DNS {
			fmt.Fprintf(&b, "DNS=%s\n", d)
		}
		b.WriteString("IPv6AcceptRA=yes\n")
		if c.Gateway != "" {
			fmt.Fprintf(&b, "\n[Route]\nGateway=%s\nMetric=%d\n", c.Gateway, metric)
		}
	default:
		// a 169.254.x.x address only while no DHCP server answers: with mDNS the device is found on a bare cable too
		b.WriteString("DHCP=yes\nLinkLocalAddressing=yes\n")
		b.WriteString("\n[DHCPv4]\n")
		if dhcpClientID != "" {
			fmt.Fprintf(&b, "ClientIdentifier=%s\n", dhcpClientID)
		}
		fmt.Fprintf(&b, "RouteMetric=%d\n", metric)
	}
	fmt.Fprintf(&b, "\n[IPv6AcceptRA]\nRouteMetric=%d\n", metric)
	return b.String()
}

func renderVLANNetdev(name string, id int) string {
	return fmt.Sprintf("%s[NetDev]\nName=%s\nKind=vlan\n\n[VLAN]\nId=%d\n", managedHeader, name, id)
}

// renderBridgeNetdev: br0 keeps lan1's MAC, so a DHCP server that knew lan1 recognises the Enzo. STP guards
// against a loop when both ports reach the same network. Multicast snooping is off: the KSZ8873 has too few
// table entries for it (ENOSPC), and flooding multicast to both ports is what AV multicast needs anyway.
func renderBridgeNetdev(mac string) string {
	var b strings.Builder
	b.WriteString(managedHeader)
	fmt.Fprintf(&b, "[NetDev]\nName=%s\nKind=bridge\n", bridgeName)
	if mac != "" {
		fmt.Fprintf(&b, "MACAddress=%s\n", mac)
	}
	b.WriteString("\n[Bridge]\nSTP=yes\nForwardDelaySec=4\nMulticastSnooping=no\n")
	return b.String()
}

// renderBridgePort: the ports in switch mode carry no address of their own.
func renderBridgePort(name string) string {
	return fmt.Sprintf("%s[Match]\nName=%s\n\n[Link]\nRequiredForOnline=no\n\n[Network]\nBridge=%s\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n",
		managedHeader, name, bridgeName)
}

func vlanList(port string, pc PortCfg) []string {
	var vl []string
	for _, v := range pc.VLANs {
		vl = append(vl, vlanIfName(port, v.ID))
	}
	return vl
}

// renderFiles returns every networkd file of a configuration (name -> content). lan1MAC is the MAC br0 takes
// over in switch mode ("" lets networkd choose one).
func renderFiles(c NetCfg, lan1MAC string) map[string]string {
	files := map[string]string{}
	for _, p := range ports {
		if c.switched() {
			files[p.File] = renderBridgePort(p.Name)
		} else {
			files[p.File] = renderNetwork(p.Name, p.Metric, c.Ports[p.Name].IfCfg, vlanList(p.Name, c.Ports[p.Name]), false)
		}
	}
	if c.switched() {
		files[bridgeNetdevFile] = renderBridgeNetdev(lan1MAC)
		files[bridgeNetworkFile] = renderNetwork(bridgeName, bridgeMetric, c.Bridge.IfCfg, vlanList(bridgeName, c.Bridge), false)
	}
	for _, l := range c.links() {
		if l.VLAN != 0 {
			files[vlanFilePrefix+l.Name+".netdev"] = renderVLANNetdev(l.Name, l.VLAN)
			files[vlanFilePrefix+l.Name+".network"] = renderNetwork(l.Name, l.Metric, l.Cfg, nil, true)
		}
	}
	return files
}

// managedFiles reads every networkd file this WebUI owns.
func managedFiles() map[string][]byte {
	out := map[string][]byte{}
	names := []string{bridgeNetdevFile, bridgeNetworkFile}
	for _, p := range ports {
		names = append(names, p.File)
	}
	if m, _ := filepath.Glob(filepath.Join(networkdDir, vlanFilePrefix+"*")); m != nil {
		for _, f := range m {
			names = append(names, filepath.Base(f))
		}
	}
	for _, n := range names {
		if b, err := os.ReadFile(filepath.Join(networkdDir, n)); err == nil {
			out[n] = b
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// isPortFile: the files of the ports always exist; the others (VLANs, br0) come and go.
func isPortFile(file string) bool {
	return slices.ContainsFunc(ports, func(p portDef) bool { return p.File == file })
}

// interfaceOf names the interface a managed .network file configures.
func interfaceOf(file string) string {
	for _, p := range ports {
		if p.File == file {
			return p.Name
		}
	}
	if file == bridgeNetworkFile {
		return bridgeName
	}
	if strings.HasPrefix(file, vlanFilePrefix) && strings.HasSuffix(file, ".network") {
		return strings.TrimSuffix(strings.TrimPrefix(file, vlanFilePrefix), ".network")
	}
	return ""
}

// writeManaged makes the managed files exactly `files`: writes them and
// removes managed VLAN and bridge files that are no longer wanted. It returns
// the interfaces whose settings changed.
func writeManaged(files map[string][]byte) ([]string, error) {
	current := managedFiles()
	for name := range current {
		if _, keep := files[name]; !keep && !isPortFile(name) {
			if err := os.Remove(filepath.Join(networkdDir, name)); err != nil {
				return nil, err
			}
		}
	}
	var changed []string
	for name, data := range files {
		if old, ok := current[name]; ok && string(old) == string(data) {
			continue
		}
		if err := writeFileAtomic(filepath.Join(networkdDir, name), data); err != nil {
			return nil, err
		}
		if i := interfaceOf(name); i != "" {
			changed = append(changed, i)
		}
	}
	return changed, nil
}

// reloadNetworkd activates the files. New VLANs and br0 are created by the
// reload; the ones that disappeared are deleted here (networkd never deletes
// netdevs; deleting br0 releases lan1 and lan2). Only interfaces whose
// settings changed are reconfigured, so the port you are connected through
// keeps its DHCP lease when only the other one changes.
func reloadNetworkd(changed, removedNetdevs []string) error {
	if _, err := run("", "networkctl", "reload"); err != nil {
		return err
	}
	for _, v := range removedNetdevs {
		if _, err := os.Stat("/sys/class/net/" + v); err == nil {
			_, _ = run("", "ip", "link", "del", "dev", v)
		}
	}
	args := []string{"reconfigure"}
	for _, i := range changed {
		if _, err := os.Stat("/sys/class/net/" + i); err == nil {
			args = append(args, i)
		}
	}
	if len(args) > 1 {
		_, err := run("", "networkctl", args...)
		return err
	}
	return nil
}

func minus(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func (m *netManager) saveConfig(c NetCfg) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeFileAtomic(m.path, b)
}

// apply writes the files for c and activates them. Caller holds m.mu.
func (m *netManager) apply(c NetCfg) error {
	files := map[string][]byte{}
	for n, s := range renderFiles(c, readTrim("/sys/class/net/lan1/address")) {
		files[n] = []byte(s)
	}
	changed, err := writeManaged(files)
	if err != nil {
		return err
	}
	if err := m.saveConfig(c); err != nil {
		return err
	}
	removed := minus(m.cfg.netdevs(), c.netdevs())
	m.cfg = c
	m.noLease = map[string]time.Time{}
	return reloadNetworkd(changed, removed)
}

// restore puts previous files and settings back. Caller holds m.mu.
func (m *netManager) restore(oldCfg NetCfg, oldFiles map[string][]byte) {
	changed, err := writeManaged(oldFiles)
	if err != nil {
		log.Printf("rollback: %v", err)
	}
	_ = m.saveConfig(oldCfg)
	removed := minus(m.cfg.netdevs(), oldCfg.netdevs())
	m.cfg = oldCfg
	m.noLease = map[string]time.Time{}
	if err := reloadNetworkd(changed, removed); err != nil {
		log.Printf("rollback: %v", err)
	}
}

// netJournal is the state an unconfirmed change goes back to.
type netJournal struct {
	Cfg   NetCfg            `json:"cfg"`
	Files map[string][]byte `json:"files"`
}

// recoverUnconfirmed undoes a change that was still unconfirmed when this
// program stopped (crash, restart or reboot during the confirmation time).
func (m *netManager) recoverUnconfirmed() {
	var j netJournal
	if !readJournal(m.journal, &j) {
		return
	}
	log.Printf("network: undoing a change that was never confirmed")
	m.mu.Lock()
	m.restore(j.Cfg, j.Files)
	m.mu.Unlock()
	_ = os.Remove(m.journal)
}

// externalManager names another program that owns lan1/lan2 (its networkd
// files sort before ours), or "" when this WebUI manages the network.
func externalManager() string {
	if m, _ := filepath.Glob(filepath.Join(networkdDir, "*avantp*.network")); len(m) > 0 {
		return "AVAntpServer"
	}
	if unitState("is-active", "NetworkManager.service") {
		return "NetworkManager"
	}
	return ""
}

// ---- HTTP ----

func (s *server) handleNetworkGet(w http.ResponseWriter, _ *http.Request, _ *session) {
	m := s.net
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{"config": cfg, "pending": s.pendingSeconds(), "interfaces": interfaces(),
		"managedBy": externalManager(), "mdnsName": strings.ToLower(host) + ".local",
		"ports": portNames(), "switchChip": isEnzo()})
}

func (s *server) handleNetworkApply(w http.ResponseWriter, r *http.Request, _ *session) {
	if mgr := externalManager(); mgr != "" {
		fail(w, http.StatusConflict, "The network is managed by "+mgr+". Change it there.")
		return
	}
	var req NetCfg
	if err := readJSON(r, &req); err != nil || req.Ports == nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	next, err := validateNet(req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg := s.modeChangeLocksOut(r, next); msg != "" {
		fail(w, http.StatusBadRequest, msg)
		return
	}

	m := s.net
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending != nil {
		fail(w, http.StatusConflict, "A previous change is waiting for confirmation.")
		return
	}
	oldCfg, oldFiles := m.cfg, managedFiles()
	if err := writeJournal(m.journal, netJournal{oldCfg, oldFiles}); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := m.apply(next); err != nil {
		m.restore(oldCfg, oldFiles)
		_ = os.Remove(m.journal)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	armRollback(&m.mu, &m.pending, "network", m.journal, func() { m.restore(oldCfg, oldFiles) })
	writeJSON(w, http.StatusOK, map[string]any{"secondsLeft": int(confirmTimeout.Seconds())})
}

// modeChangeLocksOut refuses a port-mode change that the firewall would answer by blocking this WebUI.
func (s *server) modeChangeLocksOut(r *http.Request, next NetCfg) string {
	s.net.mu.Lock()
	was := s.net.cfg.switched()
	s.net.mu.Unlock()
	s.fw.mu.Lock()
	fw := s.fw.cfg
	s.fw.mu.Unlock()
	return lockoutAfterModeChange(fw, ingressInterface(clientIP(r)), was, next.switched())
}

// lockoutAfterModeChange: after a mode change the client arrives on br0 (br0.N) instead of lanX (lanX.N), or
// on one of the ports instead of br0. It returns why that would be blocked, or "".
func lockoutAfterModeChange(fw FwCfg, in string, wasSwitched, nowSwitched bool) string {
	if wasSwitched == nowSwitched || !fw.Enabled || in == "" {
		return ""
	}
	port, vlan, _ := strings.Cut(in, ".")
	if vlan != "" {
		vlan = "." + vlan
	}
	var after []string
	if nowSwitched {
		after = []string{bridgeName + vlan}
	} else if port == bridgeName {
		for _, p := range ports {
			after = append(after, p.Name+vlan)
		}
	}
	for _, a := range after {
		if !fw.zoneFor(a).allows("webui") {
			return "This would lock you out: the firewall does not allow the Enzo WebUI on " + a +
				", the interface you would be connected through. Allow it on the Firewall page first."
		}
	}
	return ""
}

// ---- DHCP fallback ----

// fallbackLoop gives a DHCP interface its fallback address when no lease
// arrives within fallbackDelay after the link came up, and removes it again as
// soon as a DHCP lease exists (or the interface is switched to static).
func (m *netManager) fallbackLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		m.fallbackTick()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *netManager) fallbackTick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	addrs := ipAddrs()
	managed := externalManager() != ""
	links := m.cfg.links()
	for _, l := range links {
		m.fallbackOne(l.Name, l.Cfg, addrs, managed)
	}
	// an interface that was removed from the settings gives up its fallback too
	for name := range m.fbActive {
		if !slices.ContainsFunc(links, func(l link) bool { return l.Name == name }) {
			m.fallbackOne(name, IfCfg{}, addrs, managed)
		}
	}
}

func (m *netManager) fallbackOne(name string, cfg IfCfg, addrs []ipAddr, managed bool) {
	carrier := readTrim("/sys/class/net/"+name+"/carrier") == "1"
	label := name + ":fb" // at most "lan2.4094:fb", within the 15-character limit
	var hasLease bool
	var fbAddrs []string
	for _, a := range addrs {
		if a.IfName != name {
			continue
		}
		for _, ai := range a.AddrInfo {
			if ai.Family != "inet" {
				continue
			}
			if ai.Label == label {
				fbAddrs = append(fbAddrs, fmt.Sprintf("%s/%d", ai.Local, ai.PrefixLen))
			} else if ai.Dynamic {
				hasLease = true
			}
		}
	}
	need := !managed && cfg.Mode == "dhcp" && cfg.Fallback != "" && carrier && !hasLease
	want := need
	if !need {
		delete(m.noLease, name)
	} else if !slices.Contains(fbAddrs, cfg.Fallback) { // not there yet: wait for DHCP first
		since, ok := m.noLease[name]
		if !ok {
			m.noLease[name] = time.Now()
			want = false
		} else if time.Since(since) < fallbackDelay {
			want = false
		}
	}

	for _, a := range fbAddrs { // remove stale or unwanted fallback addresses
		if !want || a != cfg.Fallback {
			_, _ = run("", "ip", "addr", "del", a, "dev", name)
			log.Printf("%s: fallback address %s removed", name, a)
		}
	}
	if prev, ok := m.fbActive[name]; ok && (!want || prev.FallbackGateway != cfg.FallbackGateway || prev.Fallback != cfg.Fallback) {
		if prev.FallbackGateway != "" {
			_, _ = run("", "ip", "route", "del", "default", "via", prev.FallbackGateway, "dev", name, "metric", fmt.Sprint(fallbackMetric))
		}
		delete(m.fbActive, name)
	}
	if !want {
		return
	}
	if !slices.Contains(fbAddrs, cfg.Fallback) {
		if _, err := run("", "ip", "addr", "add", cfg.Fallback, "dev", name, "label", label); err != nil {
			log.Printf("%s: %v", name, err)
			return
		}
		log.Printf("%s: no DHCP lease, fallback address %s added", name, cfg.Fallback)
	}
	if cfg.FallbackGateway != "" {
		_, _ = run("", "ip", "route", "replace", "default", "via", cfg.FallbackGateway, "dev", name, "metric", fmt.Sprint(fallbackMetric))
	}
	m.fbActive[name] = cfg
}
