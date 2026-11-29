package diagnostic

import "strconv"

// Path is borrowed scratch for one synchronous depth-first walk. Children may
// overwrite siblings after they return; only String escapes into a diagnostic.
type Path []byte

func (path Path) Suffix(suffix string) Path { return append(path, suffix...) }
func (path Path) Index(index int) Path {
	return strconv.AppendInt(append(path, '/'), int64(index), 10)
}
func (path Path) String() string { return string(path) }
