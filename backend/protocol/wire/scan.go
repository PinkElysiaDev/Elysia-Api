package wire

import (
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"
)

const (
	asciiControlBound = 0x20
	maxInt64Digits    = 20

	swarBroadcastLo  = 0x0101010101010101
	swarBroadcastHi  = 0x8080808080808080
	swarControlBound = swarBroadcastLo * asciiControlBound
	swarQuote        = swarBroadcastLo * '"'
	swarBackslash    = swarBroadcastLo * '\\'
	swarLessThan     = swarBroadcastLo * '<'
	swarGreaterThan  = swarBroadcastLo * '>'
	swarAmpersand    = swarBroadcastLo * '&'
)

// HasUnicodeEscape reports whether raw contains a JSON \uXXXX escape sequence
// that could encode a key name without matching plain-ASCII key probes.
func HasUnicodeEscape(raw string) bool {
	return strings.IndexByte(raw, '\\') >= 0 && strings.Contains(raw, `\u`)
}

// SkipSpace advances offset past RFC 8259 JSON whitespace.
func SkipSpace(raw string, offset int) int {
	for offset < len(raw) {
		switch raw[offset] {
		case ' ', '\t', '\r', '\n':
			offset++
		default:
			return offset
		}
	}
	return offset
}

// StringEnd returns the offset immediately after the closing quote of a JSON
// string starting at raw[start] == '"'.
func StringEnd(raw string, start int) int {
	for offset := start + 1; offset < len(raw); {
		next := strings.IndexByte(raw[offset:], '"')
		if next < 0 {
			return len(raw)
		}
		quote := offset + next
		back := quote - 1
		for back > start && raw[back] == '\\' {
			back--
		}
		if (quote-1-back)%2 == 0 {
			return quote + 1
		}
		offset = quote + 1
	}
	return len(raw)
}

// ValueEnd returns the offset immediately after a valid JSON value starting at
// raw[start].
func ValueEnd(raw string, start int) int {
	if start >= len(raw) {
		return len(raw)
	}
	if raw[start] == '"' {
		return StringEnd(raw, start)
	}
	if raw[start] != '{' && raw[start] != '[' {
		for offset := start + 1; offset < len(raw); offset++ {
			switch raw[offset] {
			case ' ', '\t', '\r', '\n', ',', ']', '}':
				return offset
			}
		}
		return len(raw)
	}
	depth := 0
	for offset := start; offset < len(raw); offset++ {
		switch raw[offset] {
		case '"':
			offset = StringEnd(raw, offset) - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return offset + 1
			}
		}
	}
	return len(raw)
}

