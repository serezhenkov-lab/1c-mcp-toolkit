package main

import (
	"testing"
	"time"
)

func TestBuildNumber(t *testing.T) {
	for input, want := range map[string]string{
		"2000-01-01T00:00:00+04:00": "00.J01.A00",
		"2024-02-29T08:09:59+04:00": "24.F29.J09",
		"2026-06-30T13:59:59+04:00": "26.U30.P59",
		"2026-07-01T14:00:00+04:00": "26.L01.Q00",
		"2026-12-11T23:59:00+04:00": "26.D11.Z59",
		"2099-12-31T23:59:59-05:00": "99.D31.Z59",
	} {
		stamp, err := time.Parse(time.RFC3339, input)
		if err != nil {
			t.Fatal(err)
		}
		if got := buildNumber(stamp); got != want {
			t.Errorf("%s: got %s, want %s", input, got, want)
		}
	}
}
