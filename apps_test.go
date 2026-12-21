package main

import (
	"runtime"
	"testing"
)

func TestAppInputs(t *testing.T) {
	seen := map[string]bool{}
	for _, a := range apps {
		if seen[a.ID] {
			t.Errorf("duplicate app id %s", a.ID)
		}
		seen[a.ID] = true
		if a.Available && (a.install == "" || a.remove == "" || len(a.marker) == 0) {
			t.Errorf("%s: an available app needs install, remove and marker", a.ID)
		}
		for _, act := range a.Actions {
			if act.Input != nil && act.Input.pattern == nil {
				t.Errorf("%s/%s: input without a validation pattern", a.ID, act.ID)
			}
			switch act.ID {
			case "install", "remove", "start", "stop", "restart", "logs":
				t.Errorf("%s/%s: shadows a built-in action", a.ID, act.ID)
			}
		}
	}

	cases := []struct {
		in   *appInput
		good []string
		bad  []string
	}{
		{iperfHostInput, []string{"192.168.1.20", "iperf.example.com:5202", "host"},
			[]string{"", "-p1", "1.2.3.4;reboot", "a b", "$(id)", "h:123456", "h:"}},
		{ztNetInput, []string{"8056c2e21c000001"}, []string{"8056c2e21c00000", "8056C2E21C000001", "x;8056c2e21c000001"}},
		{passwordInput, []string{"correct horse", "Pa$$w0rd!"}, []string{"short", "with\nnewline"}},
	}
	for _, c := range cases {
		for _, s := range c.good {
			if !c.in.pattern.MatchString(s) {
				t.Errorf("%s: %q rejected", c.in.Label, s)
			}
		}
		for _, s := range c.bad {
			if c.in.pattern.MatchString(s) {
				t.Errorf("%s: %q accepted", c.in.Label, s)
			}
		}
	}
}

// Apps built only for some processors are offered only there (AvaScan: 32- and 64-bit ARM).
func TestAppArches(t *testing.T) {
	a := appByID("avascan")
	if a == nil {
		t.Fatal("avascan missing")
	}
	if want := runtime.GOARCH == "arm" || runtime.GOARCH == "arm64"; a.Available != want {
		t.Errorf("avascan available=%v on %s", a.Available, runtime.GOARCH)
	}
	if code := installAppCLI("no-such-app"); code != 2 {
		t.Errorf("unknown app: exit %d", code)
	}
}
