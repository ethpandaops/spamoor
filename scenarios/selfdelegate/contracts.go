package selfdelegate

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	geas "github.com/fjl/geas/asm"
)

const (
	// DefaultSetSelfDelegateOpcode is the provisional SETSELFDELEGATE opcode byte
	// assigned in EELS eips/bogota/eip-7851 (eec70724), configurable via --opcode
	// until ACDE #251 finalizes the opcode assignment.
	DefaultSetSelfDelegateOpcode byte = 0xa7

	// SetSelfDelegateGas is the static regular execution gas cost specified in
	// EIP-7851 (spec@2531ce09).
	SetSelfDelegateGas uint64 = 9_500

	// gasProbeOverhead is the exact regular gas of the instructions bracketed between
	// the two GAS opcodes in op_gas: SWAP1 (3) + POP (2) + GAS (2) = 7.
	gasProbeOverhead uint64 = 7

	// Command selectors dispatched by the delegate helper contract on byte 0 of calldata.
	selPing        byte = 0x00
	selSetDelegate byte = 0x01
	selSetDeferred byte = 0x02
	selSetTwice    byte = 0x03
	// 0x04 is invoked internally by op_subframe_revert (sets pending delegation then reverts with its result).
	selSubframeRevert byte = 0x05
	selSetP256Key     byte = 0x06
	selStaticSelf     byte = 0x07
	selRequireTag     byte = 0x08
	selSetReturn      byte = 0x09
	selSweep          byte = 0x0a
	selGasProbe       byte = 0x0b

	// Delegate tags used to distinguish delegateA from delegateB on live calls.
	delegateTagA byte = 0x01
	delegateTagB byte = 0x02

	// Storage slots used by the delegate helper contract.
	slotP256Key      uint64 = 0
	slotResult1      uint64 = 1
	slotResult2      uint64 = 2
	slotReentrantTag uint64 = 3
)

var (
	// ecdsaEnabledPrefix is the EIP-7702 ECDSA-enabled delegation indicator prefix.
	ecdsaEnabledPrefix = []byte{0xef, 0x01, 0x00}
	// ecdsaDisabledPrefix is the EIP-7851 ECDSA-disabled delegation indicator prefix.
	ecdsaDisabledPrefix = []byte{0xef, 0x01, 0x01}

	ecrecoverAddress = common.BytesToAddress([]byte{0x01})
)

func slotKey(slot uint64) common.Hash {
	var h common.Hash
	binary.BigEndian.PutUint64(h[24:32], slot)

	return h
}

// delegationIndicator builds a 23-byte delegation indicator (prefix || target).
func delegationIndicator(prefix []byte, target common.Address) []byte {
	code := make([]byte, 0, len(prefix)+common.AddressLength)
	code = append(code, prefix...)
	code = append(code, target.Bytes()...)

	return code
}

// parseOpcodeByte parses a single-byte opcode specification such as "0xa7" or "167".
func parseOpcodeByte(raw string) (byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("empty opcode value")
	}

	val, err := strconv.ParseUint(trimmed, 0, 8)
	if err != nil {
		return 0, fmt.Errorf("invalid opcode %q (expected 0x00..0xff): %w", raw, err)
	}

	return byte(val), nil
}

// constructorSource returns the runtime code that immediately follows it.
const constructorSource = `
	push @.start
	codesize
	sub
	dup1
	push @.start
	push0
	codecopy
	push0
	return

	.start:
`

