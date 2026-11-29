package wire

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// SpliceStringField replaces origRaw[span[0]:span[1]] with newQuoted in one
// single allocation-minimal copy.
func SpliceStringField(origRaw string, span [2]int, newQuoted string) string {
	if origRaw[span[0]:span[1]] == newQuoted {
		return origRaw
	}
	buf := make([]byte, 0, len(origRaw)-(span[1]-span[0])+len(newQuoted))
	buf = append(buf, origRaw[:span[0]]...)
	buf = append(buf, newQuoted...)
	buf = append(buf, origRaw[span[1]:]...)
	return unsafe.String(unsafe.SliceData(buf), len(buf))
}

// UTF16Length returns the UTF-16 code-unit length of s, fast-pathing pure ASCII
// in O(len(s)/8) via SWAR.
func UTF16Length(s string) int64 {
	if isPureASCII(s) {
		return int64(len(s))
	}
	var count int64
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			count++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r1, r2 := utf16.EncodeRune(r); r1 != '\uFFFD' || r2 != '\uFFFD' {
			count += 2
		} else {
			count++
		}
		i += size
	}
	return count
}

func isPureASCII(s string) bool {
	n := len(s)
	i := 0
	if n >= 8 {
		const hi = 0x8080808080808080
		ptr := unsafe.Pointer(unsafe.StringData(s))
		for ; i+8 <= n; i += 8 {
			if *(*uint64)(unsafe.Add(ptr, i))&hi != 0 {
				return false
			}
		}
	}
	for ; i < n; i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// AppendPlainJSONString appends a quoted JSON string to buf if s is plain
// HTML-safe ASCII with no control chars, quotes, or backslashes. Returns
// (buf, true) on fast-path hit, or (buf, false) when full JSON escaping is needed.
func AppendPlainJSONString(buf []byte, s string) ([]byte, bool) {
	if !SpanStringUnchanged(s) || strings.IndexByte(s, '"') >= 0 || strings.IndexByte(s, '\\') >= 0 {
		return buf, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 {
			return buf, false
		}
	}
	buf = append(buf, '"')
	buf = append(buf, s...)
	buf = append(buf, '"')
	return buf, true
}
