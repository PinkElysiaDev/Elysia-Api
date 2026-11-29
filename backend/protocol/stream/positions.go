package stream

import "unicode/utf8"

// PositionSpan records an unchanged coordinate span between local/source and
// output stream positions without retaining forwarded text.
type PositionSpan struct {
	Local  int64
	Output int64
	Length int64
}

// UnchangedTextEdges compares only this increment. Unicode boundaries prevent
// a shared UTF-8 byte prefix from claiming part of a changed character.
func UnchangedTextEdges(before, after string) (prefix, suffix int) {
	for prefix < len(before) && prefix < len(after) {
		left, leftSize := utf8.DecodeRuneInString(before[prefix:])
		right, rightSize := utf8.DecodeRuneInString(after[prefix:])
		if left != right || leftSize != rightSize {
			break
		}
		prefix += leftSize
	}
	for suffix < len(before)-prefix && suffix < len(after)-prefix {
		left, leftSize := utf8.DecodeLastRuneInString(before[:len(before)-suffix])
		right, rightSize := utf8.DecodeLastRuneInString(after[:len(after)-suffix])
		if left != right || leftSize != rightSize {
			break
		}
		suffix += leftSize
	}
	return prefix, suffix
}
