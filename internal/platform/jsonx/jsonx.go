// Package jsonx provides small helpers to "loosely take values from decoded JSON".
//
// Why its own package: these lived in internal/gateway (protocol conversion), so
// internal/respstate (history staging) depended on the whole protocol layer just to take one field —
// a state store reverse-depending on the protocol layer. As a leaf package the direction becomes:
//
//	deepai / gateway / respstate / server -> jsonx (stdlib only)
//
// The policy is always "zero when missing": upstream field types are unstable (sometimes number, sometimes
// string, sometimes null), and one wrong shape must not fail a whole request.
//
// Note the semantics are **deliberately conservative**: numeric strings are not parsed (see IntOf), lengths count
// runes (see LenOfString). Both are behavior contracts locked by tests (
// TestNumericCoercion / TestAnthropicTextLen in internal/gateway/gateway_test.go).
package jsonx

import "encoding/json"

// StrOf takes a string; non-strings return empty.
func StrOf(v any) string {
	s, _ := v.(string)
	return s
}

// BoolOf takes a bool; non-bools return false.
func BoolOf(v any) bool {
	b, _ := v.(bool)
	return b
}

// IntOf takes an int, accepting only the three numeric forms JSON decodes to.
//
// String forms ("12") are **not parsed**: an upstream field like `"max_tokens": "12"`
// has not appeared yet, but treating strings as numbers turns "wrong field type" from an error into silent success.
func IntOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// FloatOf takes a float, accepting only the three numeric forms JSON decodes to.
func FloatOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}

// LenOfString returns string length (by rune); non-strings return 0.
//
// Runes are required: these lengths feed output token estimation and logs; counting non-ASCII by bytes
// triples them and distorts cost and length stats.
func LenOfString(v any) int {
	s, _ := v.(string)
	return len([]rune(s))
}

// FirstString returns the first non-empty string.
//
// For upstream shapes where one meaning may have several field names (e.g. a tool call id may be
// call_id or id).
func FirstString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}
