package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(path string) int64 {
	v, _ := strconv.ParseInt(readTrim(path), 10, 64)
	return v
}

func meminfo() map[string]int64 {
	m := map[string]int64{}
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			v, _ := strconv.ParseInt(f[1], 10, 64)
			m[strings.TrimSuffix(f[0], ":")] = v * 1024
		}
	}
	return m
}

func cmdlineValue(key string) string {
	for _, f := range strings.Fields(readTrim("/proc/cmdline")) {
		if v, ok := strings.CutPrefix(f, key+"="); ok {
			return v
		}
	}
	return ""
}

// ipAddr is the subset of `ip -j addr` we use.
type ipAddr struct {
	IfName    string `json:"ifname"`
	OperState string `json:"operstate"`
	Address   string `json:"address"`
	LinkInfo  *struct {
		InfoKind string `json:"info_kind"`
	} `json:"linkinfo"`
	AddrInfo []struct {
		Family    string `json:"family"`
		Local     string `json:"local"`
		PrefixLen int    `json:"prefixlen"`
		Dynamic   bool   `json:"dynamic"`
		Label     string `json:"label"`
		Scope     string `json:"scope"`
	} `json:"addr_info"`
}

func ipAddrs() []ipAddr {
	out, err := exec.Command("ip", "-j", "-d", "addr").Output()
	if err != nil {
		return nil
	}
	var v []ipAddr
	_ = json.Unmarshal(out, &v)
	return v
}

type ifaceView struct {
	Name    string   `json:"name"`
	State   string   `json:"state"`
	MAC     string   `json:"mac"`
	Speed   int64    `json:"speed"`
	IPv4    []string `json:"ipv4"`
	IPv6    []string `json:"ipv6"`
	Kind    string   `json:"kind"`
	Gateway string   `json:"gateway"`
}

func defaultGateways() map[string]string {
	out, err := exec.Command("ip", "-j", "-4", "route", "show", "default").Output()
	gw := map[string]string{}
	if err != nil {
		return gw
	}
	var routes []struct {
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
	}
	_ = json.Unmarshal(out, &routes)
	for _, r := range routes {
		if _, ok := gw[r.Dev]; !ok {
			gw[r.Dev] = r.Gateway
		}
	}
	return gw
}

func interfaces() []ifaceView {
	gws := defaultGateways()
	var out []ifaceView
	for _, a := range ipAddrs() {
		if a.IfName == "lo" || a.IfName == "end0" || strings.HasPrefix(a.IfName, "zram") {
			continue
		}
		// kernel's built-in IPv6-in-IPv4 tunnel devices (sit0, ip6tnl0, ...) are never configured
		if a.LinkInfo != nil && slices.Contains([]string{"sit", "ipip", "ip6tnl", "gre", "ip6gre"}, a.LinkInfo.InfoKind) {
			continue
		}
		v := ifaceView{Name: a.IfName, State: a.OperState, MAC: a.Address, Gateway: gws[a.IfName]}
		if a.LinkInfo != nil {
			v.Kind = a.LinkInfo.InfoKind
		}
		if sp := readInt("/sys/class/net/" + a.IfName + "/speed"); sp > 0 {
			v.Speed = sp
		}
		for _, ai := range a.AddrInfo {
			s := ai.Local + "/" + strconv.Itoa(ai.PrefixLen)
			if ai.Family == "inet" {
				if ai.Label == a.IfName+":fb" {
					s += " (fallback)"
				} else if ai.Dynamic {
					s += " (DHCP)"
				}
				v.IPv4 = append(v.IPv4, s)
			} else if ai.Scope == "global" {
				v.IPv6 = append(v.IPv6, s)
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request, _ *session) {
	var si syscall.Sysinfo_t
	_ = syscall.Sysinfo(&si)
	var fs syscall.Statfs_t
	_ = syscall.Statfs("/", &fs)
	mi := meminfo()
	host, _ := os.Hostname()
	load := strings.Fields(readTrim("/proc/loadavg"))
	if len(load) > 3 {
		load = load[:3]
	}
	cpu := "/sys/devices/system/cpu/cpu0/cpufreq/"
	writeJSON(w, http.StatusOK, map[string]any{
		"hostname":   host,
		"kernel":     readTrim("/proc/sys/kernel/osrelease"),
		"os":         osName(),
		"serial":     cmdlineValue("androidboot.serialno"),
		"time":       time.Now().Format(time.RFC3339),
		"uptime":     si.Uptime,
		"load":       load,
		"tempC":      float64(readInt("/sys/class/thermal/thermal_zone0/temp")) / 1000,
		"throttling": readInt("/sys/class/thermal/cooling_device0/cur_state") > 0,
		"cpuMHz":     readInt(cpu+"scaling_cur_freq") / 1000,
		"cpuMaxMHz":  readInt(cpu+"cpuinfo_max_freq") / 1000,
		"memTotal":   mi["MemTotal"],
		"memAvail":   mi["MemAvailable"],
		"swapTotal":  mi["SwapTotal"],
		"swapFree":   mi["SwapFree"],
		"diskTotal":  int64(fs.Blocks) * int64(fs.Bsize),
		"diskFree":   int64(fs.Bavail) * int64(fs.Bsize),
		"interfaces": interfaces(),
	})
}

func osName() string {
	b, _ := os.ReadFile("/etc/os-release")
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return "Linux"
}

var hostnameRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func (s *server) handleSystem(w http.ResponseWriter, r *http.Request, _ *session) {
	switch r.PathValue("action") {
	case "reboot", "poweroff":
		action := r.PathValue("action")
		writeJSON(w, http.StatusOK, map[string]any{})
		go func() {
			time.Sleep(time.Second)
			_ = exec.Command("systemctl", action).Run()
		}()
	case "hostname":
		var req struct {
			Hostname string `json:"hostname"`
		}
		if err := readJSON(r, &req); err != nil || !hostnameRe.MatchString(req.Hostname) {
			fail(w, http.StatusBadRequest, "Host names: letters, digits and '-', at most 63 characters.")
			return
		}
		if _, err := run("", "hostnamectl", "set-hostname", req.Hostname); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		updateHostsFile(req.Hostname)
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		fail(w, http.StatusNotFound, "unknown action")
	}
}

// updateHostsFile points the 127.0.1.1 line at the new host name.
func updateHostsFile(name string) {
	b, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return
	}
	lines := strings.Split(string(b), "\n")
	found := false
	for i, l := range lines {
		if strings.HasPrefix(l, "127.0.1.1") {
			lines[i] = "127.0.1.1\t" + name
			found = true
		}
	}
	if !found {
		lines = append([]string{"127.0.1.1\t" + name}, lines...)
	}
	_ = os.WriteFile("/etc/hosts", []byte(strings.Join(lines, "\n")), 0o644)
}