// SpanStringUnchanged reports whether raw is valid ASCII containing no HTML
// escape targets (<, >, &) or non-ASCII UTF-8 bytes (including U+2028/U+2029),
// scanned 32 bytes at a time via SWAR.
func SpanStringUnchanged(raw string) bool {
	n := len(raw)
	i := 0
	if n >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			x0, y0, z0 := w0^swarLessThan, w0^swarGreaterThan, w0^swarAmpersand
			m0 := w0 | ((x0 - swarBroadcastLo) & ^x0) | ((y0 - swarBroadcastLo) & ^y0) | ((z0 - swarBroadcastLo) & ^z0)
			x1, y1, z1 := w1^swarLessThan, w1^swarGreaterThan, w1^swarAmpersand
			m1 := w1 | ((x1 - swarBroadcastLo) & ^x1) | ((y1 - swarBroadcastLo) & ^y1) | ((z1 - swarBroadcastLo) & ^z1)
			x2, y2, z2 := w2^swarLessThan, w2^swarGreaterThan, w2^swarAmpersand
			m2 := w2 | ((x2 - swarBroadcastLo) & ^x2) | ((y2 - swarBroadcastLo) & ^y2) | ((z2 - swarBroadcastLo) & ^z2)
			x3, y3, z3 := w3^swarLessThan, w3^swarGreaterThan, w3^swarAmpersand
			m3 := w3 | ((x3 - swarBroadcastLo) & ^x3) | ((y3 - swarBroadcastLo) & ^y3) | ((z3 - swarBroadcastLo) & ^z3)
			if (m0|m1|m2|m3)&swarBroadcastHi != 0 {
				return spanStringUnchangedSlow(raw[i:])
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			x, y, z := w^swarLessThan, w^swarGreaterThan, w^swarAmpersand
			if (w|((x-swarBroadcastLo)&^x)|((y-swarBroadcastLo)&^y)|((z-swarBroadcastLo)&^z))&swarBroadcastHi != 0 {
				return spanStringUnchangedSlow(raw[i:])
			}
		}
	}
	for ; i < n; i++ {
		c := raw[i]
		if c >= utf8.RuneSelf {
			return spanStringUnchangedSlow(raw[i:])
		}
		if c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

func spanStringUnchangedSlow(text string) bool {
	return strings.IndexByte(text, '<') < 0 && strings.IndexByte(text, '>') < 0 && strings.IndexByte(text, '&') < 0 &&
		!strings.Contains(text, "\u2028") && !strings.Contains(text, "\u2029") && utf8.ValidString(text)
}

// ScanJSONStringUnchanged finds the end of a validated JSON string starting at
// offset (raw[offset] == '"') and reports whether its raw bytes remain
// unchanged under Go JSON compaction (valid UTF-8 with no HTML-escaped
// <, >, & or U+2028/U+2029).
func ScanJSONStringUnchanged(raw string, offset int) (int, bool) {
	n := len(raw)
	i := offset + 1
	if n-i >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0, x0, y0, z0 := w0^swarQuote, w0^swarBackslash, w0^swarLessThan, w0^swarGreaterThan, w0^swarAmpersand
			m0 := w0 | ((q0 - swarBroadcastLo) & ^q0) | ((b0 - swarBroadcastLo) & ^b0) | ((x0 - swarBroadcastLo) & ^x0) | ((y0 - swarBroadcastLo) & ^y0) | ((z0 - swarBroadcastLo) & ^z0)
			q1, b1, x1, y1, z1 := w1^swarQuote, w1^swarBackslash, w1^swarLessThan, w1^swarGreaterThan, w1^swarAmpersand
			m1 := w1 | ((q1 - swarBroadcastLo) & ^q1) | ((b1 - swarBroadcastLo) & ^b1) | ((x1 - swarBroadcastLo) & ^x1) | ((y1 - swarBroadcastLo) & ^y1) | ((z1 - swarBroadcastLo) & ^z1)
			q2, b2, x2, y2, z2 := w2^swarQuote, w2^swarBackslash, w2^swarLessThan, w2^swarGreaterThan, w2^swarAmpersand
			m2 := w2 | ((q2 - swarBroadcastLo) & ^q2) | ((b2 - swarBroadcastLo) & ^b2) | ((x2 - swarBroadcastLo) & ^x2) | ((y2 - swarBroadcastLo) & ^y2) | ((z2 - swarBroadcastLo) & ^z2)
			q3, b3, x3, y3, z3 := w3^swarQuote, w3^swarBackslash, w3^swarLessThan, w3^swarGreaterThan, w3^swarAmpersand
			m3 := w3 | ((q3 - swarBroadcastLo) & ^q3) | ((b3 - swarBroadcastLo) & ^b3) | ((x3 - swarBroadcastLo) & ^x3) | ((y3 - swarBroadcastLo) & ^y3) | ((z3 - swarBroadcastLo) & ^z3)
			if (m0|m1|m2|m3)&swarBroadcastHi != 0 {
				break
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b, x, y, z := w^swarQuote, w^swarBackslash, w^swarLessThan, w^swarGreaterThan, w^swarAmpersand
			if (w|((q-swarBroadcastLo)&^q)|((b-swarBroadcastLo)&^b)|((x-swarBroadcastLo)&^x)|((y-swarBroadcastLo)&^y)|((z-swarBroadcastLo)&^z))&swarBroadcastHi != 0 {
				break
			}
		}
	}
	for ; i < n; i++ {
		c := raw[i]
		if c == '"' {
			return i + 1, true
		}
		if c == '\\' || c == '<' || c == '>' || c == '&' || c >= utf8.RuneSelf {
			end := StringEnd(raw, offset)
			return end, SpanStringUnchanged(raw[offset+1 : end-1])
		}
	}
	return n, true
}

