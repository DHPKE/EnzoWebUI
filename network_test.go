package main

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func static(addr string) IfCfg { return IfCfg{Mode: "static", Address: addr} }

func TestValidateIf(t *testing.T) {
	ok := []IfCfg{
		{Mode: "dhcp"},
		{Mode: "dhcp", Fallback: "192.168.1.10/24", FallbackGateway: "192.168.1.1"},
		{Mode: "static", Address: "10.0.0.5/8", Gateway: "10.0.0.1", DNS: []string{"1.1.1.1", ""}},
	}
	for _, c := range ok {
		if err := validateIf("lan1", &c, false); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := []IfCfg{
		{Mode: "bridge"},
		{Mode: "off"}, // only ports may be "off"
		{Mode: "static"},
		static("192.168.1.0/24"),
		static("192.168.1.255/24"),
		static("fe80::1/64"),
		{Mode: "static", Address: "192.168.1.10/24", Gateway: "10.0.0.1"},
		{Mode: "static", Address: "192.168.1.10/24", Gateway: "192.168.1.10"},
		{Mode: "static", Address: "192.168.1.10/24", DNS: []string{"x"}},
		{Mode: "dhcp", Fallback: "192.168.1.10"},
		{Mode: "dhcp", Fallback: "192.168.1.10/24", FallbackGateway: "192.168.2.1"},
	}
	for _, c := range bad {
		if err := validateIf("lan1", &c, false); err == nil {
			t.Errorf("%+v: accepted", c)
		}
	}
	off := IfCfg{Mode: "off", Address: "1.2.3.4/24"}
	if err := validateIf("lan1", &off, true); err != nil || off.Address != "" {
		t.Errorf("off: %v %+v", err, off)
	}
}

func TestValidateVLANs(t *testing.T) {
	c := PortCfg{IfCfg: IfCfg{Mode: "off"}, VLANs: []VLANCfg{
		{ID: 20, Name: " Dante sekundär ", IfCfg: IfCfg{Mode: "dhcp"}},
		{ID: 10, Name: "MA-Net (2)", IfCfg: static("10.10.0.2/24")},
	}}
	if err := validatePort("lan2", &c); err != nil {
		t.Fatal(err)
	}
	if c.VLANs[0].ID != 10 || c.VLANs[1].Name != "Dante sekundär" {
		t.Errorf("not sorted or trimmed: %+v", c.VLANs)
	}
	bad := [][]VLANCfg{
		{{ID: 0, IfCfg: IfCfg{Mode: "dhcp"}}},
		{{ID: 4095, IfCfg: IfCfg{Mode: "dhcp"}}},
		{{ID: 5, IfCfg: IfCfg{Mode: "dhcp"}}, {ID: 5, IfCfg: IfCfg{Mode: "dhcp"}}},
		{{ID: 5, Name: "a;rm -rf", IfCfg: IfCfg{Mode: "dhcp"}}},
		{{ID: 5, Name: "x\nVLAN=evil", IfCfg: IfCfg{Mode: "dhcp"}}},
		{{ID: 5, IfCfg: IfCfg{Mode: "off"}}},
	}
	for _, v := range bad {
		c := PortCfg{IfCfg: IfCfg{Mode: "dhcp"}, VLANs: v}
		if err := validatePort("lan2", &c); err == nil {
			t.Errorf("%+v: accepted", v)
		}
	}
	many := PortCfg{IfCfg: IfCfg{Mode: "dhcp"}}
	for i := 1; i <= maxVLANs+1; i++ {
		many.VLANs = append(many.VLANs, VLANCfg{ID: i, IfCfg: IfCfg{Mode: "dhcp"}})
	}
	if validatePort("lan2", &many) == nil {
		t.Error("too many VLANs accepted")
	}
}

func TestOverlap(t *testing.T) {
	c := defaultNetCfg()
	c.Ports["lan1"] = PortCfg{IfCfg: static("192.168.1.10/24")}
	c.Ports["lan2"] = PortCfg{IfCfg: IfCfg{Mode: "dhcp", Fallback: "192.168.1.20/24"}}
	if checkOverlap(c) == nil {
		t.Error("port overlap not detected")
	}
	c.Ports["lan2"] = PortCfg{IfCfg: IfCfg{Mode: "dhcp"}, VLANs: []VLANCfg{{ID: 10, IfCfg: static("192.168.1.30/24")}}}
	if checkOverlap(c) == nil {
		t.Error("VLAN overlap not detected")
	}
	c.Ports["lan2"] = PortCfg{IfCfg: IfCfg{Mode: "dhcp", Fallback: "192.168.2.20/24"}}
	if err := checkOverlap(c); err != nil {
		t.Error(err)
	}
}

func TestRender(t *testing.T) {
	want := func(s string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(s, p) {
				t.Errorf("lacks %q:\n%s", p, s)
			}
		}
	}
	st := renderNetwork("lan1", 100, IfCfg{Mode: "static", Address: "192.168.1.10/24", Gateway: "192.168.1.1", DNS: []string{"1.1.1.1"}}, nil, false)
	want(st, "Name=lan1", "Address=192.168.1.10/24", "Gateway=192.168.1.1", "Metric=100", "DNS=1.1.1.1", "MulticastDNS=yes")
	if strings.Contains(st, "LinkLocalAddressing=yes") {
		t.Errorf("a static port needs no 169.254 address:\n%s", st)
	}
	want(renderNetwork("lan2", 200, IfCfg{Mode: "dhcp"}, nil, false), "DHCP=yes", "RouteMetric=200", "MulticastDNS=yes", "LinkLocalAddressing=yes")

	c := defaultNetCfg()
	c.Ports["lan2"] = PortCfg{IfCfg: IfCfg{Mode: "off"}, VLANs: []VLANCfg{
		{ID: 10, IfCfg: IfCfg{Mode: "dhcp"}}, {ID: 20, IfCfg: static("10.20.0.2/24")},
	}}
	files := renderFiles(c, "")
	if len(files) != 6 {
		t.Errorf("want 2 port + 4 VLAN files, got %d", len(files))
	}
	trunk := files["21-lan2.network"]
	want(trunk, "VLAN=lan2.10", "VLAN=lan2.20", "RequiredForOnline=no", "LinkLocalAddressing=no")
	if strings.Contains(trunk, "DHCP=") || strings.Contains(trunk, "Address=") || strings.Contains(trunk, "MulticastDNS") {
		t.Errorf("trunk port must have no address:\n%s", trunk)
	}
	want(files["30-enzo-lan2.10.netdev"], "Name=lan2.10", "Kind=vlan", "Id=10")
	want(files["30-enzo-lan2.10.network"], "Name=lan2.10", "DHCP=yes", "RouteMetric=210", "RequiredForOnline=no", "MulticastDNS=yes")
	want(files["30-enzo-lan2.20.network"], "Address=10.20.0.2/24")

	if bcast(netip.MustParsePrefix("10.1.1.38/24")).String() != "10.1.1.255" {
		t.Error("broadcast")
	}
}

