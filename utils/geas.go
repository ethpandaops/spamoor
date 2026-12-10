package utils

import (
	"fmt"

	"github.com/fjl/geas/asm"
)

// CompileGeas compiles EVM assembly source in geas format into bytecode.
// Exposing this helper in utils allows Yaegi plugins to compile geas sources
// without importing github.com/fjl/geas/asm directly.
func CompileGeas(source string) ([]byte, error) {
	compiler := asm.NewCompiler(nil)

	code := compiler.CompileString(source)
	if code == nil || compiler.Failed() {
		return nil, fmt.Errorf("failed to compile geas source: %v", compiler.Errors())
	}

	return code, nil
}
