package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValidateFirewall(t *testing.T) {
	c := FwCfg{Enabled: true, Zones: map[string]fwZone{
		"lan1": {Policy: "services", Services: []string{"webui", "ssh", "ssh"},
			Custom: []fwRule{{Proto: "tcp", Port: " 8000-8010 ", From: "10.1.1.7/24"}, {Proto: "udp", Port: "7000", From: "fd00::1"}}},
	}}
	if err := validateFw(&c); err != nil {
		t.Fatal(err)
	}
	z := c.Zones["lan1"]
	if len(z.Services) != 2 || z.Custom[0].Port != "8000-8010" || z.Custom[0].From != "10.1.1.0/24" || z.Custom[1].From != "fd00::1/128" {
		t.Errorf("not normalised: %+v", z)
	}
	if _, ok := c.Zones[otherZone]; !ok {
		t.Error("default zone for other interfaces missing")
	}

	bad := []fwZone{
		{Policy: "drop"},
		{Policy: "services", Services: []string{"telnet"}},
		{Policy: "services", Custom: []fwRule{{Proto: "icmp", Port: "1"}}},
		{Policy: "services", Custom: []fwRule{{Proto: "tcp", Port: "0"}}},
		{Policy: "services", Custom: []fwRule{{Proto: "tcp", Port: "70000"}}},
		{Policy: "services", Custom: []fwRule{{Proto: "tcp", Port: "90-80"}}},
		{Policy: "services", Custom: []fwRule{{Proto: "tcp", Port: "22; flush ruleset"}}},
		{Policy: "services", Custom: []fwRule{{Proto: "tcp", Port: "22", From: "evil }"}}},
	}
	for _, z := range bad {
		c := FwCfg{Zones: map[string]fwZone{"lan1": z}}
		if validateFw(&c) == nil {
			t.Errorf("%+v: accepted", z)
		}
	}
	for _, name := range []string{"", "a b", `x"y`, strings.Repeat("a", 16)} {
		c := FwCfg{Zones: map[string]fwZone{name: {Policy: "open"}}}
		if validateFw(&c) == nil {
			t.Errorf("interface %q accepted", name)
		}
	}
}

func TestRenderFirewall(t *testing.T) {
	off := renderFirewall(FwCfg{})
	if strings.Contains(off, "chain") || !strings.Contains(off, "delete table inet enzo_firewall") {
		t.Errorf("disabled firewall must only remove the table:\n%s", off)
	}
	c := FwCfg{Enabled: true, Zones: map[string]fwZone{
		"lan1":    {Policy: "services", Services: []string{"webui", "ping", "dns", "iperf3"}, Custom: []fwRule{{Proto: "tcp", Port: "8000", From: "10.0.0.0/8"}}},
		"lan2.10": {Policy: "open"},
	}}
	if err := validateFw(&c); err != nil {
		t.Fatal(err)
	}
	s := renderFirewall(c)
	for _, want := range []string{
		"policy drop;", `iifname "lan1" goto zone_0`, `iifname "lan2.10" goto zone_1`, "goto zone_other",
		"tcp dport { 9090, 53, 5201 } accept", "udp dport { 53, 5201 } accept", "icmp type echo-request accept",
		"ip saddr 10.0.0.0/8 tcp dport 8000 accept", "udp sport 67 udp dport 68 accept",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if !strings.Contains(s, "chain zone_1 {\n\t\t# lan2.10\n\t\taccept") {
		t.Errorf("open zone:\n%s", s)
	}
}

func TestFirewallLoadDropsRemovedServices(t *testing.T) {
	dir := t.TempDir()
	saved := `{"enabled":true,"zones":{"lan1":{"policy":"services","services":["webui","avakiosc","ssh"]}}}`
	if err := os.WriteFile(filepath.Join(dir, fwConfFile), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newFwManager(dir)
	if got := m.cfg.Zones["lan1"].Services; !slices.Equal(got, []string{"webui", "ssh"}) {
		t.Errorf("services = %v", got)
	}
	if err := validateFw(&m.cfg); err != nil {
		t.Errorf("loaded config does not validate: %v", err)
	}
}