func TestJournal(t *testing.T) {
	path := t.TempDir() + "/network.rollback.json"
	c := defaultNetCfg()
	c.Ports["lan2"] = PortCfg{IfCfg: IfCfg{Mode: "off"}, VLANs: []VLANCfg{{ID: 10, IfCfg: IfCfg{Mode: "dhcp"}}}}
	in := netJournal{c, map[string][]byte{"20-lan1.network": []byte("[Match]\nName=lan1\n")}}
	if err := writeJournal(path, in); err != nil {
		t.Fatal(err)
	}
	var out netJournal
	if !readJournal(path, &out) || out.Cfg.Ports["lan2"].VLANs[0].ID != 10 || string(out.Files["20-lan1.network"]) != "[Match]\nName=lan1\n" {
		t.Errorf("journal round trip: %+v", out)
	}
	if readJournal(path+".missing", &out) {
		t.Error("missing journal reported as present")
	}
}

func TestInterfaceOf(t *testing.T) {
	for file, want := range map[string]string{
		"20-lan1.network": "lan1", "21-lan2.network": "lan2",
		"30-enzo-lan2.10.network": "lan2.10", "30-enzo-lan2.10.netdev": "", "90-usb-ethernet.network": "",
		"25-enzo-br0.network": "br0", "15-enzo-br0.netdev": "", "30-enzo-br0.10.network": "br0.10",
	} {
		if got := interfaceOf(file); got != want {
			t.Errorf("%s: got %q, want %q", file, got, want)
		}
	}
}

