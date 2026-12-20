package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

// Network and firewall changes can cut the user off. Each one is therefore
// undone automatically unless it is confirmed within confirmTimeout - from the
// same page if it is still reachable, or after logging in at the new address.
//
// The previous state is also written to a journal file, so a restart of this
// program or of the device during that time restores it as well.

const confirmTimeout = 120 * time.Second

type pendingChange struct {
	deadline time.Time
	timer    *time.Timer
	journal  string
}

func (p *pendingChange) secondsLeft() int {
	if p == nil {
		return 0
	}
	return max(0, int(time.Until(p.deadline).Seconds()))
}

// writeJournal saves the state to go back to; call it before changing anything.
func writeJournal(path string, previous any) error {
	b, err := json.Marshal(previous)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

// readJournal loads a journal left behind by an unconfirmed change.
func readJournal(path string, previous any) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if err := json.Unmarshal(b, previous); err != nil {
		log.Printf("%s: %v", path, err)
		_ = os.Remove(path)
		return false
	}
	return true
}

// armRollback records a pending change in *slot; undo runs (with mu held)
// unless confirmPending is called first.
func armRollback(mu *sync.Mutex, slot **pendingChange, what, journal string, undo func()) {
	pc := &pendingChange{deadline: time.Now().Add(confirmTimeout), journal: journal}
	pc.timer = time.AfterFunc(confirmTimeout, func() {
		mu.Lock()
		defer mu.Unlock()
		if *slot == pc {
			log.Printf("%s change not confirmed within %s: rolling back", what, confirmTimeout)
			undo()
			_ = os.Remove(journal)
			*slot = nil
		}
	})
	*slot = pc
}

// confirmPending keeps a pending change; it reports whether there was one.
func confirmPending(mu *sync.Mutex, slot **pendingChange) bool {
	mu.Lock()
	defer mu.Unlock()
	if *slot == nil {
		return false
	}
	(*slot).timer.Stop()
	_ = os.Remove((*slot).journal)
	*slot = nil
	return true
}

func (s *server) pendingSeconds() int {
	s.net.mu.Lock()
	n := s.net.pending.secondsLeft()
	s.net.mu.Unlock()
	s.fw.mu.Lock()
	f := s.fw.pending.secondsLeft()
	s.fw.mu.Unlock()
	return max(n, f)
}

func (s *server) handlePendingGet(w http.ResponseWriter, _ *http.Request, _ *session) {
	writeJSON(w, http.StatusOK, map[string]any{"secondsLeft": s.pendingSeconds()})
}

// handleConfirm keeps every pending network and firewall change.
func (s *server) handleConfirm(w http.ResponseWriter, _ *http.Request, _ *session) {
	n := confirmPending(&s.net.mu, &s.net.pending)
	f := confirmPending(&s.fw.mu, &s.fw.pending)
	writeJSON(w, http.StatusOK, map[string]any{"confirmed": n || f})
}
