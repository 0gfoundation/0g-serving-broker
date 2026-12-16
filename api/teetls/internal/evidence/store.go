// Package evidence owns the short-lived handoff between the two CVM processes.
package evidence

import (
	"errors"
	"sync"
	"time"
)

const Header = "X-0G-Proof-Request-Id"

type Expectation struct {
	VideoReadySeconds int `json:",omitempty"`
	BrokerRequestHash string
	SpeechHash        string
	ChatHash          string
	WireModel         string
	Vendor            string
	Model             string
	Operation         string
}

type Record struct {
	Expectation
	AssetHash        string
	PublicTaskID     string
	Host             string
	Fingerprint      string
	RequestHash      string
	ResponseHash     string
	ChatHashResponse string
	Status           int
}

type slot struct {
	expected Expectation
	claimed  bool
	result   *Record
	expires  time.Time
}

type Store struct {
	stats         Counters
	mu            sync.Mutex
	slots         map[string]*slot
	capacity      int
	deadline, ttl time.Duration
}

func (s *Store) RecordCleanupFailures(n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.CheckpointCleanupFailures += n
}

type Counters struct {
	CheckpointCleanupFailures                        uint64
	Active                                           int
	Reserved, Consumed, Expired, Rejected, Cancelled uint64
}

func (s *Store) Stats() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.stats
	stats.Active = len(s.slots)
	return stats
}

var (
	ErrFull     = errors.New("evidence capacity exhausted")
	ErrPending  = errors.New("evidence pending")
	ErrConflict = errors.New("invalid or expired attempt")
)

func New(capacity int, deadline, ttl time.Duration) *Store {
	return &Store{slots: make(map[string]*slot), capacity: capacity, deadline: deadline, ttl: ttl}
}

func (s *Store) Reserve(id string, expected Expectation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.slots[id]; exists {
		return ErrConflict
	}
	if len(s.slots) >= s.capacity {
		s.stats.Rejected++
		return ErrFull
	}
	s.stats.Reserved++
	s.slots[id] = &slot{expected: expected, expires: time.Now().Add(s.deadline)}
	return nil
}

// Claim consumes the only permitted outbound attempt. A duplicate invalidates
// the entire reservation so a second response cannot borrow the first proof.
func (s *Store) Claim(id, vendor string) (Expectation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.slots[id]
	if entry == nil || entry.claimed || entry.expected.Vendor != vendor || !time.Now().Before(entry.expires) {
		delete(s.slots, id)
		return Expectation{}, ErrConflict
	}
	entry.claimed = true
	return entry.expected, nil
}

func (s *Store) Complete(id string, record Record) error {
	return s.CompleteFor(id, record, s.ttl)
}
func (s *Store) CompleteFor(id string, record Record, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.slots[id]
	if entry == nil || !entry.claimed || entry.result != nil || entry.expected != record.Expectation || !time.Now().Before(entry.expires) {
		delete(s.slots, id)
		return ErrConflict
	}
	entry.result = &record
	entry.expires = time.Now().Add(ttl)
	return nil
}

func (s *Store) Take(id string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.slots[id]
	if entry != nil && entry.claimed && entry.result == nil && time.Now().Before(entry.expires) {
		return Record{}, ErrPending
	}
	delete(s.slots, id)
	if entry == nil || entry.result == nil || !time.Now().Before(entry.expires) {
		return Record{}, ErrConflict
	}
	s.stats.Consumed++
	return *entry.result, nil
}

func (s *Store) Cancel(id string) {
	s.mu.Lock()
	if _, ok := s.slots[id]; ok {
		s.stats.Cancelled++
	}
	delete(s.slots, id)
	s.mu.Unlock()
}

func (s *Store) Sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entry := range s.slots {
		if !now.Before(entry.expires) {
			s.stats.Expired++
			delete(s.slots, id)
		}
	}
}
