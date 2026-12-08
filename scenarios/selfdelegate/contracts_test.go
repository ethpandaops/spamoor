package selfdelegate

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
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
		got, err := parseOpcodeByte(tc.input)
		if err != nil {
			t.Errorf("parseOpcodeByte(%q) unexpected error: %v", tc.input, err)
			continue
		}

		if got != tc.want {
			t.Errorf("parseOpcodeByte(%q) = 0x%02x, want 0x%02x", tc.input, got, tc.want)
		}
	}

	invalid := []string{"", "   ", "0x100", "256", "-1", "a7", "0xzz"}
	for _, raw := range invalid {
		if got, err := parseOpcodeByte(raw); err == nil {
			t.Errorf("parseOpcodeByte(%q) = 0x%02x, want error", raw, got)
		}
	}
}

func TestDelegationIndicator(t *testing.T) {
	t.Parallel()

	target := common.HexToAddress("0x1122334455667788990011223344556677889900")

	enabled := delegationIndicator(ecdsaEnabledPrefix, target)
	if len(enabled) != 23 {
		t.Fatalf("enabled indicator length = %d, want 23", len(enabled))
	}

	if !bytes.Equal(enabled[:3], []byte{0xef, 0x01, 0x00}) || !bytes.Equal(enabled[3:], target.Bytes()) {
		t.Fatalf("unexpected enabled indicator: %x", enabled)
	}

	disabled := delegationIndicator(ecdsaDisabledPrefix, target)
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

		// Delegate helper must emit the configured SETSELFDELEGATE byte in all 7 handler sites
		// (op_set, op_set_deferred, op_set_twice x2, op_set_revert, op_set_return, op_gas)
		// plus EIP-8141 opcodes.
		if count := bytes.Count(runtimeA, []byte{opcode}); count < 7 {
			t.Errorf("opcode 0x%02x appears %d times in delegateA runtime, want at least 7", opcode, count)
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

		deployedA, _, _, err := runtime.Create(initA, &runtime.Config{GasLimit: 10_000_000})
		if err != nil {
			t.Fatalf("runtime.Create(delegateA, 0x%02x): %v", opcode, err)
		}

		if !bytes.Equal(deployedA, runtimeA) {
			t.Fatalf("deployed delegateA bytecode differs from runtime (%d vs %d bytes)", len(deployedA), len(runtimeA))
		}
	}

	// Verify changing the opcode updates exactly the 7 SETSELFDELEGATE instruction sites.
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

	if diffs != 7 {
		t.Fatalf("expected exactly 7 SETSELFDELEGATE instruction sites, got %d diffs", diffs)
	}
}

