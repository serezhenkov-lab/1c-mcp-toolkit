package rdplaunch

import (
	"testing"
	"time"
)

func TestDigitMarker(t *testing.T) {
	for _, c := range []struct {
		text string
		want int
	}{
		{"Toolkit114-test-0 (1С:Предприятие)", 0},
		{"Toolkit114-test-3", 3},
		{"Toolkit114-other-3", -1},
		{"Toolkit114-test-1", -1},
		{"Toolkit114-test-30", -1},
		{"Toolkit114-test-0 - Login", -1},
		{"Before Toolkit114-test-3", -1},
	} {
		if digitStage(c.text, "test") != c.want {
			t.Fatal(c.want)
		}
	}
}

func TestDigitBatch(t *testing.T) {
	dst := digitTarget{10, 15, 1}
	for _, tc := range []struct {
		name             string
		stage, stop, ack int
		change           bool
		count            int
		want             string
	}{
		{"complete", 0, -1, 3, false, 3, ""},
		{"stale", 3, -1, 3, false, 0, "context_changed"},
		{"wrong", -1, -1, 3, false, 0, "context_changed"},
		{"partial", 0, 1, 3, false, 1, "outcome_unknown"},
		{"wrong ack", 0, -1, -1, false, 3, "outcome_unknown"},
		{"lost focus", 0, -1, 3, true, 3, "outcome_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent, reads := 0, 0
			why := runDigits(func() (digitTarget, int) {
				reads++
				if reads == 1 {
					return dst, tc.stage
				}
				if sent != 3 {
					t.Fatal("read before end of batch")
				}
				if tc.change {
					return digitTarget{}, tc.ack
				}
				return dst, tc.ack
			}, func(w digitTarget, i int) bool {
				if i != sent || w != dst {
					t.Fatal("wrong destination or duplicate")
				}
				if i == tc.stop {
					return false
				}
				sent++
				return true
			}, func() {}, time.Now().Add(time.Second))
			if why != tc.want || sent != tc.count {
				t.Fatal(why, sent)
			}
		})
	}
}
