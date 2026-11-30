// Command protocolgen compiles shipped declarative protocol packages
// (spec.json + mapping.json) into hash-pinned native Go codecs under
// backend/protocol/builtin/codec_<name>_generated.go.
//
// It runs from backend/protocol/builtin through go generate and writes into the
// current directory. With --check it reports stale codecs instead of writing.
package main

import (
	"fmt"
	"os"

	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/protocol/codegen"
)

func main() {
	if err := run(); err != nil {
		panic(fmt.Errorf("protocolgen: %w", err))
	}
}

func run() error {
	check := false
	for _, arg := range os.Args[1:] {
		if arg != "--check" {
			return fmt.Errorf("unknown argument %q", arg)
		}
		check = true
	}
	packages, err := builtin.Packages()
	if err != nil {
		return fmt.Errorf("load builtin packages: %w", err)
	}
	if check {
		stale, err := codegen.StaleCodecs(packages, ".")
		if err != nil {
			return err
		}
		if len(stale) != 0 {
			return fmt.Errorf("stale codecs %v; run go generate ./protocol/builtin", stale)
		}
		fmt.Println("native codecs are up to date")
		return nil
	}
	written, err := codegen.Generate(packages, ".")
	if err != nil {
		return err
	}
	for _, f := range written {
		fmt.Printf("generated %s\n", f)
	}
	return nil
}
