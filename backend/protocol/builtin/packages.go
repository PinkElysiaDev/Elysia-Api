// Package builtin contains the shipped declarative protocol packages.
// Every mapping connects its own wire contract to the shared semantic core.
package builtin

import (
	"fmt"
	"strconv"
	"strings"

	p "github.com/elysia-api/backend/protocol"
)

const mappingSeparator = `,"mapping":`

//go:generate go run ../../internal/protocolgen

// The sources are embedded once, by the protocol package.
var packagesFS = p.EmbeddedPresetSources()

// Packages returns the shipped Spec/Mapping pairs as complete authored packages.
// Their static samples still require verification before a revision is activated.
func Packages() ([]p.Value, error) {
	entries, err := packagesFS.ReadDir("builtin/packages")
	if err != nil {
		return nil, err
	}
	packages := make([]p.Value, 0, len(entries))
	for _, entry := range entries {
		value, err := readPackage(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("builtin %s: %w", entry.Name(), err)
		}
		packages = append(packages, value)
	}
	return packages, nil
}

func readPackage(name string) (p.Value, error) {
	spec, err := packagesFS.ReadFile("builtin/packages/" + name + "/spec.json")
	if err != nil {
		return p.Value{}, err
	}
	mapping, err := packagesFS.ReadFile("builtin/packages/" + name + "/mapping.json")
	if err != nil {
		return p.Value{}, err
	}
	// Preserve the authored source bytes so compilation meters the real package.
	prefix := `{"schemaVersion":` + strconv.Itoa(p.ProtocolPackageSchemaVersion) + `,"spec":`
	var raw strings.Builder
	raw.Grow(len(prefix) + len(spec) + len(mappingSeparator) + len(mapping) + 1)
	raw.WriteString(prefix)
	raw.Write(spec)
	raw.WriteString(mappingSeparator)
	raw.Write(mapping)
	raw.WriteByte('}')
	return p.ParseValueText(raw.String())
}
