package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// The firewall filters traffic *to* the Enzo, per interface (port, VLAN, or
// "everything else" such as tailscale0 or a USB adapter). It never filters
// outgoing traffic, so downloads and installs keep working. Rules live in one
// nftables table that is replaced atomically and loaded at boot by
// enzo-firewall.service.

const (
	fwTable     = "inet enzo_firewall"
	otherZone   = "*" // interfaces without their own entry
	maxCustom   = 32  // custom rules per interface
	nftBinary   = "/usr/sbin/nft"
	fwRulesFile = "firewall.nft"
	fwConfFile  = "firewall.json"
	fwJournal   = "firewall.rollback.json"
)

type fwService struct {
	ID    string   `json:"id"`
	Label string   `json:"label"`
	TCP   []string `json:"tcp,omitempty"`
	UDP   []string `json:"udp,omitempty"`
	Ping  bool     `json:"-"`
}

// Services offered in the UI. Ports must stay plain numbers or ranges: they
// are written into the ruleset as they are.
var fwServices = []fwService{
	{ID: "webui", Label: "Enzo WebUI", TCP: []string{"9090"}},
	{ID: "ssh", Label: "SSH", TCP: []string{"22"}},
	{ID: "ping", Label: "Ping", Ping: true},
	{ID: "mdns", Label: "mDNS (.local names)", UDP: []string{"5353"}},
	{ID: "dns", Label: "DNS (Pi-hole)", TCP: []string{"53"}, UDP: []string{"53"}},
	{ID: "http", Label: "Pi-hole admin page", TCP: []string{"80"}},
	{ID: "ntp", Label: "NTP time server (AvaNTPServerPorts)", UDP: []string{"123"}},
	{ID: "avantp", Label: "AvaNTPServerPorts WebUI", TCP: []string{"8443"}},
	{ID: "rtpmidi", Label: "MIDI over RTP (AvaNTPServerPorts)", UDP: []string{"5004-5005"}},
	{ID: "artnet", Label: "Art-Net", UDP: []string{"6454"}},
	{ID: "nodered", Label: "Node-RED", TCP: []string{"1880"}},
	{ID: "mqtt", Label: "MQTT (Mosquitto)", TCP: []string{"1883"}},
	{ID: "iperf3", Label: "iPerf3 server", TCP: []string{"5201"}, UDP: []string{"5201"}},
	{ID: "tailscale", Label: "Tailscale", UDP: []string{"41641"}},
	{ID: "zerotier", Label: "ZeroTier", UDP: []string{"9993"}},
}

var defaultServices = []string{"webui", "ssh", "ping", "mdns"}

type fwRule struct {
	Proto string `json:"proto"`          // tcp or udp
	Port  string `json:"port"`           // 8000 or 8000-8010
	From  string `json:"from,omitempty"` // optional source subnet (IPv4 or IPv6)
}

type fwZone struct {
	Policy   string   `json:"policy"` // "open" or "services"
	Services []string `json:"services"`
	Custom   []fwRule `json:"custom,omitempty"`
}

type FwCfg struct {
	Enabled bool              `json:"enabled"`
	Zones   map[string]fwZone `json:"zones"` // interface name or "*"
}

type fwManager struct {
	mu      sync.Mutex
	dir     string
	cfg     FwCfg
	pending *pendingChange
}

func newFwManager(dir string) *fwManager {
	m := &fwManager{dir: dir, cfg: FwCfg{Zones: map[string]fwZone{}}}
	if b, err := os.ReadFile(filepath.Join(dir, fwConfFile)); err == nil {
		var c FwCfg
		if json.Unmarshal(b, &c) == nil && c.Zones != nil {
			// drop services that are no longer offered (a removed app), so the page can still save
			for name, z := range c.Zones {
				z.Services = slices.DeleteFunc(z.Services, func(id string) bool {
					return !slices.ContainsFunc(fwServices, func(s fwService) bool { return s.ID == id })
				})
				c.Zones[name] = z
			}
			m.cfg = c
		}
	}
	return m
}

func defaultZone() fwZone { return fwZone{Policy: "services", Services: slices.Clone(defaultServices)} }

// ---- validation ----

var ifNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,14}$`)

func validPort(s string) bool {
	lo, hi, isRange := strings.Cut(s, "-")
	a, err1 := strconv.Atoi(lo)
	if err1 != nil || a < 1 || a > 65535 || strconv.Itoa(a) != lo {
		return false
	}
	if !isRange {
		return true
	}
	b, err2 := strconv.Atoi(hi)
	return err2 == nil && b > a && b <= 65535 && strconv.Itoa(b) == hi
}

func validateFw(c *FwCfg) error {
	if c.Zones == nil {
		c.Zones = map[string]fwZone{}
	}
	for name, z := range c.Zones {
		if name != otherZone && !ifNameRe.MatchString(name) {
			return fmt.Errorf("%q is not an interface name", name)
		}
		if z.Policy != "open" && z.Policy != "services" {
			return fmt.Errorf("%s: policy must be open or services", name)
		}
		var svc []string
		for _, id := range z.Services {
			if !slices.ContainsFunc(fwServices, func(s fwService) bool { return s.ID == id }) {
				return fmt.Errorf("%s: unknown service %q", name, id)
			}
			if !slices.Contains(svc, id) {
				svc = append(svc, id)
			}
		}
		z.Services = svc
		if len(z.Custom) > maxCustom {
			return fmt.Errorf("%s: at most %d custom rules", name, maxCustom)
		}
		for i, r := range z.Custom {
			if r.Proto != "tcp" && r.Proto != "udp" {
				return fmt.Errorf("%s rule %d: protocol must be tcp or udp", name, i+1)
			}
			r.Port = strings.TrimSpace(r.Port)
			if !validPort(r.Port) {
				return fmt.Errorf("%s rule %d: port must be 1-65535 or a range like 8000-8010", name, i+1)
			}
			if r.From = strings.TrimSpace(r.From); r.From != "" {
				p, err := netip.ParsePrefix(r.From)
				if err != nil {
					a, err2 := netip.ParseAddr(r.From)
					if err2 != nil {
						return fmt.Errorf("%s rule %d: source must be an address or subnet, e.g. 10.0.0.0/8", name, i+1)
					}
					p = netip.PrefixFrom(a, a.BitLen())
				}
				r.From = p.Masked().String()
			}
			z.Custom[i] = r
		}
		c.Zones[name] = z
	}
	if _, ok := c.Zones[otherZone]; !ok {
		c.Zones[otherZone] = defaultZone()
	}
	return nil
}

// allows reports whether a zone lets service id in.
func (z fwZone) allows(id string) bool {
	return z.Policy == "open" || slices.Contains(z.Services, id)
}

func (c FwCfg) zoneFor(iface string) fwZone {
	if z, ok := c.Zones[iface]; ok {
		return z
	}
	return c.Zones[otherZone]
}

// ---- nftables ----

func renderFirewall(c FwCfg) string {
	var b strings.Builder
	b.WriteString("# Managed by enzo-webui (port 9090). Changes made here are overwritten.\n")
	// create-then-delete makes the replacement atomic and works on first load
	fmt.Fprintf(&b, "table %s\ndelete table %s\n", fwTable, fwTable)
	if !c.Enabled {
		return b.String()
	}
	names := make([]string, 0, len(c.Zones))
	for n := range c.Zones {
		if n != otherZone {
			names = append(names, n)
		}
	}
	slices.Sort(names)

	fmt.Fprintf(&b, "\ntable %s {\n", fwTable)
	b.WriteString(`	chain input {
		type filter hook input priority filter; policy drop;
		iif "lo" accept
		ct state invalid drop
		ct state established,related accept
		# error messages and IPv6 neighbour discovery: needed by all traffic
		icmp type { destination-unreachable, time-exceeded, parameter-problem } accept
		icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem, nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert, mld-listener-query } accept
		# answers to this device's own DHCP and DHCPv6 requests
		udp sport 67 udp dport 68 accept
		udp sport 547 udp dport 546 accept
