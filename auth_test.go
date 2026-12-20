package main

import (
	"strings"
	"testing"
)

func TestHashes(t *testing.T) {
	// generated with: mkpasswd -m yescrypt / mkpasswd -m sha-512 'debian'
	for _, h := range []string{yescryptDebian, sha512Debian} {
		if !checkHash(h, "debian") {
			t.Errorf("%.12s: correct password rejected", h)
		}
		if checkHash(h, "Debian") || checkHash(h, "") {
			t.Errorf("%.12s: wrong password accepted", h)
		}
	}
	for _, h := range []string{"", "!", "*", "!" + yescryptDebian, "$1$abc$def"} {
		if checkHash(h, "debian") {
			t.Errorf("%q must never match", h)
		}
	}
}

func TestUsername(t *testing.T) {
	for _, u := range []string{"debian", "node-red", "_x", "a1"} {
		if !validUsername(u) {
			t.Errorf("%q rejected", u)
		}
	}
	for _, u := range []string{"", "Root", "1abc", "a b", "a;b", "-x", strings.Repeat("a", 40)} {
		if validUsername(u) {
			t.Errorf("%q accepted", u)
		}
	}
}