// delegateTemplate is the geas source for the EIP-7851 delegate helper contract.
// Format verbs:
//   - %02[1]x: SETSELFDELEGATE opcode byte
//   - %02[2]x: delegate tag byte (0x01 for delegateA, 0x02 for delegateB)
//
// In an EIP-8141 VERIFY frame from ENTRY_POINT (0xaa), it approves when slot 0 holds a
// non-zero P-256 signer address and HASCLAIM(P256_VERIFIER, sload(0), SIG_HASH) holds.
// On plain calls and SENDER frames, empty calldata stops cleanly (allowing ETH transfers)
// and non-empty calldata dispatches on byte 0.
const delegateTemplate = `
	caller
	push 0xaa
	eq
	push @from_entrypoint
	jumpi
	push @dispatch
	jump

from_entrypoint:
	;; mode = FRAMEPARAM(TXPARAM(CURRENT_FRAME_INDEX), MODE)
	push 0x02
	push 0x0a
	#bytes 0xb0
	#bytes 0xb3
	push 1
	eq
	push @verify
	jumpi
	push @dispatch
	jump

verify:
	push 0
	sload
	dup1
	iszero
	push @fail
	jumpi
	push 0x08
	#bytes 0xb0
	swap1
	push 0x81a2
	#bytes 0xb4
	push @approve
	jumpi
	push @fail
	jump

approve:
	push 0x06
	push 0x0a
	#bytes 0xb0
	#bytes 0xb3
	push 0
	push 0
	#bytes 0xaa

dispatch:
	calldatasize
	iszero
	push @done
	jumpi

	push 0
	calldataload
	push 248
	shr

	dup1
	iszero
	push @op_ping
	jumpi

	dup1
	push 1
	eq
	push @op_set
	jumpi

	dup1
	push 2
	eq
	push @op_set_deferred
	jumpi

	dup1
	push 3
	eq
	push @op_set_twice
	jumpi

	dup1
	push 4
	eq
	push @op_set_revert
	jumpi

	dup1
	push 5
	eq
	push @op_subframe_revert
	jumpi

	dup1
	push 6
	eq
	push @op_set_key
	jumpi

	dup1
	push 7
	eq
	push @op_static_self
	jumpi

	dup1
	push 8
	eq
	push @op_require_tag
	jumpi

	dup1
	push 9
	eq
	push @op_set_return
	jumpi

	dup1
	push 10
	eq
	push @op_sweep
	jumpi

	dup1
	push 11
	eq
	push @op_gas
	jumpi

	push @fail
	jump

op_ping:
	pop
	push 0x%02[2]x
	push 0
	mstore
	push 32
	push 0
	return

op_set:
	pop
	push 1
	calldataload
	#bytes 0x%02[1]x
	dup1
	push 1
	sstore
	push 0
	mstore
	push 32
	push 0
	return

op_set_deferred:
	pop
	push 1
	calldataload
	#bytes 0x%02[1]x
	dup1
	push 1
	sstore
	push 0
	mstore

	;; Observe raw 23-byte code of address() before the deferred write commits.
	push 23
	push 0
	push 32
	address
	extcodecopy
	push 32
	mload
	push 2
	sstore

	;; Re-entrant ping to address() using 1 zero byte at mem[96] (selPing = 0x00).
	;; Revert if the inner STATICCALL fails so gas estimation cannot starve it.
	push 32
	push 64
	push 1
	push 96
	address
	gas
	staticcall
	iszero
	push @fail
	jumpi
	push 64
	mload
	push 3
	sstore

	push 96
	push 0
	return

op_set_twice:
	pop
	push 1
	calldataload
	#bytes 0x%02[1]x
	dup1
	push 1
	sstore
	push 0
	mstore

	push 33
	calldataload
	#bytes 0x%02[1]x
	dup1
	push 2
	sstore
	push 32
	mstore

	push 64
	push 0
	return

op_set_revert:
	pop
	push 1
	calldataload
	#bytes 0x%02[1]x
	push 0
	mstore
	push 32
	push 0
	revert

op_subframe_revert:
	pop
	push 4
	push 0
	mstore8
	push 32
	push 1
	push 1
	calldatacopy

	push 0
	push 0
	push 33
	push 0
	push 0
	address
	gas
	call

	dup1
	push 1
	sstore
	push 0
	mstore

	;; Record the 32-byte revert payload (SETSELFDELEGATE result) in slot 2 so the
	;; caller can distinguish an intentional revert from a halt or out-of-gas.
	push 32
	returndatasize
	lt
	push @subframe_no_ret
	jumpi
	push 32
	push 0
	push 32
	returndatacopy
	push 32
	mload
	push 2
	sstore
	push @subframe_done
	jump

subframe_no_ret:
	push 0
	push 2
	sstore

subframe_done:
	push 32
	push 0
	return

op_set_key:
	pop
	push 1
	calldataload
	push 0
	sstore
	stop

;; Invoke op_set_return (0x09, which performs no SSTORE) under STATICCALL so a halt
;; isolates EIP-7851's static-context rule rather than an SSTORE write violation.
op_static_self:
	pop
	push 9
	push 0
	mstore8
	push 32
	push 1
	push 1
	calldatacopy

	push 0
	push 0
	push 33
	push 0
	address
	gas
	staticcall

	push 0
	mstore
	push 32
	push 0
	return

op_require_tag:
	pop
	push 1
	calldataload
	push 0x%02[2]x
	eq
	push @done
	jumpi
	push @fail
	jump

;; Execute SETSELFDELEGATE and return its stack result without touching storage.
op_set_return:
	pop
	push 1
	calldataload
	#bytes 0x%02[1]x
	push 0
	mstore
	push 32
	push 0
	return

;; Sweep remaining account ETH back to caller so throwaway test EOAs do not leak funds.
op_sweep:
	pop
	push0
	push0
	push0
	push0
	selfbalance
	caller
	gas
	call
	pop
	stop

;; Measure the regular execution gas of SETSELFDELEGATE:
;; delta = cost(SWAP1=3) + cost(SETSELFDELEGATE=9500) + cost(POP=2) + cost(GAS=2) = 9507.
op_gas:
	pop
	push 1
	calldataload
	gas
	swap1
	#bytes 0x%02[1]x
	pop
	gas
	swap1
	sub
	push 0
	mstore
	push 32
	push 0
	return

done:
	stop

fail:
	push 0
	push 0
	revert
`

