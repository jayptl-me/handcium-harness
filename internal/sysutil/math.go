package sysutil

import "math"

// Round1 rounds f to one decimal place using math.Round.
func Round1(f float64) float64 {
	return math.Round(f*10) / 10
}