// PlainJSONString reports whether value can be enclosed directly in double
// quotes without escaping (printable ASCII excluding ", \, <, >, &).
func PlainJSONString(value string) bool {
	n := len(value)
	i := 0
	if n >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(value))
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q := w ^ swarQuote
			b := w ^ swarBackslash
			l := w ^ swarLessThan
			g := w ^ swarGreaterThan
			a := w ^ swarAmpersand
			if (w|((w-swarControlBound)&^w)|((q-swarBroadcastLo)&^q)|((b-swarBroadcastLo)&^b)|((l-swarBroadcastLo)&^l)|((g-swarBroadcastLo)&^g)|((a-swarBroadcastLo)&^a))&swarBroadcastHi != 0 {
				return false
			}
		}
	}
	for ; i < n; i++ {
		c := value[i]
		if c < asciiControlBound || c >= utf8.RuneSelf || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

// FastContainsJSONKey reports whether raw contains `"<key>"` using SIMD
// IndexByte('"') jumps so multi-megabyte base64 strings are skipped in one pass.
func FastContainsJSONKey(raw, key string) bool {
	klen := len(key)
	if klen == 0 || len(raw) < klen+2 {
		return false
	}
	first := key[0]
	limit := len(raw) - klen - 1
	for pos := 0; pos < limit; {
		q := strings.IndexByte(raw[pos:], '"')
		if q < 0 {
			return false
		}
		idx := pos + q + 1
		if idx+klen < len(raw) && raw[idx] == first && raw[idx+klen] == '"' && raw[idx:idx+klen] == key {
			return true
		}
		pos = idx
	}
	return false
}

// isPlainASCIIJSONString reports whether inner contains only printable ASCII
// bytes excluding quotes and backslashes, using 32-byte SWAR scans.
func isPlainASCIIJSONString(inner string) bool {
	n := len(inner)
	i := 0
	if n >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(inner))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0 := w0^swarQuote, w0^swarBackslash
			m0 := w0 | ((w0 - swarControlBound) & ^w0) | ((q0 - swarBroadcastLo) & ^q0) | ((b0 - swarBroadcastLo) & ^b0)
			q1, b1 := w1^swarQuote, w1^swarBackslash
			m1 := w1 | ((w1 - swarControlBound) & ^w1) | ((q1 - swarBroadcastLo) & ^q1) | ((b1 - swarBroadcastLo) & ^b1)
			q2, b2 := w2^swarQuote, w2^swarBackslash
			m2 := w2 | ((w2 - swarControlBound) & ^w2) | ((q2 - swarBroadcastLo) & ^q2) | ((b2 - swarBroadcastLo) & ^b2)
			q3, b3 := w3^swarQuote, w3^swarBackslash
			m3 := w3 | ((w3 - swarControlBound) & ^w3) | ((q3 - swarBroadcastLo) & ^q3) | ((b3 - swarBroadcastLo) & ^b3)
			if (m0|m1|m2|m3)&swarBroadcastHi != 0 {
				return false
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b := w^swarQuote, w^swarBackslash
			if (w|((w-swarControlBound)&^w)|((q-swarBroadcastLo)&^q)|((b-swarBroadcastLo)&^b))&swarBroadcastHi != 0 {
				return false
			}
		}
	}
	for ; i < n; i++ {
		c := inner[i]
		if c < asciiControlBound || c >= utf8.RuneSelf || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func unwrapPlainUTF8String(inner string) (string, bool) {
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c < asciiControlBound || c == '"' || c == '\\' {
			return "", false
		}
	}
	if !utf8.ValidString(inner) {
		return "", false
	}
	return inner, true
}