func TestProbeAndPureVerifiersCompileAndExecute(t *testing.T) {
	t.Parallel()

	probeRuntime, err := ecrecoverProbeRuntimeCode()
	if err != nil {
		t.Fatalf("ecrecoverProbeRuntimeCode: %v", err)
	}

	probeInit, err := ecrecoverProbeInitCode()
	if err != nil {
		t.Fatalf("ecrecoverProbeInitCode: %v", err)
	}

	deployedProbe, _, _, err := runtime.Create(probeInit, &runtime.Config{GasLimit: 10_000_000})
	if err != nil {
		t.Fatalf("runtime.Create(ecrecoverProbe): %v", err)
	}

	if !bytes.Equal(deployedProbe, probeRuntime) {
		t.Fatalf("deployed ecrecoverProbe differs from runtime")
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	signer := crypto.PubkeyToAddress(key.PublicKey)

	validInput, err := ecrecoverInput(key)
	if err != nil {
		t.Fatal(err)
	}

	// Execute ecRecover probe on standard EVM: 10000 gas recovers signer, 2999 gas OOGs,
	// and invalid signature at 3000 gas returns (1, 0, 0).
	out, _, err := runtime.Execute(probeRuntime, ecrecoverProbeCalldata(10_000, validInput), &runtime.Config{GasLimit: 1_000_000})
	if err != nil {
		t.Fatalf("ecrecoverProbe(10000): %v", err)
	}

	res, ok := parseEcrecoverProbe(out)
	if !ok || res.success != 1 || res.returnSize != 32 || !bytes.Equal(res.recovered, common.LeftPadBytes(signer.Bytes(), 32)) {
		t.Fatalf("ecrecoverProbe(10000) = %+v (ok=%v), want signer %s", res, ok, signer)
	}

	out, _, err = runtime.Execute(probeRuntime, ecrecoverProbeCalldata(2_999, validInput), &runtime.Config{GasLimit: 1_000_000})
	if err != nil {
		t.Fatalf("ecrecoverProbe(2999): %v", err)
	}

	res, ok = parseEcrecoverProbe(out)
	if !ok || res.success != 0 || res.returnSize != 0 {
		t.Fatalf("ecrecoverProbe(2999) = %+v (ok=%v), want OOG (0, 0)", res, ok)
	}

	out, _, err = runtime.Execute(probeRuntime, ecrecoverProbeCalldata(3_000, invalidEcrecoverInput()), &runtime.Config{GasLimit: 1_000_000})
	if err != nil {
		t.Fatalf("ecrecoverProbe(invalid): %v", err)
	}

	res, ok = parseEcrecoverProbe(out)
	if !ok || res.success != 1 || res.returnSize != 0 {
		t.Fatalf("ecrecoverProbe(invalid) = %+v (ok=%v), want (1, 0)", res, ok)
	}

	ecrecoverVerifier, err := purePrecompileVerifierRuntimeCode(0x01)
	if err != nil {
		t.Fatalf("purePrecompileVerifierRuntimeCode(0x01): %v", err)
	}

	identityVerifier, err := purePrecompileVerifierRuntimeCode(0x04)
	if err != nil {
		t.Fatalf("purePrecompileVerifierRuntimeCode(0x04): %v", err)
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

	for _, code := range [][]byte{ecrecoverVerifier, identityVerifier} {
		if _, _, err := runtime.Execute(code, nil, &runtime.Config{GasLimit: 1_000_000}); err != nil {
			t.Fatalf("pure verifier execution failed: %v", err)
		}
	}

	if _, err := purePrecompileVerifierInitCode(0x01); err != nil {
		t.Fatalf("purePrecompileVerifierInitCode(0x01): %v", err)
	}
}

func TestDelegateBytecodeRuntimeBehavior(t *testing.T) {
	t.Parallel()

	runtimeA, err := delegateRuntimeCode(DefaultSetSelfDelegateOpcode, delegateTagA)
	if err != nil {
		t.Fatal(err)
	}

	runtimeB, err := delegateRuntimeCode(DefaultSetSelfDelegateOpcode, delegateTagB)
	if err != nil {
		t.Fatal(err)
	}

	// Empty calldata stops cleanly (allowing ETH transfers).
	out, _, err := runtime.Execute(runtimeA, nil, &runtime.Config{GasLimit: 1_000_000})
	if err != nil || len(out) != 0 {
		t.Fatalf("empty calldata: out=%x err=%v", out, err)
	}

	// Ping returns delegateTagA / delegateTagB.
	out, _, err = runtime.Execute(runtimeA, pingCalldata(), &runtime.Config{GasLimit: 1_000_000})
	if err != nil || word(out) != uint64(delegateTagA) {
		t.Fatalf("delegateA ping: out=%x err=%v", out, err)
	}

	out, _, err = runtime.Execute(runtimeB, pingCalldata(), &runtime.Config{GasLimit: 1_000_000})
	if err != nil || word(out) != uint64(delegateTagB) {
		t.Fatalf("delegateB ping: out=%x err=%v", out, err)
	}

	// requireTag succeeds on matching tag and reverts on mismatch.
	if _, _, err := runtime.Execute(runtimeA, requireTagCalldata(delegateTagA), &runtime.Config{GasLimit: 1_000_000}); err != nil {
		t.Fatalf("delegateA requireTag(A): %v", err)
	}

	if _, _, err := runtime.Execute(runtimeA, requireTagCalldata(delegateTagB), &runtime.Config{GasLimit: 1_000_000}); err == nil {
		t.Fatal("delegateA requireTag(B) unexpectedly succeeded")
	}

	// Unknown selector reverts.
	if _, _, err := runtime.Execute(runtimeA, []byte{0xff}, &runtime.Config{GasLimit: 1_000_000}); err == nil {
		t.Fatal("unknown selector unexpectedly succeeded")
	}

	// setP256Key writes slot 0.
	keyHash := common.HexToHash("0x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	contractAddr := common.HexToAddress("0x000000000000000000000000000000000000c0de")
	callerAddr := common.HexToAddress("0x000000000000000000000000000000000000ca11")

	_, state, err := runtime.Execute(runtimeA, setP256KeyCalldata(keyHash), &runtime.Config{GasLimit: 1_000_000})
	if err != nil {
		t.Fatalf("setP256Key: %v", err)
	}

	// runtime.Execute uses address 0x...00000000636f6465 ("code") by default; check via runtime.Call on explicit address.
	state.CreateAccount(contractAddr)
	state.SetCode(contractAddr, runtimeA, 0)
	state.AddBalance(contractAddr, uint256.NewInt(1_000_000), 0)

	if _, _, err := runtime.Call(contractAddr, setP256KeyCalldata(keyHash), &runtime.Config{
		Origin:   callerAddr,
		State:    state,
		GasLimit: 1_000_000,
	}); err != nil {
		t.Fatalf("Call setP256Key: %v", err)
	}

	if got := state.GetState(contractAddr, slotKey(slotP256Key)); got != keyHash {
		t.Fatalf("slot 0 = %s, want %s", got, keyHash)
	}

	// Sweep transfers contract balance back to caller.
	if _, _, err := runtime.Call(contractAddr, sweepCalldata(), &runtime.Config{
		Origin:   callerAddr,
		State:    state,
		GasLimit: 1_000_000,
	}); err != nil {
		t.Fatalf("Call sweep: %v", err)
	}

	if bal := state.GetBalance(contractAddr); !bal.IsZero() {
		t.Fatalf("contract balance after sweep = %s, want 0", bal)
	}

	if bal := state.GetBalance(callerAddr); bal.Cmp(uint256.NewInt(1_000_000)) != 0 {
		t.Fatalf("caller balance after sweep = %s, want 1000000", bal)
	}

	// op_set_return (0x09) and construction initcode must reach and fault on 0xa7 (no preceding SSTORE).
	target := common.HexToAddress("0x000000000000000000000000000000000000beef")
	if _, _, err := runtime.Execute(runtimeA, setSelfDelegateReturnCalldata(target), &runtime.Config{GasLimit: 1_000_000}); err == nil || !strings.Contains(err.Error(), "0xa7") {
		t.Fatalf("op_set_return error = %v, want invalid opcode 0xa7", err)
	}

	initCode, err := constructionSetSelfDelegateInitCode(DefaultSetSelfDelegateOpcode, target)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := runtime.Create(initCode, &runtime.Config{GasLimit: 1_000_000}); err == nil || !strings.Contains(err.Error(), "0xa7") {
		t.Fatalf("constructionSetSelfDelegateInitCode error = %v, want invalid opcode 0xa7", err)
	}

	// Substitute opcode 0x15 (ISZERO: 1-in, 1-out, 3 gas) to execute op_gas, op_subframe_revert,
	// and op_set_deferred end-to-end on the standard EVM.
	iszeroDelegate, err := delegateRuntimeCode(0x15, delegateTagA)
	if err != nil {
		t.Fatal(err)
	}

	// op_gas bracket proof: ISZERO (3) + gasProbeOverhead (7) = 10.
	out, _, err = runtime.Execute(iszeroDelegate, gasProbeCalldata(target), &runtime.Config{GasLimit: 1_000_000})
	if err != nil || word(out) != 3+gasProbeOverhead {
		t.Fatalf("op_gas(ISZERO) = %d (err %v), want %d", word(out), err, 3+gasProbeOverhead)
	}

	// op_subframe_revert + op_set_deferred with ISZERO(0) == 1 on explicit state address.
	simAddr := common.HexToAddress("0x00000000000000000000000000000000000051a0")
	_, simState, err := runtime.Execute(iszeroDelegate, nil, &runtime.Config{GasLimit: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}

	simState.CreateAccount(simAddr)
	simState.SetCode(simAddr, iszeroDelegate, 0)

	out, _, err = runtime.Call(simAddr, subframeRevertCalldata(common.Address{}), &runtime.Config{
		Origin:   callerAddr,
		State:    simState,
		GasLimit: 1_000_000,
	})
	if err != nil || word(out) != 0 {
		t.Fatalf("op_subframe_revert(ISZERO): out=%x err=%v", out, err)
	}

	if got1, got2 := simState.GetState(simAddr, slotKey(slotResult1)), simState.GetState(simAddr, slotKey(slotResult2)); got1 != (common.Hash{}) || got2 != slotKey(1) {
		t.Fatalf("op_subframe_revert slots: slot1=%s slot2=%s, want 0 and 1", got1, got2)
	}

	out, _, err = runtime.Call(simAddr, setDeferredCheckCalldata(common.Address{}), &runtime.Config{
		Origin:   callerAddr,
		State:    simState,
		GasLimit: 1_000_000,
	})
	if err != nil || len(out) != 96 || word(out[:32]) != 1 || word(out[64:96]) != uint64(delegateTagA) {
		t.Fatalf("op_set_deferred(ISZERO): out=%x err=%v", out, err)
	}

	if gotTag := simState.GetState(simAddr, slotKey(slotReentrantTag)); gotTag != slotKey(uint64(delegateTagA)) {
		t.Fatalf("op_set_deferred slot3=%s, want %s", gotTag, slotKey(uint64(delegateTagA)))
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

	if got := sweepCalldata(); !bytes.Equal(got, []byte{selSweep}) {
		t.Fatalf("sweepCalldata = %x", got)
	}

	if got := setSelfDelegateCalldata(addr1); len(got) != 33 || got[0] != selSetDelegate || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("setSelfDelegateCalldata = %x", got)
	}

	if got := setSelfDelegateReturnCalldata(addr1); len(got) != 33 || got[0] != selSetReturn || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("setSelfDelegateReturnCalldata = %x", got)
	}

	if got := setSelfDelegateReturnWordCalldata(keyHash); len(got) != 33 || got[0] != selSetReturn || !bytes.Equal(got[1:], keyHash.Bytes()) {
		t.Fatalf("setSelfDelegateReturnWordCalldata = %x", got)
	}

	if got := gasProbeCalldata(addr1); len(got) != 33 || got[0] != selGasProbe || !bytes.Equal(got[13:], addr1.Bytes()) {
		t.Fatalf("gasProbeCalldata = %x", got)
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

	if got := slotKey(slotReentrantTag); got != common.BigToHash(big.NewInt(int64(slotReentrantTag))) {
		t.Fatalf("slotKey mismatch: %s", got)
	}
}
