// Command protocolgen compiles shipped declarative protocol packages
// (spec.json + mapping.json) into hash-pinned native Go codecs under
// backend/protocol/builtin/codec_<name>_generated.go.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/protocol/codegen"
)

func main() {
	if err := run(); err != nil {
		panic(fmt.Errorf("protocolgen: %w", err))
	}
}

func run() error {
	packages, err := builtin.Packages()
	if err != nil {
		return fmt.Errorf("load builtin packages: %w", err)
	}
	outDir := filepath.Join("protocol", "builtin")
	if _, err := os.Stat(outDir); err != nil {
		outDir = filepath.Join("backend", "protocol", "builtin")
	}
	written, err := codegen.Generate(packages, outDir)
	if err != nil {
		return err
	}
	for _, f := range written {
		fmt.Printf("generated %s\n", f)
	}
	return nil
}