// UnwrapPlainString validates that raw is an RFC 8259 JSON string with no
// escape sequences, no unescaped control characters or quotes, and valid UTF-8,
// returning its unquoted slice without allocation.
func UnwrapPlainString(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	if isPlainASCIIJSONString(inner) {
		return inner, true
	}
	return unwrapPlainUTF8String(inner)
}

// ParseInt64 parses a non-negative or signed JSON integer literal without allocation.
func ParseInt64(raw string) (int64, bool) {
	if len(raw) == 0 || len(raw) > maxInt64Digits {
		return 0, false
	}
	i := 0
	neg := false
	if raw[0] == '-' {
		neg = true
		i = 1
		if len(raw) == 1 {
			return 0, false
		}
	}
	if raw[i] == '0' && i+1 < len(raw) {
		return 0, false
	}
	for j := i; j < len(raw); j++ {
		if raw[j] < '0' || raw[j] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	if neg && v == 0 {
		return 0, false
	}
	return v, true
}

// ScanStringStrict scans a JSON string starting at raw[offset]=='"',
// verifying valid UTF-8 and valid RFC 8259 escape sequences with 32-byte SWAR.
// Returns (endOffset, isPlainHTMLSafeNoEscape, ok).
func ScanStringStrict(raw string, offset int) (int, bool, bool) {
	n := len(raw)
	if offset >= n || raw[offset] != '"' {
		return 0, false, false
	}
	i := offset + 1
	if n-i >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0, x0, y0, z0 := w0^swarQuote, w0^swarBackslash, w0^swarLessThan, w0^swarGreaterThan, w0^swarAmpersand
			m0 := w0 | ((w0 - swarControlBound) & ^w0) | ((q0 - swarBroadcastLo) & ^q0) | ((b0 - swarBroadcastLo) & ^b0) | ((x0 - swarBroadcastLo) & ^x0) | ((y0 - swarBroadcastLo) & ^y0) | ((z0 - swarBroadcastLo) & ^z0)
			q1, b1, x1, y1, z1 := w1^swarQuote, w1^swarBackslash, w1^swarLessThan, w1^swarGreaterThan, w1^swarAmpersand
			m1 := w1 | ((w1 - swarControlBound) & ^w1) | ((q1 - swarBroadcastLo) & ^q1) | ((b1 - swarBroadcastLo) & ^b1) | ((x1 - swarBroadcastLo) & ^x1) | ((y1 - swarBroadcastLo) & ^y1) | ((z1 - swarBroadcastLo) & ^z1)
			q2, b2, x2, y2, z2 := w2^swarQuote, w2^swarBackslash, w2^swarLessThan, w2^swarGreaterThan, w2^swarAmpersand
			m2 := w2 | ((w2 - swarControlBound) & ^w2) | ((q2 - swarBroadcastLo) & ^q2) | ((b2 - swarBroadcastLo) & ^b2) | ((x2 - swarBroadcastLo) & ^x2) | ((y2 - swarBroadcastLo) & ^y2) | ((z2 - swarBroadcastLo) & ^z2)
			q3, b3, x3, y3, z3 := w3^swarQuote, w3^swarBackslash, w3^swarLessThan, w3^swarGreaterThan, w3^swarAmpersand
			m3 := w3 | ((w3 - swarControlBound) & ^w3) | ((q3 - swarBroadcastLo) & ^q3) | ((b3 - swarBroadcastLo) & ^b3) | ((x3 - swarBroadcastLo) & ^x3) | ((y3 - swarBroadcastLo) & ^y3) | ((z3 - swarBroadcastLo) & ^z3)
			if (m0|m1|m2|m3)&swarBroadcastHi != 0 {
				break
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b, x, y, z := w^swarQuote, w^swarBackslash, w^swarLessThan, w^swarGreaterThan, w^swarAmpersand
			if (w|((w-swarControlBound)&^w)|((q-swarBroadcastLo)&^q)|((b-swarBroadcastLo)&^b)|((x-swarBroadcastLo)&^x)|((y-swarBroadcastLo)&^y)|((z-swarBroadcastLo)&^z))&swarBroadcastHi != 0 {
				break
			}
		}
	}
	for ; i < n; i++ {
		c := raw[i]
		if c == '"' {
			return i + 1, true, true
		}
		if c == '\\' || c == '<' || c == '>' || c == '&' || c < asciiControlBound || c >= utf8.RuneSelf {
			return scanStringSlow(raw, i)
		}
	}
	return 0, false, false
}

