package main

import (
	"os/exec"
	"testing"
)

// every app script must be valid bash (prelude included)
func TestAppScriptsSyntax(t *testing.T) {
	for _, a := range apps {
		for name, s := range map[string]string{"install": a.install, "remove": a.remove, "update": a.update, "check": a.check} {
			if s == "" {
				continue
			}
			out, err := exec.Command("bash", "-n", "-c", prelude+s).CombinedOutput()
			if err != nil {
				t.Errorf("%s %s: %v\n%s", a.ID, name, err, out)
			}
		}
	}
}
