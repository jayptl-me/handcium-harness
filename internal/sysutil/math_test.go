package sysutil

import "testing"

func TestRound1(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{"zero", 0, 0},
		{"positive round down", 1.24, 1.2},
		{"positive round up", 1.26, 1.3},
		{"positive midpoint", 1.25, 1.3},
		{"positive midpoint odd", 1.35, 1.4},
		{"negative round toward zero", -1.24, -1.2},
		{"negative round away from zero", -1.26, -1.3},
		{"negative midpoint", -1.25, -1.3},
		{"small negative near zero", -0.04, 0},
		{"small negative midpoint", -0.05, -0.1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Round1(tc.in); got != tc.want {
				t.Fatalf("Round1(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