func TestSwitchMode(t *testing.T) {
	sep := defaultNetCfg()
	sep.Ports["lan1"] = PortCfg{IfCfg: static("10.1.1.5/24")}
	req := sep
	req.Mode = "switch"
	req.Bridge = PortCfg{IfCfg: IfCfg{Mode: "static", Address: "10.1.1.9/24"}, VLANs: []VLANCfg{{ID: 10, IfCfg: IfCfg{Mode: "dhcp"}}}}
	sw, err := validateNet(req)
	if err != nil {
		t.Fatal(err) // the stored lan1 address is inactive in switch mode: no overlap with br0
	}
	if names := sw.netdevs(); !slices.Equal(names, []string{"br0.10", "br0"}) {
		t.Errorf("netdevs: %v", names)
	}
	if got := len(sw.links()); got != 2 {
		t.Errorf("switch mode has br0 and br0.10 only, got %d links", got)
	}
	if sw.Ports["lan1"].Address != "10.1.1.5/24" {
		t.Error("the port settings must be kept for switching back")
	}

	files := renderFiles(sw, "00:60:9f:a3:fc:44")
	want := func(name string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(files[name], p) {
				t.Errorf("%s lacks %q:\n%s", name, p, files[name])
			}
		}
	}
	want("20-lan1.network", "Name=lan1", "Bridge=br0", "LinkLocalAddressing=no")
	want("21-lan2.network", "Name=lan2", "Bridge=br0")
	want("15-enzo-br0.netdev", "Kind=bridge", "MACAddress=00:60:9f:a3:fc:44", "STP=yes", "MulticastSnooping=no")
	want("25-enzo-br0.network", "Name=br0", "Address=10.1.1.9/24", "VLAN=br0.10", "MulticastDNS=yes")
	want("30-enzo-br0.10.netdev", "Name=br0.10", "Id=10")
	if strings.Contains(files["20-lan1.network"], "DHCP=") || strings.Contains(files["20-lan1.network"], "Address=") {
		t.Errorf("a bridge port has no address:\n%s", files["20-lan1.network"])
	}
	if _, ok := renderFiles(sep, "")["15-enzo-br0.netdev"]; ok {
		t.Error("separate mode must not create br0")
	}
	// back to separate ports: br0 and its VLAN are deleted
	if removed := minus(sw.netdevs(), sep.netdevs()); !slices.Equal(removed, []string{"br0.10", "br0"}) {
		t.Errorf("removed: %v", removed)
	}
	if _, err := validateNet(NetCfg{Mode: "hub", Ports: sep.Ports}); err == nil {
		t.Error("unknown mode accepted")
	}
	if !isPortFile("21-lan2.network") || isPortFile("25-enzo-br0.network") {
		t.Error("isPortFile")
	}
}

func TestModeChangeLockout(t *testing.T) {
	webOnlyLan1 := FwCfg{Enabled: true, Zones: map[string]fwZone{
		"lan1": {Policy: "services", Services: []string{"webui"}},
		"*":    {Policy: "services", Services: []string{"ssh"}},
	}}
	if lockoutAfterModeChange(webOnlyLan1, "lan1", false, true) == "" {
		t.Error("switching to br0 falls into the * zone without the WebUI: must be refused")
	}
	if lockoutAfterModeChange(webOnlyLan1, "lan1", false, false) != "" {
		t.Error("no mode change, no lockout check")
	}
	off := webOnlyLan1
	off.Enabled = false
	if lockoutAfterModeChange(off, "lan1", false, true) != "" {
		t.Error("a disabled firewall blocks nothing")
	}
	withBr := FwCfg{Enabled: true, Zones: map[string]fwZone{"br0.10": {Policy: "open"}, "*": {Policy: "services"}}}
	if lockoutAfterModeChange(withBr, "lan2.10", false, true) != "" {
		t.Error("a client on lan2.10 arrives on br0.10, which is open")
	}
	if lockoutAfterModeChange(withBr, "br0.10", true, false) == "" {
		t.Error("back to separate ports: lan1.10/lan2.10 fall into * without the WebUI")
	}
}

