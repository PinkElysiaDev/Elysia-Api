// Package jsonutil provides strict RFC 8259 JSON validation without materializing values.
package jsonutil

import (
	"unicode/utf8"
	"unsafe"
)

const maxJSONNestingDepth = 10000

// Valid checks one complete JSON value, including string escapes and control
// characters. Uses a 32-byte SWAR string scanner for native throughput on large payloads.
func Valid(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	return ValidString(unsafe.String(unsafe.SliceData(data), len(data)))
}

// ValidString runs the same strict RFC 8259 scanner without copying.
func ValidString(data string) bool {
	n := len(data)
	i := skipSpace(data, 0)
	if i >= n {
		return false
	}
	end, ok := scanValue(data, i, 0)
	if !ok {
		return false
	}
	return skipSpace(data, end) == n
}

func skipSpace(s string, i int) int {
	n := len(s)
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		break
	}
	return i
}

func scanString(s string, offset int) (int, bool) {
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
		qt = lo * '"'
		bs = lo * '\\'
		sp = lo * 0x20
	)
	n := len(s)
	i := offset + 1
	if n-i >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(s))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0 := w0^qt, w0^bs
			m0 := w0 | ((w0 - sp) & ^w0) | ((q0 - lo) & ^q0) | ((b0 - lo) & ^b0)
			q1, b1 := w1^qt, w1^bs
			m1 := w1 | ((w1 - sp) & ^w1) | ((q1 - lo) & ^q1) | ((b1 - lo) & ^b1)
			q2, b2 := w2^qt, w2^bs
			m2 := w2 | ((w2 - sp) & ^w2) | ((q2 - lo) & ^q2) | ((b2 - lo) & ^b2)
			q3, b3 := w3^qt, w3^bs
			m3 := w3 | ((w3 - sp) & ^w3) | ((q3 - lo) & ^q3) | ((b3 - lo) & ^b3)
			if (m0|m1|m2|m3)&hi != 0 {
				break
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b := w^qt, w^bs
			if (w|((w-sp)&^w)|((q-lo)&^q)|((b-lo)&^b))&hi != 0 {
				break
			}
		}
	}
	for i < n {
		c := s[i]
		if c == '"' {
			return i + 1, true
		}
		if c < 0x20 {
			return 0, false
		}
		if c == '\\' {
			i++
			if i >= n {
				return 0, false
			}
			switch s[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+5 > n {
					return 0, false
				}
				for j := i + 1; j <= i+4; j++ {
					h := s[j]
					if !((h >= '0' && h <= '9') || (h >= 'a' && h <= 'f') || (h >= 'A' && h <= 'F')) {
						return 0, false
					}
				}
				i += 5
			default:
				return 0, false
			}
			continue
		}
		if c >= utf8.RuneSelf {
			// encoding/json.Valid accepts arbitrary non-ASCII bytes in strings
			// (matching json.Valid behavior where UTF-8 validation is separate).
			i++
			continue
		}
		i++
	}
	return 0, false
}

func scanValue(s string, i, depth int) (int, bool) {
	n := len(s)
	if i >= n {
		return 0, false
	}
	switch s[i] {
	case '"':
		return scanString(s, i)
	case '{':
		if depth >= maxJSONNestingDepth {
			return 0, false
		}
		i = skipSpace(s, i+1)
		if i >= n {
			return 0, false
		}
		if s[i] == '}' {
			return i + 1, true
		}
		for {
			if i >= n || s[i] != '"' {
				return 0, false
			}
			var ok bool
			i, ok = scanString(s, i)
			if !ok {
				return 0, false
			}
			i = skipSpace(s, i)
			if i >= n || s[i] != ':' {
				return 0, false
			}
			i = skipSpace(s, i+1)
			i, ok = scanValue(s, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipSpace(s, i)
			if i >= n {
				return 0, false
			}
			if s[i] == '}' {
				return i + 1, true
			}
			if s[i] != ',' {
				return 0, false
			}
			i = skipSpace(s, i+1)
		}
	case '[':
		if depth >= maxJSONNestingDepth {
			return 0, false
		}
		i = skipSpace(s, i+1)
		if i >= n {
			return 0, false
		}
		if s[i] == ']' {
			return i + 1, true
		}
		for {
			var ok bool
			i, ok = scanValue(s, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipSpace(s, i)
			if i >= n {
				return 0, false
			}
			if s[i] == ']' {
				return i + 1, true
			}
			if s[i] != ',' {
				return 0, false
			}
			i = skipSpace(s, i+1)
		}
	case 't':
		if i+4 <= n && s[i:i+4] == "true" {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if i+5 <= n && s[i:i+5] == "false" {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if i+4 <= n && s[i:i+4] == "null" {
			return i + 4, true
		}
		return 0, false
	default:
		// Number
		if s[i] == '-' {
			i++
			if i >= n {
				return 0, false
			}
		}
		if s[i] == '0' {
			i++
		} else if s[i] >= '1' && s[i] <= '9' {
			i++
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		} else {
			return 0, false
		}
		if i < n && s[i] == '.' {
			i++
			if i >= n || s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		if i < n && (s[i] == 'e' || s[i] == 'E') {
			i++
			if i < n && (s[i] == '+' || s[i] == '-') {
				i++
			}
			if i >= n || s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		return i, true
	}
}