// constructionSetSelfDelegateTemplate is initcode that executes SETSELFDELEGATE during
// contract creation; per EIP-7851, an account under construction must halt exceptionally.
const constructionSetSelfDelegateTemplate = `
	push %s
	#bytes 0x%02x
	pop
	stop
`

// ecrecoverProbeSource forwards a caller-chosen gas stipend to ecRecover (0x01)
// via STATICCALL and returns success (32) || returndatasize (32) || word (32).
// Calldata layout: gasLimit (32 bytes) || ecrecoverInput (128 bytes).
const ecrecoverProbeSource = `
	push 128
	push 32
	push 0
	calldatacopy

	push 32
	push 128
	push 128
	push 0
	push 1
	push 0
	calldataload
	staticcall

	push 160
	mstore
	returndatasize
	push 192
	mstore
	push 128
	mload
	push 224
	mstore

	push 96
	push 160
	return
`

// purePrecompileVerifierTemplate is a minimal EIP-8141 PROOF frame contract verifier
// that executes STATICCALL(50000, precompile, 0, 0, 0, 0), discards the result, and
// stops. Per EELS #4140 (fbc5b8c9), calling ecRecover (0x01) in pure context must
// halt exceptionally even with empty input, while IDENTITY (0x04) must succeed.
const purePrecompileVerifierTemplate = `
	push 0
	push 0
	push 0
	push 0
	push 0x%02x
	push 50000
	staticcall
	pop
	stop
`

func compileGeas(name, source string) ([]byte, error) {
	compiler := geas.NewCompiler(nil)

	code := compiler.CompileString(source)
	if code == nil || compiler.Failed() {
		return nil, fmt.Errorf("failed to compile %s: %v", name, compiler.Errors())
	}

	return code, nil
}

func withConstructor(name string, runtime []byte) ([]byte, error) {
	prefix, err := compileGeas(name+" constructor", constructorSource)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, len(prefix)+len(runtime))
	out = append(out, prefix...)
	out = append(out, runtime...)

	return out, nil
}

// delegateRuntimeCode compiles the delegate helper runtime bytecode for the given
// SETSELFDELEGATE opcode byte and tag byte.
func delegateRuntimeCode(opcode, tag byte) ([]byte, error) {
	src := fmt.Sprintf(delegateTemplate, opcode, tag)

	return compileGeas(fmt.Sprintf("delegate(op=0x%02x,tag=%d)", opcode, tag), src)
}

