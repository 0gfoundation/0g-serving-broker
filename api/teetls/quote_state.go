package teetls

import (
	"log"
	"sync"
)

type quoteState string

const (
	quoteMatched    quoteState = "matched"
	quoteFallback   quoteState = "configured_fallback"
	quotePending    quoteState = "pending_match"
	quotePrevious   quoteState = "previous_match"
	quoteUnverified quoteState = "skipped_unverified"
	quoteBilling    quoteState = "skipped_billing_mode"
	quoteMissing    quoteState = "skipped_missing"
	quoteInvisible  quoteState = "skipped_invisible"
	quoteDuplicate  quoteState = "skipped_duplicate"
)

type quoteLog struct {
	mu   sync.Mutex
	last map[string]quoteState
}

// Log transitions, including recovery, without relaying arbitrary New API
// response fields. The map contains only aliases in the active catalog.
func (q *quoteLog) update(states map[string]quoteState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for alias, state := range states {
		prev, ok := q.last[alias]
		if prev != state && (ok || state != quoteMatched) {
			log.Printf("TeeTLS quote model=%q previous=%q state=%q", alias, prev, state)
		}
	}
	q.last = states
}

func (l *Line) liveCatalog() *lineSnapshot {
	if l.operator != nil {
		return l.operator.live.Load()
	}
	return nil
}

// Commit evidence only after a complete, valid response from the same
// catalog generation. A GET never waits for a slow management request.
func (l *Line) observeQuotes(start *lineSnapshot, states map[string]quoteState) {
	if start != l.liveCatalog() {
		return
	}
	l.quotes.update(states)
	if start == nil {
		return
	}
	var recovered []string
	for alias, state := range states {
		pending := start.pending[alias]
		if state == quotePending {
			pending.observed.Store(&pending.RuntimePrice)
		}
		if state == quoteMatched && start.unverified[alias] && pending == nil {
			recovered = append(recovered, alias)
		}
	}
	a := l.operator
	if len(recovered) == 0 || !a.edits.TryLock() {
		return
	}
	defer a.edits.Unlock()
	if start != a.live.Load() {
		return
	}
	for _, alias := range recovered {
		delete(a.unverifiedBaseline, alias)
		log.Printf("TeeTLS baseline price verified model=%q", alias)
	}
	l.publishCatalog(start.shell, start.catalog)
}
