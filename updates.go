package main

// Software updates. A check job asks every installed app, Debian and the
// release repository of this WebUI for the installed and the newest version.
// The scripts report on their output with lines starting with "@@", which the
// job runner hands to the update manager instead of the job log:
//
//	@@app <id> <installed> <latest>
//	@@system <package> <package> ...   (Debian packages that can be upgraded)
//	@@webui <installed> <latest>
//	@@error <text>
//	@@done
//
// Every update job ends with the same report for what it updated, so the
// shown state is current without another check.

import (
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// GitHub repository whose latest release holds the WebUI: enzo-webui-armv7 (32-bit ARM),
// enzo-webui-arm64 (64-bit ARM), VERSION and SHA256SUMS. Set with -update-repo.
var updateRepo = "DHPKE/EnzoWebUI"

var repoRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// a version as reported by a script; anything else is shown as "?"
var versionRe = regexp.MustCompile(`^[A-Za-z0-9.+~:_/-]{1,64}$`)
var pkgNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,63}$`)
var commitRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

type verInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
}

type updateStatus struct {
	Checked time.Time          `json:"checked"` // zero: never checked since the WebUI started
	Apps    map[string]verInfo `json:"apps"`
	System  []string           `json:"system"` // upgradable Debian packages
	WebUI   verInfo            `json:"webui"`
	Errors  []string           `json:"errors"`
}

type updateManager struct {
	mu sync.Mutex
	st updateStatus
}

func newUpdateManager() *updateManager {
	return &updateManager{st: updateStatus{Apps: map[string]verInfo{}, System: []string{}, Errors: []string{},
		WebUI: verInfo{Current: version}}}
}

func (u *updateManager) status() updateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.st
	st.Apps = make(map[string]verInfo, len(u.st.Apps))
	for k, v := range u.st.Apps {
		st.Apps[k] = v
	}
	st.System = slices.Clone(u.st.System)
	st.Errors = slices.Clone(u.st.Errors)
	return st
}

func cleanVersion(s string) string {
	if versionRe.MatchString(s) {
		return s
	}
	return "?"
}

func newVerInfo(cur, latest string) verInfo {
	cur, latest = cleanVersion(cur), cleanVersion(latest)
	return verInfo{Current: cur, Latest: latest, Available: cur != "?" && latest != "?" && !sameVersion(cur, latest)}
}

// sameVersion treats abbreviated commit hashes of different length as equal.
func sameVersion(a, b string) bool {
	if a == b {
		return true
	}
	return commitRe.MatchString(a) && commitRe.MatchString(b) && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))
}

// report takes one "@@" line from a job; it returns false for any other line.
func (u *updateManager) report(line string) bool {
	if !strings.HasPrefix(line, "@@") {
		return false
	}
	f := strings.Fields(strings.TrimPrefix(line, "@@"))
	if len(f) == 0 {
		return true
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	switch f[0] {
	case "start":
		u.st.Errors = []string{}
	case "app":
		if len(f) == 4 && appByID(f[1]) != nil {
			u.st.Apps[f[1]] = newVerInfo(f[2], f[3])
		}
	case "system":
		pkgs := []string{}
		for _, p := range f[1:] {
			if pkgNameRe.MatchString(p) && len(pkgs) < 500 {
				pkgs = append(pkgs, p)
			}
		}
		u.st.System = pkgs
	case "webui":
		if len(f) == 3 {
			u.st.WebUI = newVerInfo(f[1], f[2])
		}
	case "error":
		if msg := strings.Join(f[1:], " "); msg != "" && len(u.st.Errors) < 20 {
			u.st.Errors = append(u.st.Errors, truncate(msg, 200))
		}
	case "done":
		u.st.Checked = time.Now()
	}
	return true
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ---- scripts ----

// reports "@@app <id> <installed> <latest>" from the app's check script
func appCheck(a *app) string {
	return fmt.Sprintf("set -f; set -- $( (%s) 2>/dev/null | tail -n 1 ); set +f\necho \"@@app %s ${1:-?} ${2:-?}\"\n", a.check, a.ID)
}

const systemCheck = `echo "@@system $(apt list --upgradable 2>/dev/null | awk -F/ 'NR > 1 && NF > 1 { print $1 }' | tr '\n' ' ')"
`

func webuiCheck() string {
	return fmt.Sprintf(`latest=$(curl -fsSL --max-time 20 https://github.com/%[2]s/releases/latest/download/VERSION 2>/dev/null | head -n 1) ||
  echo "@@error No WebUI release found at github.com/%[2]s"
echo "@@webui %[1]s ${latest:-?}"
`, cleanVersion(version), updateRepo)
}

func checkScript() string {
	var b strings.Builder
	b.WriteString("echo @@start\nstep \"Refreshing the Debian package lists\"\n")
	b.WriteString("apt-get update -q >/dev/null 2>&1 || echo \"@@error Could not refresh the Debian package lists: is the internet reachable?\"\n")
	for _, a := range apps {
		if a.check != "" && a.installed() {
			b.WriteString("step \"Checking " + a.Name + "\"\n" + appCheck(a))
		}
	}
	b.WriteString("step \"Checking Debian packages\"\n" + systemCheck)
	b.WriteString("step \"Checking the WebUI\"\n" + webuiCheck())
	b.WriteString("echo @@done\nstep \"Done.\"\n")
	return b.String()
}

// the update of one app, then its new state
// (in a subshell: traps and variables of one app's script stay there)
func appUpdateScript(a *app) string {
	return "step \"Updating " + a.Name + "\"\n(\n" + a.update + "\n)\n" + appCheck(a) + systemCheck
}

const systemUpgrade = `step "Refreshing the Debian package lists"
apt-get update -q
step "Upgrading the Debian packages"
apt-get -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold upgrade
apt-get -y autoremove
apt-get clean
`

// The new binary is checked, then a separate transient unit swaps it in and
// restarts the WebUI: a restart from inside this job would kill the job before
// it finished. If the new version does not answer on HTTPS within a few
// seconds, the previous binary is put back.
// webuiAsset is the release file built for this processor.
func webuiAsset() string {
	if runtime.GOARCH == "arm" {
		return "enzo-webui-armv7"
	}
	return "enzo-webui-" + runtime.GOARCH
}

func webuiUpdateScript() string {
	return fmt.Sprintf(`need curl ca-certificates
# every file from one release: GitHub caches each releases/latest/download link on its own for a
# while, so right after a new release they can point to different releases
url=$(curl -fsSL --retry 3 --max-time 30 -o /dev/null -w '%%{url_effective}' https://github.com/%[1]s/releases/latest)
tag=${url##*/}
case $tag in ''|*[!A-Za-z0-9._-]*|latest) echo "no latest release found at github.com/%[1]s" >&2; exit 1 ;; esac
base=https://github.com/%[1]s/releases/download/$tag
bin=/usr/local/sbin/enzo-webui
tmp=$(mktemp -d /var/tmp/enzo-webui-update.XXXXXX)
trap 'rm -rf "$tmp"' EXIT
step "Downloading the newest WebUI ($tag) from github.com/%[1]s"
for f in VERSION SHA256SUMS %[3]s; do
  curl -fsSL --retry 3 --max-time 300 -o "$tmp/$f" "$base/$f"
done
step "Checking it"
# both files must be listed: a list without the binary is refused
(cd "$tmp" && grep -E '^[0-9a-f]{64}  (VERSION|%[3]s)$' SHA256SUMS > sums &&
  [ "$(wc -l < sums)" -eq 2 ] && sha256sum -c --strict sums)
chmod 0755 "$tmp/%[3]s"
new=$("$tmp/%[3]s" -version)
echo "installed: %[2]s, new: $new"
install -m 0755 "$tmp/%[3]s" "$bin.new"
step "Installing version $new: the WebUI restarts in a few seconds. Reload the page then."
systemd-run --quiet --collect --unit="enzo-webui-swap-$(date +%%s)" /bin/sh -c '
  sleep 3
  cp -p /usr/local/sbin/enzo-webui /usr/local/sbin/enzo-webui.prev
  mv -f /usr/local/sbin/enzo-webui.new /usr/local/sbin/enzo-webui
  systemctl restart enzo-webui
  for i in 1 2 3 4 5 6 7 8 9 10; do
    sleep 2
    curl -skf -o /dev/null --max-time 3 https://127.0.0.1:9090/ && exit 0
  done
  mv -f /usr/local/sbin/enzo-webui.prev /usr/local/sbin/enzo-webui
  systemctl restart enzo-webui
  logger -t enzo-webui-update "the new version did not start; the previous one is back"'
`, updateRepo, cleanVersion(version), webuiAsset())
}

// ---- handlers ----

func (s *server) handleUpdatesGet(w http.ResponseWriter, _ *http.Request, _ *session) {
	st := s.updates.status()
	writeJSON(w, http.StatusOK, map[string]any{"status": st, "repo": updateRepo})
}

// POST /api/updates/{what}: check, apps (all apps with an update), system, webui
func (s *server) handleUpdatesRun(w http.ResponseWriter, r *http.Request, _ *session) {
	var script string
	switch r.PathValue("what") {
	case "check":
		script = checkScript()
	case "apps":
		st := s.updates.status()
		var b strings.Builder
		for _, a := range apps {
			if st.Apps[a.ID].Available && a.update != "" && a.installed() {
				b.WriteString(appUpdateScript(a))
			}
		}
		if b.Len() == 0 {
			fail(w, http.StatusBadRequest, "No app updates are known. Check for updates first.")
			return
		}
		script = b.String()
	case "system":
		script = systemUpgrade + systemCheck
	case "webui":
		script = webuiUpdateScript()
	default:
		fail(w, http.StatusNotFound, "unknown update")
		return
	}
	j, err := s.apps.startJob("updates", r.PathValue("what"), script, "", s.updates.report)
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j.ID})
}
