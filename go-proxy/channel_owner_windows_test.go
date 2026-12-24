package main

import (
	"fmt"
	"testing"
)

func TestOwnerTransitions(t *testing.T) {
	for _, from := range []routeTransport{routeHTTP, routeFile, routeDVC} {
		for _, to := range []routeTransport{routeHTTP, routeFile, routeDVC} {
			if from == to {
				continue
			}
			t.Run(fmt.Sprintf("%d-to-%d", from, to), func(t *testing.T) {
				var o channelOwners
				b := channelBinding{name: "Alpha", database: "db", dynamic: true}
				old, reason := o.reserve(b, from, "user", "first")
				if reason != "" || old.current() || !old.commit() {
					t.Fatal("initial", reason)
				}
				check := func(binding channelBinding, attempt, want string) {
					t.Helper()
					if _, got := o.reserve(binding, to, "user", attempt); got != want {
						t.Fatalf("got %q want %q", got, want)
					}
				}
				check(b, "second", "channel_busy")
				old.leave()
				check(b, "second", "channel_busy")
				old.owner.reconciled(old.generation)
				failed, reason := o.reserve(b, to, "user", "failed")
				if reason != "" {
					t.Fatal(reason)
				}
				failed.rollback()
				if failed.commit() {
					t.Fatal("late commit")
				}
				check(b, "first", "stale_attempt")
				check(channelBinding{name: "alpha", database: "db"}, "second", "channel_conflict")
				check(channelBinding{name: "Alpha", database: "other"}, "second", "channel_conflict")
				next, reason := o.reserve(b, to, "user", "second")
				if reason != "" || !next.commit() || next.generation <= old.generation {
					t.Fatal("switch", reason)
				}
				old.leave()
				failed.rollback()
				if old.current() || !next.current() {
					t.Fatal("stale owner")
				}
				next.leave()
				old.owner.reconciled(old.generation)
				check(b, "third", "channel_busy")
			})
		}
	}
}

func TestOwnerConcurrentReservations(t *testing.T) {
	var o channelOwners
	b := channelBinding{name: "A", database: "db"}
	start := make(chan struct{})
	results := make(chan *formLease, 3)
	for via := routeHTTP; via <= routeDVC; via++ {
		go func() {
			<-start
			f, _ := o.reserve(b, via, "user", fmt.Sprint(via))
			results <- f
		}()
	}
	close(start)
	var winner *formLease
	for range 3 {
		if f := <-results; f != nil {
			if winner != nil {
				t.Fatal("two winners")
			}
			winner = f
		}
	}
	if winner == nil {
		t.Fatal("no winner")
	}
	other, reason := o.reserve(channelBinding{name: "B", database: "db"}, routeDVC, "user", "1")
	if reason != "" || !other.commit() {
		t.Fatal("neighbor blocked", reason)
	}
	winner.rollback()
	b.database = "new"
	a, reason := o.reserve(b, routeFile, "a", "4")
	if reason != "" || !a.commit() {
		t.Fatal("failed first binding retained", reason)
	}
	duplicate, reason := o.reserve(b, routeFile, "a", "4")
	if reason != "" || duplicate != a {
		t.Fatal("duplicate", reason)
	}
	second, reason := o.reserve(b, routeFile, "b", "5")
	if reason != "" || !second.commit() {
		t.Fatal("second form", reason)
	}
	a.leave()
	if !second.current() || !other.current() {
		t.Fatal("other form lost")
	}
	pending, reason := o.reserve(b, routeFile, "c", "6")
	if reason != "" {
		t.Fatal(reason)
	}
	second.leave()
	if pending.commit() {
		t.Fatal("stale pending form")
	}
}
