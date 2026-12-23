package evidence

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifecycle(t *testing.T) {
	e := Expectation{Vendor: "a", Model: "m", Operation: "/videos"}
	r := Record{Expectation: e, Status: 200}
	for _, op := range []string{"duplicate", "wrong_vendor", "wrong_model", "expired", "cancel", "double_complete", "ready_timeout", "pending"} {
		t.Run(op, func(t *testing.T) {
			s := New(1, time.Minute, time.Minute)
			if s.Reserve("x", e) != nil || s.Reserve("x", e) != ErrConflict || s.Reserve("y", e) != ErrFull {
				t.Fatal("reserve")
			}
			if op == "wrong_vendor" {
				if _, err := s.Claim("x", "b"); err != ErrConflict {
					t.Fatal(err)
				}
			} else {
				if got, err := s.Claim("x", "a"); err != nil || got != e {
					t.Fatal(got, err)
				}
				switch op {
				case "duplicate":
					if _, err := s.Claim("x", "a"); err != ErrConflict {
						t.Fatal(err)
					}
				case "wrong_model":
					other := r
					other.Model = "m2"
					if s.Complete("x", other) != ErrConflict {
						t.Fatal("model changed")
					}
				case "expired":
					s.Sweep(time.Now().Add(time.Hour))
				case "cancel":
					s.Cancel("x")
				default:
					if _, err := s.Take("x"); err != ErrPending {
						t.Fatal(err)
					}
					if s.Complete("x", r) != nil {
						t.Fatal("complete")
					}
					switch op {
					case "double_complete":
						if s.Complete("x", r) != ErrConflict {
							t.Fatal("twice")
						}
					case "ready_timeout":
						s.Sweep(time.Now().Add(time.Hour))
					case "pending":
						if got, err := s.Take("x"); err != nil || got != r {
							t.Fatal(got, err)
						}
					}
				}
			}
			if _, err := s.Take("x"); err != ErrConflict || s.Stats().Active != 0 || s.Reserve("y", e) != nil {
				t.Fatal(s.Stats(), err)
			}
		})
	}
}
func TestAtomicTake(t *testing.T) {
	s := New(4096, time.Minute, time.Minute)
	e := Expectation{Vendor: "a"}
	if s.Reserve("id", e) != nil {
		t.Fatal("reserve")
	}
	if _, err := s.Claim("id", "a"); err != nil {
		t.Fatal(err)
	}
	if s.Complete("id", Record{Expectation: e}) != nil {
		t.Fatal("complete")
	}
	var win atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if _, err := s.Take("id"); err == nil {
				win.Add(1)
			}
		})
	}
	wg.Wait()
	if win.Load() != 1 || s.Stats().Consumed != 1 {
		t.Fatal(win.Load(), s.Stats())
	}
	for i := range 4096 {
		if err := s.Reserve(string(rune(i)), e); err != nil {
			t.Fatal(err)
		}
	}
	if s.Reserve("overflow", e) != ErrFull {
		t.Fatal("capacity")
	}
	s.Sweep(time.Now().Add(25 * time.Hour))
	if s.Stats().Expired != 4096 {
		t.Fatal(s.Stats())
	}
}
