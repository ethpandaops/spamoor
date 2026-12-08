package selfdelegate

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestParseOpcodeByte(t *testing.T) {
	t.Parallel()

	valid := []struct {
		input string
		want  byte
	}{
		{"0xa7", 0xa7},
		{"0xA7", 0xa7},
		{" 0xa8 ", 0xa8},
		{"167", 0xa7},
		{"0x00", 0x00},
		{"0xff", 0xff},
	}

	for _, tc := range valid {
		got, err := ParseOpcodeByte(tc.input)
		if err != nil {
			t.Errorf("ParseOpcodeByte(%q) unexpected error: %v", tc.input, err)
			continue
		}

		if got != tc.want {
			t.Errorf("ParseOpcodeByte(%q) = 0x%02x, want 0x%02x", tc.input, got, tc.want)
		}
	}

	invalid := []string{"", "   ", "0x100", "256", "-1", "a7", "0xzz"}
	for _, raw := range invalid {
		if got, err := ParseOpcodeByte(raw); err == nil {
			t.Errorf("ParseOpcodeByte(%q) = 0x%02x, want error", raw, got)
		}
	}
}

func TestDelegationIndicator(t *testing.T) {
	t.Parallel()

	target := common.HexToAddress("0x1122334455667788990011223344556677889900")

	enabled := DelegationIndicator(ECDSAEnabledPrefix, target)
	if len(enabled) != 23 {
		t.Fatalf("enabled indicator length = %d, want 23", len(enabled))
	}

	if !bytes.Equal(enabled[:3], []byte{0xef, 0x01, 0x00}) || !bytes.Equal(enabled[3:], target.Bytes()) {
		t.Fatalf("unexpected enabled indicator: %x", enabled)
	}

	disabled := DelegationIndicator(ECDSADisabledPrefix, target)
	if len(disabled) != 23 {
		t.Fatalf("disabled indicator length = %d, want 23", len(disabled))
	}

	if !bytes.Equal(disabled[:3], []byte{0xef, 0x01, 0x01}) || !bytes.Equal(disabled[3:], target.Bytes()) {
		t.Fatalf("unexpected disabled indicator: %x", disabled)
	}
}

func TestDelegateContractsCompileAndRespectOpcode(t *testing.T) {
	t.Parallel()

	for _, opcode := range []byte{DefaultSetSelfDelegateOpcode, 0xa8, 0xf6} {
		runtimeA, err := delegateRuntimeCode(opcode, delegateTagA)
		if err != nil {
			t.Fatalf("delegateRuntimeCode(0x%02x, A): %v", opcode, err)
		}

		runtimeB, err := delegateRuntimeCode(opcode, delegateTagB)
		if err != nil {
			t.Fatalf("delegateRuntimeCode(0x%02x, B): %v", opcode, err)
		}

		if len(runtimeA) == 0 || len(runtimeA) != len(runtimeB) {
			t.Fatalf("unexpected delegate runtime lengths: A=%d B=%d", len(runtimeA), len(runtimeB))
		}

		if bytes.Equal(runtimeA, runtimeB) {
			t.Fatalf("delegateA and delegateB bytecodes must differ by tag")
		}

		// Delegate helper must emit the configured SETSELFDELEGATE byte in all 5 handler sites
		// (op_set, op_set_deferred, op_set_twice x2, op_set_revert) and EIP-8141 opcodes.
		if count := bytes.Count(runtimeA, []byte{opcode}); count < 5 {
			t.Errorf("opcode 0x%02x appears %d times in delegateA runtime, want at least 5", opcode, count)
		}

		for _, frameOp := range []byte{0xaa, 0xb0, 0xb3, 0xb4} {
			if bytes.IndexByte(runtimeA, frameOp) < 0 {
				t.Errorf("delegateA runtime missing EIP-8141 opcode 0x%02x", frameOp)
			}
		}

		// Ensure the runtime does not start with 0xef (would violate EIP-3541).
		if runtimeA[0] == 0xef || runtimeB[0] == 0xef {
			t.Fatalf("delegate runtime starts with banned 0xef byte")
		}

		initA, err := delegateInitCode(opcode, delegateTagA)
		if err != nil {
			t.Fatalf("delegateInitCode(0x%02x, A): %v", opcode, err)
		}

		if !bytes.HasSuffix(initA, runtimeA) || len(initA) <= len(runtimeA) {
			t.Fatalf("delegate initcode does not wrap runtime cleanly")
		}
	}

	// Verify changing the opcode actually changes the compiled bytecode.
	codeA7, err := delegateRuntimeCode(0xa7, delegateTagA)
	if err != nil {
		t.Fatal(err)
	}

	codeA8, err := delegateRuntimeCode(0xa8, delegateTagA)
	if err != nil {
		t.Fatal(err)
	}

	if len(codeA7) != len(codeA8) || bytes.Equal(codeA7, codeA8) {
		t.Fatalf("changing SETSELFDELEGATE opcode from 0xa7 to 0xa8 did not update bytecode as expected")
	}

	diffs := 0
	for i := range codeA7 {
		if codeA7[i] != codeA8[i] {
			if codeA7[i] != 0xa7 || codeA8[i] != 0xa8 {
				t.Fatalf("unexpected diff at byte %d: 0x%02x vs 0x%02x", i, codeA7[i], codeA8[i])
			}

			diffs++
		}
	}

	if diffs != 5 {
		t.Fatalf("expected exactly 5 SETSELFDELEGATE instruction sites, got %d diffs", diffs)
	}
}

