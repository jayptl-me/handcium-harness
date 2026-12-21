package sysutil

import (
	"encoding/json"
	"testing"
)

func TestStrictBool(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want bool
	}{
		{"true", true, true},
		{"false", false, false},
		{"nil", nil, false},
		{"non-empty string", "true", false},
		{"empty string", "", false},
		{"int 1", 1, false},
		{"float64 1", 1.0, false},
		{"json.Number 1", json.Number("1"), false},
		{"non-empty slice", []any{true}, false},
		{"non-empty map", map[string]any{"ok": true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StrictBool(tc.in); got != tc.want {
				t.Fatalf("StrictBool(%#v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestAsFloat(t *testing.T) {
	valid := []struct {
		name string
		in   any
		want float64
	}{
		{"float64 positive", 3.5, 3.5},
		{"float64 zero", 0.0, 0},
		{"float64 negative", -12.25, -12.25},
		{"int", 42, 42},
		{"int negative", -7, -7},
		{"int64", int64(9007199254740992), 9007199254740992},
		{"json.Number int", json.Number("123"), 123},
		{"json.Number float", json.Number("-4.75"), -4.75},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := AsFloat(tc.in)
			if !ok || got != tc.want {
				t.Fatalf("AsFloat(%#v) = (%v, %v), want (%v, true)", tc.in, got, ok, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		in   any
	}{
		{"nil", nil},
		{"bool true", true},
		{"bool false", false},
		{"string number", "42"},
		{"float32", float32(1.5)},
		{"int32", int32(5)},
		{"uint64", uint64(5)},
		{"json.Number invalid", json.Number("not-a-number")},
		{"json.Number empty", json.Number("")},
		{"json.Number overflow", json.Number("1e9999")},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := AsFloat(tc.in)
			if ok || got != 0 {
				t.Fatalf("AsFloat(%#v) = (%v, %v), want (0, false)", tc.in, got, ok)
			}
		})
	}
}
