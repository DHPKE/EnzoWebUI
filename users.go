package main

import (
	"bufio"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Groups the UI offers; only those that exist on the system are shown.
var manageableGroups = []string{"sudo", "dialout", "audio", "video", "i2c", "plugdev", "netdev"}

var groupInfo = map[string]string{
	"sudo":    "administrator (can use sudo and change settings here)",
	"dialout": "serial ports (RS-232 /dev/ttymxc1)",
	"audio":   "sound card (3.5 mm jack, HDMI audio)",
	"video":   "GPU, video codec and display",
	"i2c":     "I2C buses",
	"plugdev": "removable devices",
	"netdev":  "network devices",
}

var usernameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,30}$`)

func validUsername(u string) bool { return usernameRe.MatchString(u) }

type groupEntry struct {
	name    string
	gid     int
	members []string
}

func readGroups() []groupEntry {
	f, err := os.Open("/etc/group")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []groupEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) < 4 {
			continue
		}
		gid, _ := strconv.Atoi(p[2])
		var m []string
		if p[3] != "" {
			m = strings.Split(p[3], ",")
		}
		out = append(out, groupEntry{p[0], gid, m})
	}
	return out
}

type passwdEntry struct {
	name  string
	uid   int
	gid   int
	gecos string
	home  string
	shell string
}

func readPasswd() []passwdEntry {
	f, err := os.Open("/etc/passwd")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []passwdEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) < 7 {
			continue
		}
		uid, _ := strconv.Atoi(p[2])
		gid, _ := strconv.Atoi(p[3])
		out = append(out, passwdEntry{p[0], uid, gid, p[4], p[5], p[6]})
	}
	return out
}

func userGroups(user string) []string {
	var primary = -1
	for _, p := range readPasswd() {
		if p.name == user {
			primary = p.gid
		}
	}
	var gs []string
	for _, g := range readGroups() {
		if g.gid == primary || slices.Contains(g.members, user) {
			gs = append(gs, g.name)
		}
	}
	return gs
}

func inGroup(user, group string) bool { return slices.Contains(userGroups(user), group) }

func groupExists(name string) bool {
	return slices.ContainsFunc(readGroups(), func(g groupEntry) bool { return g.name == name })
}

func isHumanUser(p passwdEntry) bool { return p.uid >= 1000 && p.uid < 60000 }

func admins() []string {
	var out []string
	for _, p := range readPasswd() {
		if isHumanUser(p) && inGroup(p.name, adminGroup) && shadowUsable(p.name) {
			out = append(out, p.name)
		}
	}
	return out
}

func shadowUsable(user string) bool {
	h := shadowHash(user)
	return h != "" && !strings.HasPrefix(h, "!") && !strings.HasPrefix(h, "*")
}

// run executes a command with fixed arguments (never through a shell).
func run(stdin string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ---- handlers ----

type userView struct {
	Name     string   `json:"name"`
	UID      int      `json:"uid"`
	FullName string   `json:"fullName"`
	Shell    string   `json:"shell"`
	Groups   []string `json:"groups"`
	Login    bool     `json:"login"` // has a usable password
	Self     bool     `json:"self"`
}

func (s *server) handleUsersList(w http.ResponseWriter, _ *http.Request, sess *session) {
	var users []userView
	for _, p := range readPasswd() {
		if !isHumanUser(p) {
			continue
		}
		users = append(users, userView{
			Name: p.name, UID: p.uid, FullName: strings.Split(p.gecos, ",")[0], Shell: p.shell,
			Groups: userGroups(p.name), Login: shadowUsable(p.name), Self: p.name == sess.User,
		})
	}
	type gv struct {
		Name string `json:"name"`
		Info string `json:"info"`
	}
	var groups []gv
	for _, g := range manageableGroups {
		if groupExists(g) {
			groups = append(groups, gv{g, groupInfo[g]})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users, "groups": groups})
}

func filterGroups(in []string) ([]string, error) {
	var out []string
	for _, g := range in {
		if !slices.Contains(manageableGroups, g) || !groupExists(g) {
			return nil, fmt.Errorf("unknown group %q", g)
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out, nil
}

func checkNewPassword(p string) error {
	if len(p) < 8 {
		return fmt.Errorf("the password must have at least 8 characters")
	}
	if strings.ContainsAny(p, ":\n\r") {
		return fmt.Errorf("the password must not contain ':' or line breaks")
	}
	return nil
}

func (s *server) handleUserCreate(w http.ResponseWriter, r *http.Request, _ *session) {
	var req struct {
		Name     string   `json:"name"`
		FullName string   `json:"fullName"`
		Password string   `json:"password"`
		Groups   []string `json:"groups"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	if !validUsername(req.Name) {
		fail(w, http.StatusBadRequest, "User names: lowercase letters, digits, '-' and '_', starting with a letter, at most 31 characters.")
		return
	}
	if slices.ContainsFunc(readPasswd(), func(p passwdEntry) bool { return p.name == req.Name }) {
		fail(w, http.StatusConflict, "This user already exists.")
		return
	}
	if strings.ContainsAny(req.FullName, ":,\n\r") || len(req.FullName) > 64 {
		fail(w, http.StatusBadRequest, "The full name must not contain ':' or ','.")
		return
	}
	if err := checkNewPassword(req.Password); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	groups, err := filterGroups(req.Groups)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	args := []string{"-m", "-s", "/bin/bash", "-U"}
	if req.FullName != "" {
		args = append(args, "-c", req.FullName)
	}
	if len(groups) > 0 {
		args = append(args, "-G", strings.Join(groups, ","))
	}
	args = append(args, "--", req.Name)
	if _, err := run("", "useradd", args...); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := run(req.Name+":"+req.Password+"\n", "chpasswd"); err != nil {
		_, _ = run("", "userdel", "-r", "--", req.Name)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *server) lookupHuman(w http.ResponseWriter, name string) bool {
	if validUsername(name) && slices.ContainsFunc(readPasswd(), func(p passwdEntry) bool { return p.name == name && isHumanUser(p) }) {
		return true
	}
	fail(w, http.StatusNotFound, "No such user.")
	return false
}