func TestProbeAndPureVerifiersCompile(t *testing.T) {
	t.Parallel()

	probeRuntime, err := ecrecoverProbeRuntimeCode()
	if err != nil {
		t.Fatalf("ecrecoverProbeRuntimeCode: %v", err)
	}

	if bytes.IndexByte(probeRuntime, 0xfa) < 0 { // STATICCALL
		t.Fatalf("ecrecover probe runtime missing STATICCALL (0xfa)")
	}

	probeInit, err := ecrecoverProbeInitCode()
	if err != nil {
		t.Fatalf("ecrecoverProbeInitCode: %v", err)
	}

	if !bytes.HasSuffix(probeInit, probeRuntime) {
		t.Fatalf("ecrecover probe initcode missing runtime suffix")
	}

	ecrecoverVerifier, err := purePrecompileVerifierRuntimeCode(0x01)
	if err != nil {
		t.Fatalf("purePrecompileVerifierRuntimeCode(0x01): %v", err)
	}

	identityVerifier, err := purePrecompileVerifierRuntimeCode(0x04)
	if err != nil {
		t.Fatalf("purePrecompileVerifierRuntimeCode(0x04): %v", err)
	}

	if len(ecrecoverVerifier) != len(identityVerifier) || bytes.Equal(ecrecoverVerifier, identityVerifier) {
		t.Fatalf("pure verifier bytecodes for 0x01 and 0x04 should match in length and differ by precompile address")
	}

	// Expected sequence: 4x PUSH0, PUSH1 <addr>, PUSH2 50000 (0xc350), STATICCALL (0xfa), POP (0x50), STOP (0x00)
	wantEc := []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x60, 0x01, 0x61, 0xc3, 0x50, 0xfa, 0x50, 0x00}
	if !bytes.Equal(ecrecoverVerifier, wantEc) {
		t.Fatalf("pure ecRecover verifier bytecode = %x, want %x", ecrecoverVerifier, wantEc)
	}

	wantID := []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x60, 0x04, 0x61, 0xc3, 0x50, 0xfa, 0x50, 0x00}
	if !bytes.Equal(identityVerifier, wantID) {
		t.Fatalf("pure identity verifier bytecode = %x, want %x", identityVerifier, wantID)
	}

	if _, err := purePrecompileVerifierInitCode(0x01); err != nil {
		t.Fatalf("purePrecompileVerifierInitCode(0x01): %v", err)
	}
}

func TestCalldataEncoders(t *testing.T) {
	t.Parallel()

	addr1 := common.HexToAddress("0x1000000000000000000000000000000000000001")
	addr2 := common.HexToAddress("0x2000000000000000000000000000000000000002")
	keyHash := common.HexToHash("0xdeadbeef")

	if got := pingCalldata(); !bytes.Equal(got, []byte{selPing}) {
		t.Fatalf("pingCalldata = %x", got)
	}

	if got := setSelfDelegateCalldata(addr1); len(got) != 33 || got[0] != selSetDelegate || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("setSelfDelegateCalldata = %x", got)
	}

	if got := setDeferredCheckCalldata(addr1); len(got) != 33 || got[0] != selSetDeferred || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("setDeferredCheckCalldata = %x", got)
	}

	if got := setTwiceCalldata(addr1, addr2); len(got) != 65 || got[0] != selSetTwice ||
		!bytes.Equal(got[13:33], addr1.Bytes()) || !bytes.Equal(got[45:65], addr2.Bytes()) {
		t.Fatalf("setTwiceCalldata = %x", got)
	}

	if got := subframeRevertCalldata(addr1); len(got) != 33 || got[0] != selSubframeRevert || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("subframeRevertCalldata = %x", got)
	}

	if got := setP256KeyCalldata(keyHash); len(got) != 33 || got[0] != selSetP256Key || !bytes.Equal(got[1:], keyHash.Bytes()) {
		t.Fatalf("setP256KeyCalldata = %x", got)
	}

	if got := staticSelfDelegateCalldata(addr1); len(got) != 33 || got[0] != selStaticSelf || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("staticSelfDelegateCalldata = %x", got)
	}

	if got := requireTagCalldata(delegateTagB); len(got) != 33 || got[0] != selRequireTag || got[32] != delegateTagB {
		t.Fatalf("requireTagCalldata = %x", got)
	}

	probeIn := make([]byte, 128)
	probeIn[0] = 0xab
	probeIn[127] = 0xcd

	if got := ecrecoverProbeCalldata(3_000, probeIn); len(got) != 160 || word(got[:32]) != 3_000 || !bytes.Equal(got[32:], probeIn) {
		t.Fatalf("ecrecoverProbeCalldata unexpected output: len=%d gas=%d", len(got), word(got[:32]))
	}
}