func scanStringSlow(raw string, i int) (int, bool, bool) {
	n := len(raw)
	for i < n {
		c := raw[i]
		if c == '"' {
			return i + 1, false, true
		}
		if c < asciiControlBound {
			return 0, false, false
		}
		if c == '\\' {
			i++
			if i >= n {
				return 0, false, false
			}
			switch raw[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+5 > n {
					return 0, false, false
				}
				for j := i + 1; j <= i+4; j++ {
					h := raw[j]
					if !((h >= '0' && h <= '9') || (h >= 'a' && h <= 'f') || (h >= 'A' && h <= 'F')) {
						return 0, false, false
					}
				}
				i += 5
			default:
				return 0, false, false
			}
			continue
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(raw[i:])
			if r == utf8.RuneError && size == 1 {
				return 0, false, false
			}
			i += size
			continue
		}
		i++
	}
	return 0, false, false
}

// ScanValueStrict validates any JSON value starting at raw[offset] in a single
// pass, counting nodes (including closing container delimiters) and container
// depth against maxDepth and maxNodes to match valueTokenMeter. depth is the
// enclosing container depth (0 at document root).
func ScanValueStrict(raw string, offset, depth, maxDepth, maxNodes int, nodes *int) (int, bool) {
	n := len(raw)
	if depth > maxDepth || offset >= n {
		return 0, false
	}
	switch raw[offset] {
	case '"':
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		end, _, ok := ScanStringStrict(raw, offset)
		return end, ok
	case '{':
		nextDepth := depth + 1
		if nextDepth > maxDepth {
			return 0, false
		}
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		i := SkipSpace(raw, offset+1)
		if i >= n {
			return 0, false
		}
		if raw[i] == '}' {
			*nodes++
			return i + 1, *nodes <= maxNodes
		}
		for {
			if i >= n || raw[i] != '"' {
				return 0, false
			}
			*nodes++
			if *nodes > maxNodes {
				return 0, false
			}
			end, _, ok := ScanStringStrict(raw, i)
			if !ok {
				return 0, false
			}
			i = SkipSpace(raw, end)
			if i >= n || raw[i] != ':' {
				return 0, false
			}
			i = SkipSpace(raw, i+1)
			end, ok = ScanValueStrict(raw, i, nextDepth, maxDepth, maxNodes, nodes)
			if !ok {
				return 0, false
			}
			i = SkipSpace(raw, end)
			if i >= n {
				return 0, false
			}
			if raw[i] == '}' {
				*nodes++
				return i + 1, *nodes <= maxNodes
			}
			if raw[i] != ',' {
				return 0, false
			}
			i = SkipSpace(raw, i+1)
		}
	case '[':
		nextDepth := depth + 1
		if nextDepth > maxDepth {
			return 0, false
		}
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		i := SkipSpace(raw, offset+1)
		if i >= n {
			return 0, false
		}
		if raw[i] == ']' {
			*nodes++
			return i + 1, *nodes <= maxNodes
		}
		for {
			end, ok := ScanValueStrict(raw, i, nextDepth, maxDepth, maxNodes, nodes)
			if !ok {
				return 0, false
			}
			i = SkipSpace(raw, end)
			if i >= n {
				return 0, false
			}
			if raw[i] == ']' {
				*nodes++
				return i + 1, *nodes <= maxNodes
			}
			if raw[i] != ',' {
				return 0, false
			}
			i = SkipSpace(raw, i+1)
		}
	case 't':
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		if offset+4 <= n && raw[offset:offset+4] == "true" {
			return offset + 4, true
		}
		return 0, false
	case 'f':
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		if offset+5 <= n && raw[offset:offset+5] == "false" {
			return offset + 5, true
		}
		return 0, false
	case 'n':
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		if offset+4 <= n && raw[offset:offset+4] == "null" {
			return offset + 4, true
		}
		return 0, false
	default:
		*nodes++
		if *nodes > maxNodes {
			return 0, false
		}
		i := offset
		if raw[i] == '-' {
			i++
			if i >= n {
				return 0, false
			}
		}
		if raw[i] == '0' {
			i++
		} else if raw[i] >= '1' && raw[i] <= '9' {
			i++
			for i < n && raw[i] >= '0' && raw[i] <= '9' {
				i++
			}
		} else {
			return 0, false
		}
		if i < n && raw[i] == '.' {
			i++
			if i >= n || raw[i] < '0' || raw[i] > '9' {
				return 0, false
			}
			for i < n && raw[i] >= '0' && raw[i] <= '9' {
				i++
			}
		}
		if i < n && (raw[i] == 'e' || raw[i] == 'E') {
			i++
			if i < n && (raw[i] == '+' || raw[i] == '-') {
				i++
			}
			if i >= n || raw[i] < '0' || raw[i] > '9' {
				return 0, false
			}
			for i < n && raw[i] >= '0' && raw[i] <= '9' {
				i++
			}
		}
		return i, true
	}
}