func (s *server) handleUserUpdate(w http.ResponseWriter, r *http.Request, sess *session) {
	name := r.PathValue("name")
	if !s.lookupHuman(w, name) {
		return
	}
	var req struct {
		Password *string  `json:"password"`
		Groups   []string `json:"groups"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Groups != nil {
		groups, err := filterGroups(req.Groups)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		if !slices.Contains(groups, adminGroup) && inGroup(name, adminGroup) {
			if name == sess.User {
				fail(w, http.StatusBadRequest, "You cannot remove yourself from the sudo group.")
				return
			}
			if a := admins(); len(a) <= 1 && slices.Contains(a, name) {
				fail(w, http.StatusBadRequest, "This is the last administrator.")
				return
			}
		}
		// keep memberships in groups the UI does not manage
		keep := groups
		for _, g := range userGroups(name) {
			if !slices.Contains(manageableGroups, g) && g != name {
				keep = append(keep, g)
			}
		}
		if _, err := run("", "usermod", "-G", strings.Join(keep, ","), "--", name); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		if name != sess.User {
			s.sessions.dropUser(name) // their rights changed: log them in again
		}
	}
	if req.Password != nil {
		if err := checkNewPassword(*req.Password); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, err := run(name+":"+*req.Password+"\n", "chpasswd"); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		if name != sess.User {
			s.sessions.dropUser(name)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *server) handleUserDelete(w http.ResponseWriter, r *http.Request, sess *session) {
	name := r.PathValue("name")
	if !s.lookupHuman(w, name) {
		return
	}
	if name == sess.User {
		fail(w, http.StatusBadRequest, "You cannot delete your own account.")
		return
	}
	if a := admins(); len(a) <= 1 && slices.Contains(a, name) {
		fail(w, http.StatusBadRequest, "This is the last administrator.")
		return
	}
	if out, _ := exec.Command("pgrep", "-u", name).Output(); len(out) > 0 {
		fail(w, http.StatusConflict, "Processes of this user are running (for example a service such as Node-RED). Stop them first.")
		return
	}
	if _, err := run("", "userdel", "-r", "--", name); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.sessions.dropUser(name)
	writeJSON(w, http.StatusOK, map[string]any{})
}
