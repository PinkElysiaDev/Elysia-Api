package wire

import (
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"
)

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
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
		lt = lo * '<'
		gt = lo * '>'
		am = lo * '&'
	)
	n := len(raw)
	i := 0
	if n >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			x0, y0, z0 := w0^lt, w0^gt, w0^am
			m0 := w0 | ((x0 - lo) & ^x0) | ((y0 - lo) & ^y0) | ((z0 - lo) & ^z0)
			x1, y1, z1 := w1^lt, w1^gt, w1^am
			m1 := w1 | ((x1 - lo) & ^x1) | ((y1 - lo) & ^y1) | ((z1 - lo) & ^z1)
			x2, y2, z2 := w2^lt, w2^gt, w2^am
			m2 := w2 | ((x2 - lo) & ^x2) | ((y2 - lo) & ^y2) | ((z2 - lo) & ^z2)
			x3, y3, z3 := w3^lt, w3^gt, w3^am
			m3 := w3 | ((x3 - lo) & ^x3) | ((y3 - lo) & ^y3) | ((z3 - lo) & ^z3)
			if (m0|m1|m2|m3)&hi != 0 {
				return spanStringUnchangedSlow(raw[i:])
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			x, y, z := w^lt, w^gt, w^am
			if (w|((x-lo)&^x)|((y-lo)&^y)|((z-lo)&^z))&hi != 0 {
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
// offset (raw[offset] == '"') and reports whether its body is already valid
// ASCII without HTML-escaped characters (<, >, &) or backslash escapes.
func ScanJSONStringUnchanged(raw string, offset int) (int, bool) {
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
		qt = lo * '"'
		bs = lo * '\\'
		lt = lo * '<'
		gt = lo * '>'
		am = lo * '&'
	)
	n := len(raw)
	i := offset + 1
	if n-i >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0, x0, y0, z0 := w0^qt, w0^bs, w0^lt, w0^gt, w0^am
			m0 := w0 | ((q0 - lo) & ^q0) | ((b0 - lo) & ^b0) | ((x0 - lo) & ^x0) | ((y0 - lo) & ^y0) | ((z0 - lo) & ^z0)
			q1, b1, x1, y1, z1 := w1^qt, w1^bs, w1^lt, w1^gt, w1^am
			m1 := w1 | ((q1 - lo) & ^q1) | ((b1 - lo) & ^b1) | ((x1 - lo) & ^x1) | ((y1 - lo) & ^y1) | ((z1 - lo) & ^z1)
			q2, b2, x2, y2, z2 := w2^qt, w2^bs, w2^lt, w2^gt, w2^am
			m2 := w2 | ((q2 - lo) & ^q2) | ((b2 - lo) & ^b2) | ((x2 - lo) & ^x2) | ((y2 - lo) & ^y2) | ((z2 - lo) & ^z2)
			q3, b3, x3, y3, z3 := w3^qt, w3^bs, w3^lt, w3^gt, w3^am
			m3 := w3 | ((q3 - lo) & ^q3) | ((b3 - lo) & ^b3) | ((x3 - lo) & ^x3) | ((y3 - lo) & ^y3) | ((z3 - lo) & ^z3)
			if (m0|m1|m2|m3)&hi != 0 {
				break
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b, x, y, z := w^qt, w^bs, w^lt, w^gt, w^am
			if (w|((q-lo)&^q)|((b-lo)&^b)|((x-lo)&^x)|((y-lo)&^y)|((z-lo)&^z))&hi != 0 {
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
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
		sp = lo * 0x20
		qt = lo * '"'
		bs = lo * '\\'
		lt = lo * '<'
		gt = lo * '>'
		am = lo * '&'
	)
	n := len(value)
	i := 0
	if n >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(value))
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q := w ^ qt
			b := w ^ bs
			l := w ^ lt
			g := w ^ gt
			a := w ^ am
			if (w|((w-sp)&^w)|((q-lo)&^q)|((b-lo)&^b)|((l-lo)&^l)|((g-lo)&^g)|((a-lo)&^a))&hi != 0 {
				return false
			}
		}
	}
	for ; i < n; i++ {
		c := value[i]
		if c < 0x20 || c >= utf8.RuneSelf || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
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

// UnwrapPlainString validates that raw is a JSON string with no escape
// sequences and valid UTF-8, returning its unquoted slice without allocation.
func UnwrapPlainString(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	if strings.IndexByte(inner, '\\') >= 0 {
		return "", false
	}
	if !SpanStringUnchanged(inner) {
		if !utf8.ValidString(inner) {
			return "", false
		}
		for i := 0; i < len(inner); i++ {
			if inner[i] < 0x20 || inner[i] == '"' {
				return "", false
			}
		}
	}
	return inner, true
}

// ParseInt64 parses a non-negative or signed JSON integer literal without allocation.
func ParseInt64(raw string) (int64, bool) {
	if len(raw) == 0 || len(raw) > 20 {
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
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
		qt = lo * '"'
		bs = lo * '\\'
		sp = lo * 0x20
		lt = lo * '<'
		gt = lo * '>'
		am = lo * '&'
	)
	i := offset + 1
	if n-i >= 8 {
		ptr := unsafe.Pointer(unsafe.StringData(raw))
		for ; i+32 <= n; i += 32 {
			w0 := *(*uint64)(unsafe.Add(ptr, i))
			w1 := *(*uint64)(unsafe.Add(ptr, i+8))
			w2 := *(*uint64)(unsafe.Add(ptr, i+16))
			w3 := *(*uint64)(unsafe.Add(ptr, i+24))
			q0, b0, x0, y0, z0 := w0^qt, w0^bs, w0^lt, w0^gt, w0^am
			m0 := w0 | ((w0 - sp) & ^w0) | ((q0 - lo) & ^q0) | ((b0 - lo) & ^b0) | ((x0 - lo) & ^x0) | ((y0 - lo) & ^y0) | ((z0 - lo) & ^z0)
			q1, b1, x1, y1, z1 := w1^qt, w1^bs, w1^lt, w1^gt, w1^am
			m1 := w1 | ((w1 - sp) & ^w1) | ((q1 - lo) & ^q1) | ((b1 - lo) & ^b1) | ((x1 - lo) & ^x1) | ((y1 - lo) & ^y1) | ((z1 - lo) & ^z1)
			q2, b2, x2, y2, z2 := w2^qt, w2^bs, w2^lt, w2^gt, w2^am
			m2 := w2 | ((w2 - sp) & ^w2) | ((q2 - lo) & ^q2) | ((b2 - lo) & ^b2) | ((x2 - lo) & ^x2) | ((y2 - lo) & ^y2) | ((z2 - lo) & ^z2)
			q3, b3, x3, y3, z3 := w3^qt, w3^bs, w3^lt, w3^gt, w3^am
			m3 := w3 | ((w3 - sp) & ^w3) | ((q3 - lo) & ^q3) | ((b3 - lo) & ^b3) | ((x3 - lo) & ^x3) | ((y3 - lo) & ^y3) | ((z3 - lo) & ^z3)
			if (m0|m1|m2|m3)&hi != 0 {
				break
			}
		}
		for ; i+8 <= n; i += 8 {
			w := *(*uint64)(unsafe.Add(ptr, i))
			q, b, x, y, z := w^qt, w^bs, w^lt, w^gt, w^am
			if (w|((w-sp)&^w)|((q-lo)&^q)|((b-lo)&^b)|((x-lo)&^x)|((y-lo)&^y)|((z-lo)&^z))&hi != 0 {
				break
			}
		}
	}
	for ; i < n; i++ {
		c := raw[i]
		if c == '"' {
			return i + 1, true, true
		}
		if c == '\\' || c == '<' || c == '>' || c == '&' || c < 0x20 || c >= utf8.RuneSelf {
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
		if c < 0x20 {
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
// pass, counting nodes and depth against maxDepth and maxNodes.
func ScanValueStrict(raw string, offset, depth, maxDepth, maxNodes int, nodes *int) (int, bool) {
	if depth > maxDepth {
		return 0, false
	}
	n := len(raw)
	if offset >= n {
		return 0, false
	}
	*nodes++
	if *nodes > maxNodes {
		return 0, false
	}
	switch raw[offset] {
	case '"':
		end, _, ok := ScanStringStrict(raw, offset)
		return end, ok
	case '{':
		if depth+1 > maxDepth {
			return 0, false
		}
		i := SkipSpace(raw, offset+1)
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
			end, ok = ScanValueStrict(raw, i, depth+1, maxDepth, maxNodes, nodes)
			if !ok {
				return 0, false
			}
			i = SkipSpace(raw, end)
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
	case '[':
		if depth+1 > maxDepth {
			return 0, false
		}
		i := SkipSpace(raw, offset+1)
		if i >= n {
			return 0, false
		}
		if raw[i] == ']' {
			return i + 1, true
		}
		for {
			end, ok := ScanValueStrict(raw, i, depth+1, maxDepth, maxNodes, nodes)
			if !ok {
				return 0, false
			}
			i = SkipSpace(raw, end)
			if i >= n {
				return 0, false
			}
			if raw[i] == ']' {
				return i + 1, true
			}
			if raw[i] != ',' {
				return 0, false
			}
			i = SkipSpace(raw, i+1)
		}
	case 't':
		if offset+4 <= n && raw[offset:offset+4] == "true" {
			return offset + 4, true
		}
		return 0, false
	case 'f':
		if offset+5 <= n && raw[offset:offset+5] == "false" {
			return offset + 5, true
		}
		return 0, false
	case 'n':
		if offset+4 <= n && raw[offset:offset+4] == "null" {
			return offset + 4, true
		}
		return 0, false
	default:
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
