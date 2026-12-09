package utils

import (
	"bytes"
	"testing"
)

func TestCompileGeasValid(t *testing.T) {
	t.Parallel()

	code, err := CompileGeas("push0\nstop\n")
	if err != nil {
		t.Fatalf("CompileGeas returned unexpected error: %v", err)
	}

	want := []byte{0x5f, 0x00}
	if !bytes.Equal(code, want) {
		t.Fatalf("CompileGeas bytecode = %x, want %x", code, want)
	}
}

func TestCompileGeasCustomBytes(t *testing.T) {
	t.Parallel()

	src := `
	push 0x01
	#bytes 0xa7
	pop
	stop
`

	code, err := CompileGeas(src)
	if err != nil {
		t.Fatalf("CompileGeas returned unexpected error: %v", err)
	}

	want := []byte{0x60, 0x01, 0xa7, 0x50, 0x00}
	if !bytes.Equal(code, want) {
		t.Fatalf("CompileGeas bytecode = %x, want %x", code, want)
	}
}

func TestCompileGeasInvalid(t *testing.T) {
	t.Parallel()

	if _, err := CompileGeas("not_a_real_opcode_xyz\n"); err == nil {
		t.Fatal("CompileGeas succeeded on invalid assembly, want error")
	}
}
