package main

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestUpdateReport(t *testing.T) {
	u := newUpdateManager()
	if u.report("plain log line") {
		t.Error("a normal line was taken out of the log")
	}
	for _, l := range []string{
		"@@start",
		"@@app mosquitto 2.0.21-1 2.0.22-1",
		"@@app iperf3 3.18-2 3.18-2",
		"@@app avantp 4362467 4362467abcdef",
		"@@app nosuchapp 1 2",                   // unknown app: ignored
		"@@app tailscale $(reboot) 1.2",         // not a version: shown as ?
		"@@system libc6 openssl ../../etc bad;", // invalid names dropped
		"@@webui 20261220 r7-abc1234",
		"@@error Could not refresh the Debian package lists",
		"@@done",
	} {
		if !u.report(l) {
			t.Errorf("%q not taken", l)
		}
	}
	st := u.status()
	if !st.Apps["mosquitto"].Available || st.Apps["iperf3"].Available || st.Apps["avantp"].Available {
		t.Errorf("availability: %+v", st.Apps)
	}
	if _, ok := st.Apps["nosuchapp"]; ok {
		t.Error("unknown app stored")
	}
	if ts := st.Apps["tailscale"]; ts.Current != "?" || ts.Available {
		t.Errorf("unsafe version accepted: %+v", ts)
	}
	if strings.Join(st.System, " ") != "libc6 openssl" {
		t.Errorf("system packages %v", st.System)
	}
	if !st.WebUI.Available || st.WebUI.Latest != "r7-abc1234" {
		t.Errorf("webui %+v", st.WebUI)
	}
	if len(st.Errors) != 1 || st.Checked.IsZero() {
		t.Errorf("errors %v checked %v", st.Errors, st.Checked)
	}
	u.report("@@start")
	if len(u.status().Errors) != 0 {
		t.Error("a new check keeps old errors")
	}
}

func TestSameVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"1.2", "1.2", true},
		{"4362467", "4362467abcdef0", true},
		{"4362467", "4362468", false},
		{"4362467-dirty", "4362467", false},
		{"1.2", "1.20", false},
	} {
		if got := sameVersion(c.a, c.b); got != c.same {
			t.Errorf("sameVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestUpdateScripts(t *testing.T) {
	for _, a := range apps {
		if a.Available && (a.check == "") != (a.update == "") {
			t.Errorf("%s: needs both a check and an update script", a.ID)
		}
		if a.update != "" && !a.Updatable {
			t.Errorf("%s: not marked updatable", a.ID)
		}
	}
	s := appUpdateScript(appByID("mosquitto"))
	for _, want := range []string{"upgrade_pkgs mosquitto", "set -f; set --", "@@app mosquitto", "@@system"} {
		if !strings.Contains(s, want) {
			t.Errorf("update script lacks %q", want)
		}
	}
	c := checkScript()
	if !strings.Contains(c, "@@start") || !strings.Contains(c, "@@done") || !strings.Contains(c, "/"+updateRepo+"/releases/latest/download/VERSION") {
		t.Error("check script incomplete")
	}
	w := webuiUpdateScript()
	for _, want := range []string{"sha256sum -c --strict", "-version", "systemd-run", "enzo-webui.prev", "/releases/download/$tag"} {
		if !strings.Contains(w, want) {
			t.Errorf("webui update lacks %q", want)
		}
	}
	if !repoRe.MatchString(updateRepo) || repoRe.MatchString("a/b;rm") || repoRe.MatchString("../x") {
		t.Error("repository name check")
	}
}

// Every generated script must at least parse (bash -n), with the prelude.
func TestUpdateScriptsParse(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	scripts := map[string]string{"check": checkScript(), "webui": webuiUpdateScript(), "system": systemUpgrade + systemCheck}
	for _, a := range apps {
		if a.update != "" {
			scripts["update "+a.ID] = appUpdateScript(a)
			scripts["check "+a.ID] = appCheck(a)
		}
	}
	for name, s := range scripts {
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = strings.NewReader(prelude + s)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// The self-update fetches the release file of this processor; the armv7 name never changes (installed
// WebUIs look for it).
func TestWebuiAsset(t *testing.T) {
	a := webuiAsset()
	if runtime.GOARCH == "arm" && a != "enzo-webui-armv7" || runtime.GOARCH != "arm" && a != "enzo-webui-"+runtime.GOARCH {
		t.Errorf("asset %q on %s", a, runtime.GOARCH)
	}
	w := webuiUpdateScript()
	if strings.Count(w, a) < 4 || strings.Contains(w, "%!") {
		t.Errorf("update script does not use %q throughout:\n%s", a, w)
	}
}