// -dhcp-client-id mac (Raspberry Pi setup) keeps the DHCP identity; without it nothing changes (Enzo).
func TestDHCPClientID(t *testing.T) {
	c := IfCfg{Mode: "dhcp"}
	if s := renderNetwork("lan1", 100, c, nil, false); strings.Contains(s, "ClientIdentifier") {
		t.Errorf("default must not set ClientIdentifier:\n%s", s)
	}
	dhcpClientID = "mac"
	defer func() { dhcpClientID = "" }()
	if s := renderNetwork("lan1", 100, c, nil, false); !strings.Contains(s, "[DHCPv4]\nClientIdentifier=mac\nRouteMetric=100\n") {
		t.Errorf("ClientIdentifier=mac missing:\n%s", s)
	}
	if s := renderNetwork("lan1", 100, IfCfg{Mode: "static", Address: "10.0.0.2/24"}, nil, false); strings.Contains(s, "ClientIdentifier") {
		t.Errorf("static must not get a client id:\n%s", s)
	}
}

// Ports: the lanN that exist or have a configuration file; lan1+lan2 when there are none.
func TestDetectPorts(t *testing.T) {
	dir, netDir := t.TempDir(), t.TempDir()
	names := func(p []portDef) (s []string) {
		for _, x := range p {
			s = append(s, x.Name+" "+x.File+" "+fmt.Sprint(x.Metric))
		}
		return
	}
	if got := names(detectPorts(dir, netDir)); !slices.Equal(got, []string{"lan1 20-lan1.network 100", "lan2 21-lan2.network 200"}) {
		t.Errorf("none present: %v", got)
	}
	for _, n := range []string{"lan1", "lan3", "eth0", "lan9"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := names(detectPorts(dir, netDir)); !slices.Equal(got, []string{"lan1 20-lan1.network 100", "lan3 22-lan3.network 300"}) {
		t.Errorf("lan1+lan3: %v", got)
	}
	// lan2 is not there (yet) but has its settings: it stays
	if err := os.WriteFile(filepath.Join(netDir, "21-lan2.network"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := names(detectPorts(dir, netDir)); len(got) != 3 || got[1] != "lan2 21-lan2.network 200" {
		t.Errorf("configured lan2: %v", got)
	}
}

// One port: no switch mode. Three ports: all three join br0, and the lockout check covers each.
func TestPortsVariable(t *testing.T) {
	saved := ports
	defer func() { ports = saved }()
	ports = []portDef{portNumber(1)}
	c := defaultNetCfg()
	c.Mode = "switch"
	if _, err := validateNet(c); err == nil {
		t.Error("switch mode accepted with one port")
	}
	ports = []portDef{portNumber(1), portNumber(2), portNumber(3)}
	c = defaultNetCfg()
	c.Mode = "switch"
	next, err := validateNet(c)
	if err != nil {
		t.Fatal(err)
	}
	files := renderFiles(next, "")
	for _, f := range []string{"20-lan1.network", "21-lan2.network", "22-lan3.network"} {
		if !strings.Contains(files[f], "Bridge=br0") {
			t.Errorf("%s not in the bridge:\n%s", f, files[f])
		}
	}
	fw := FwCfg{Enabled: true, Zones: map[string]fwZone{
		"lan1": {Policy: "open"}, "lan2": {Policy: "open"}, "lan3": {Policy: "services", Services: []string{"ssh"}}}}
	if msg := lockoutAfterModeChange(fw, "br0", true, false); !strings.Contains(msg, "lan3") {
		t.Errorf("lockout check missed lan3: %q", msg)
	}
}
