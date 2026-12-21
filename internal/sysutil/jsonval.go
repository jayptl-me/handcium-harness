package sysutil

import "encoding/json"

// StrictBool reports whether v is a bool with value true.
// Non-boolean values always return false.
func StrictBool(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

// AsFloat extracts a float64 from float64, int, int64, or json.Number values.
// Other types (including bool and string) and invalid json.Number values
// return (0, false).
func AsFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}