// ScanObjectFields iterates top-level fields of a JSON object starting at
// raw[start]=='{', requiring plain unescaped keys and calling cb(key, valStart, valEnd).
func ScanObjectFields(raw string, start int, cb func(key string, valStart, valEnd int) bool) (int, bool) {
	n := len(raw)
	i := SkipSpace(raw, start)
	if i >= n || raw[i] != '{' {
		return 0, false
	}
	i = SkipSpace(raw, i+1)
	if i >= n {
		return 0, false
	}
	if raw[i] == '}' {
		return i + 1, true
	}
	for {
		if i >= n || raw[i] != '"' {
			return 0, false
		}
		keyEnd, plain, ok := ScanStringStrict(raw, i)
		if !ok || !plain {
			return 0, false
		}
		key := raw[i+1 : keyEnd-1]
		i = SkipSpace(raw, keyEnd)
		if i >= n || raw[i] != ':' {
			return 0, false
		}
		valStart := SkipSpace(raw, i+1)
		if valStart >= n {
			return 0, false
		}
		valEnd := ValueEnd(raw, valStart)
		if valEnd <= valStart || valEnd > n {
			return 0, false
		}
		if !cb(key, valStart, valEnd) {
			return 0, false
		}
		i = SkipSpace(raw, valEnd)
		if i >= n {
			return 0, false
		}
		if raw[i] == '}' {
			return i + 1, true
		}
		if raw[i] != ',' {
			return 0, false
		}
		i = SkipSpace(raw, i+1)
	}
}

// ExtractRawField extracts the raw JSON span of a top-level object field.
func ExtractRawField(raw, targetKey string) (string, bool) {
	var found string
	var ok bool
	_, _ = ScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		if k == targetKey {
			found = raw[vs:ve]
			ok = true
			return false
		}
		return true
	})
	return found, ok
}

// ExtractIntField extracts a top-level integer field from a JSON object.
func ExtractIntField(raw, targetKey string) (int64, bool) {
	v, ok := ExtractRawField(raw, targetKey)
	if !ok {
		return 0, false
	}
	return ParseInt64(v)
}

// HasStringField reports whether a top-level string field equals want.
func HasStringField(raw, targetKey, want string) bool {
	v, ok := ExtractRawField(raw, targetKey)
	if !ok {
		return false
	}
	s, ok := UnwrapPlainString(v)
	return ok && s == want
}

// HasBoolField reports whether a top-level boolean field equals want.
func HasBoolField(raw, targetKey string, want bool) bool {
	v, ok := ExtractRawField(raw, targetKey)
	if !ok {
		return false
	}
	if want {
		return v == "true"
	}
	return v == "false"
}