// delegateInitCode compiles deployment initcode for the delegate helper contract.
func delegateInitCode(opcode, tag byte) ([]byte, error) {
	runtime, err := delegateRuntimeCode(opcode, tag)
	if err != nil {
		return nil, err
	}

	return withConstructor("delegate", runtime)
}

// constructionSetSelfDelegateInitCode compiles creation initcode that calls
// SETSELFDELEGATE(target) on the account under construction.
func constructionSetSelfDelegateInitCode(opcode byte, target common.Address) ([]byte, error) {
	src := fmt.Sprintf(constructionSetSelfDelegateTemplate, target.Hex(), opcode)

	return compileGeas(fmt.Sprintf("construction-ssd(op=0x%02x)", opcode), src)
}

// ecrecoverProbeRuntimeCode compiles the EIP-8151 ecRecover gas/result probe runtime.
func ecrecoverProbeRuntimeCode() ([]byte, error) {
	return compileGeas("ecrecover probe", ecrecoverProbeSource)
}

// ecrecoverProbeInitCode compiles deployment initcode for the ecRecover probe.
func ecrecoverProbeInitCode() ([]byte, error) {
	runtime, err := ecrecoverProbeRuntimeCode()
	if err != nil {
		return nil, err
	}

	return withConstructor("ecrecover probe", runtime)
}

// purePrecompileVerifierRuntimeCode compiles a pure-context contract verifier that
// STATICCALLs the given single-byte precompile address with empty input and stops.
func purePrecompileVerifierRuntimeCode(precompile byte) ([]byte, error) {
	src := fmt.Sprintf(purePrecompileVerifierTemplate, precompile)

	return compileGeas(fmt.Sprintf("pure verifier 0x%02x", precompile), src)
}

// purePrecompileVerifierInitCode compiles deployment initcode for a pure-context verifier.
func purePrecompileVerifierInitCode(precompile byte) ([]byte, error) {
	runtime, err := purePrecompileVerifierRuntimeCode(precompile)
	if err != nil {
		return nil, err
	}

	return withConstructor(fmt.Sprintf("pure verifier 0x%02x", precompile), runtime)
}

func pingCalldata() []byte {
	return []byte{selPing}
}

func sweepCalldata() []byte {
	return []byte{selSweep}
}

func selectorAddressCalldata(selector byte, addr common.Address) []byte {
	data := make([]byte, 1+32)
	data[0] = selector
	copy(data[1+12:], addr.Bytes())

	return data
}

func selectorWordCalldata(selector byte, word common.Hash) []byte {
	data := make([]byte, 1+32)
	data[0] = selector
	copy(data[1:], word.Bytes())

	return data
}

func setSelfDelegateCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selSetDelegate, target)
}

func setSelfDelegateReturnCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selSetReturn, target)
}

func setSelfDelegateReturnWordCalldata(word common.Hash) []byte {
	return selectorWordCalldata(selSetReturn, word)
}

func gasProbeCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selGasProbe, target)
}

func setDeferredCheckCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selSetDeferred, target)
}

func setTwiceCalldata(first, second common.Address) []byte {
	data := make([]byte, 1+64)
	data[0] = selSetTwice
	copy(data[1+12:1+32], first.Bytes())
	copy(data[1+32+12:1+64], second.Bytes())

	return data
}

func subframeRevertCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selSubframeRevert, target)
}

func setP256KeyCalldata(keyHash common.Hash) []byte {
	return selectorWordCalldata(selSetP256Key, keyHash)
}

func staticSelfDelegateCalldata(target common.Address) []byte {
	return selectorAddressCalldata(selStaticSelf, target)
}

func requireTagCalldata(tag byte) []byte {
	data := make([]byte, 1+32)
	data[0] = selRequireTag
	data[32] = tag

	return data
}

func ecrecoverProbeCalldata(gasLimit uint64, input []byte) []byte {
	data := make([]byte, 32+len(input))
	binary.BigEndian.PutUint64(data[24:32], gasLimit)
	copy(data[32:], input)

	return data
}