`)
	for i, n := range names {
		fmt.Fprintf(&b, "\t\tiifname %q goto zone_%d\n", n, i)
	}
	b.WriteString("\t\tgoto zone_other\n\t}\n")
	for i, n := range names {
		writeZone(&b, fmt.Sprintf("zone_%d", i), n, c.Zones[n])
	}
	writeZone(&b, "zone_other", "all other interfaces", c.Zones[otherZone])
	b.WriteString("}\n")
	return b.String()
}

func writeZone(b *strings.Builder, chain, label string, z fwZone) {
	fmt.Fprintf(b, "\n\tchain %s {\n\t\t# %s\n", chain, label)
	if z.Policy == "open" {
		b.WriteString("\t\taccept\n\t}\n")
		return
	}
	var tcp, udp []string
	for _, s := range fwServices {
		if !slices.Contains(z.Services, s.ID) {
			continue
		}
		tcp, udp = appendNew(tcp, s.TCP...), appendNew(udp, s.UDP...)
		if s.Ping {
			b.WriteString("\t\ticmp type echo-request accept\n\t\ticmpv6 type echo-request accept\n")
		}
	}
	if len(tcp) > 0 {
		fmt.Fprintf(b, "\t\ttcp dport { %s } accept\n", strings.Join(tcp, ", "))
	}
	if len(udp) > 0 {
		fmt.Fprintf(b, "\t\tudp dport { %s } accept\n", strings.Join(udp, ", "))
	}
	for _, r := range z.Custom {
		src := ""
		if r.From != "" {
			family := "ip"
			if strings.Contains(r.From, ":") {
				family = "ip6"
			}
			src = fmt.Sprintf("%s saddr %s ", family, r.From)
		}
		fmt.Fprintf(b, "\t\t%s%s dport %s accept\n", src, r.Proto, r.Port)
	}
	b.WriteString("\t}\n")
}

// appendNew appends the values not yet in list (nft rejects duplicate set elements).
func appendNew(list []string, vals ...string) []string {
	for _, v := range vals {
		if !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

// loadRuleset checks and loads a ruleset atomically. Without nftables there is
// no firewall to switch off, so only enabling it needs the tool.
func loadRuleset(c FwCfg) error {
	if _, err := os.Stat(nftBinary); err != nil {
		if !c.Enabled {
			return nil
		}
		return fmt.Errorf("nftables is not installed (apt install nftables)")
	}
	rules := renderFirewall(c)
	for _, args := range [][]string{{"-c", "-f", "-"}, {"-f", "-"}} {
		cmd := exec.Command(nftBinary, args...)
		cmd.Stdin = strings.NewReader(rules)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("nft: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// save writes the settings and the ruleset that enzo-firewall.service loads at boot.
func (m *fwManager) save(c FwCfg) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := writeFileAtomic(filepath.Join(m.dir, fwConfFile), b); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(m.dir, fwRulesFile), []byte(renderFirewall(c)))
}

// restore goes back to c. Caller holds m.mu.
func (m *fwManager) restore(c FwCfg) {
	if err := loadRuleset(c); err != nil {
		log.Printf("firewall rollback: %v", err)
	}
	_ = m.save(c)
	m.cfg = c
}

// recoverUnconfirmed undoes a change that was still unconfirmed when this
// program stopped (crash, restart or reboot during the confirmation time).
func (m *fwManager) recoverUnconfirmed() {
	path := filepath.Join(m.dir, fwJournal)
	var old FwCfg
	if !readJournal(path, &old) {
		return
	}
	log.Printf("firewall: undoing a change that was never confirmed")
	m.mu.Lock()
	m.restore(old)
	m.mu.Unlock()
	_ = os.Remove(path)
}

// ---- lockout protection ----

// ingressInterface finds the interface a client reaches this device through.
func ingressInterface(clientIP string) string {
	out, err := exec.Command("ip", "-j", "route", "get", clientIP).Output()
	if err != nil {
		return ""
	}
	var r []struct {
		Dev string `json:"dev"`
	}
	if json.Unmarshal(out, &r) != nil || len(r) == 0 {
		return ""
	}
	if r[0].Dev == "lo" { // a client on this device itself
		return ""
	}
	return r[0].Dev
}

// ---- HTTP ----

func (s *server) handleFirewallGet(w http.ResponseWriter, r *http.Request, _ *session) {
	m := s.fw
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	if cfg.Zones == nil {
		cfg.Zones = map[string]fwZone{}
	}
	// every configured port and VLAN gets an entry, with defaults if new
	ifaces := s.net.configuredInterfaces()
	zones := map[string]fwZone{}
	for _, n := range append(ifaces, otherZone) {
		if z, ok := cfg.Zones[n]; ok {
			zones[n] = z
		} else {
			zones[n] = defaultZone()
		}
	}
	cfg.Zones = zones
	writeJSON(w, http.StatusOK, map[string]any{
		"config": cfg, "interfaces": ifaces, "services": fwServices,
		"clientInterface": ingressInterface(clientIP(r)), "pending": s.pendingSeconds(),
	})
}

func (s *server) handleFirewallApply(w http.ResponseWriter, r *http.Request, _ *session) {
	var req FwCfg
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := validateFw(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Enabled {
		if in := ingressInterface(clientIP(r)); in != "" && !req.zoneFor(in).allows("webui") {
			fail(w, http.StatusBadRequest, "This would lock you out: allow the Enzo WebUI on "+in+", the interface you are connected through.")
			return
		}
	}

	m := s.fw
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending != nil {
		fail(w, http.StatusConflict, "A previous change is waiting for confirmation.")
		return
	}
	old, journal := m.cfg, filepath.Join(m.dir, fwJournal)
	if err := writeJournal(journal, old); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := loadRuleset(req); err != nil {
		_ = os.Remove(journal)
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := m.save(req); err != nil {
		m.restore(old)
		_ = os.Remove(journal)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	m.cfg = req
	armRollback(&m.mu, &m.pending, "firewall", journal, func() { m.restore(old) })
	writeJSON(w, http.StatusOK, map[string]any{"secondsLeft": int(confirmTimeout.Seconds())})
}
