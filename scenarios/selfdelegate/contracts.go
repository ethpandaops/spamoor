package selfdelegate

import (
	_ "embed"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	geas "github.com/fjl/geas/asm"
)

const (
	// DefaultSetSelfDelegateOpcode is the EIP-7851 SETSELFDELEGATE opcode byte
	// (0xa7), configurable via --opcode for devnet overrides.
	DefaultSetSelfDelegateOpcode byte = 0xa7

	// SetSelfDelegateGas is the static regular execution gas cost specified in
	// EIP-7851 (Specification / Gas Cost).
	SetSelfDelegateGas uint64 = 9_500

	// gasProbeOverhead is the exact regular gas of the instructions bracketed between
	// the two GAS opcodes in op_gas: SWAP1 (3) + POP (2) + GAS (2) = 7.
	gasProbeOverhead uint64 = 7

	// EIP-8151 + EIP-8038 ecRecover precompile gas thresholds:
	//   - BASE_GAS = 3000 (charged on invalid recovery with no code check)
	//   - Cold account/code check = 3100 -> 6100 total (6099 OOG, 6100 OK)
	//   - Warm account/code check = 200  -> 3200 total (3199 OOG, 3200 OK)
	EcrecoverBaseGas uint64 = 3_000
	EcrecoverColdGas uint64 = 6_100
	EcrecoverWarmGas uint64 = 3_200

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
	selInspectCode    byte = 0x0c
	selDelegatecall   byte = 0x0d
	selVouchEcrecover byte = 0x0e
	selVouchLeave     byte = 0x0f

	// Delegate tags used to distinguish delegateA from delegateB on live calls.
	delegateTagA byte = 0x01
	delegateTagB byte = 0x02

	// Storage slots used by the delegate helper contract.
	slotP256Key          uint64 = 0
	slotResult1          uint64 = 1
	slotResult2          uint64 = 2
	slotReentrantTag     uint64 = 3
	slotDeferredCodeSize uint64 = 4
	slotDeferredCodeHash uint64 = 5
	slotVerifiedTag      uint64 = 6
)

//go:embed contracts/constructor.geas
var constructorSource string

//go:embed contracts/delegate.geas
var delegateSource string

//go:embed contracts/ecrecover_probe.geas
var ecrecoverProbeSource string

//go:embed contracts/pure_verifier.geas
var pureVerifierSource string

//go:embed contracts/construction_ssd.geas
var constructionSSDSource string

var (
	// ecdsaEnabledPrefix is the EIP-7702 ECDSA-enabled delegation indicator prefix.
	ecdsaEnabledPrefix = []byte{0xef, 0x01, 0x00}
	// ecdsaDisabledPrefix is the EIP-7851 ECDSA-disabled delegation indicator prefix.
	ecdsaDisabledPrefix = []byte{0xef, 0x01, 0x01}

	// EcrecoverVouchPrefix is keccak256("EIP-8151 vouch"), the domain separator for
	// EIP-8151 transient storage vouching slots:
	//   slot = keccak256(VOUCH_PREFIX || hash || v_32 || r_32 || s_32)
	EcrecoverVouchPrefix = common.HexToHash("0x0a49df071b52ad385cf3b868cfb9a22dcb15cf05316eb181a1c94a3b7ef68e19")

	ecrecoverAddress = common.BytesToAddress([]byte{0x01})

	staticCompileOnce  sync.Once
	constructorPrefix  []byte
	ecrecoverProbeCode []byte
	staticCompileErr   error

	delegateCacheMu sync.Mutex
	delegateCache   = make(map[uint16][]byte)

	pureVerifierCacheMu sync.Mutex
	pureVerifierCache   = make(map[byte][]byte)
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

func compileGeas(name, source string) ([]byte, error) {
	compiler := geas.NewCompiler(nil)

	code := compiler.CompileString(source)
	if code == nil || compiler.Failed() {
		return nil, fmt.Errorf("failed to compile %s: %v", name, compiler.Errors())
	}

	return code, nil
}

func compileStaticContracts() {
	if constructorPrefix, staticCompileErr = compileGeas("constructor", constructorSource); staticCompileErr != nil {
		return
	}

	ecrecoverProbeCode, staticCompileErr = compileGeas("ecrecover probe", ecrecoverProbeSource)
}

func cloneBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)

	return out
}

func withConstructor(runtime []byte) ([]byte, error) {
	staticCompileOnce.Do(compileStaticContracts)

	if staticCompileErr != nil {
		return nil, staticCompileErr
	}

	out := make([]byte, 0, len(constructorPrefix)+len(runtime))
	out = append(out, constructorPrefix...)
	out = append(out, runtime...)

	return out, nil
}

// delegateRuntimeCode compiles and caches the delegate helper runtime bytecode for the
// given SETSELFDELEGATE opcode byte and tag byte.
func delegateRuntimeCode(opcode, tag byte) ([]byte, error) {
	key := uint16(opcode)<<8 | uint16(tag)

	delegateCacheMu.Lock()
	defer delegateCacheMu.Unlock()

	if cached, ok := delegateCache[key]; ok {
		return cloneBytes(cached), nil
	}

	replacer := strings.NewReplacer(
		"{{SETSELFDELEGATE_OP}}", fmt.Sprintf("0x%02x", opcode),
		"{{DELEGATE_TAG}}", fmt.Sprintf("0x%02x", tag),
		"{{EIP8151_VOUCH_PREFIX}}", EcrecoverVouchPrefix.Hex(),
	)

	code, err := compileGeas(fmt.Sprintf("delegate(op=0x%02x,tag=%d)", opcode, tag), replacer.Replace(delegateSource))
	if err != nil {
		return nil, err
	}

	delegateCache[key] = code

	return cloneBytes(code), nil
}

// delegateInitCode compiles deployment initcode for the delegate helper contract.
func delegateInitCode(opcode, tag byte) ([]byte, error) {
	runtime, err := delegateRuntimeCode(opcode, tag)
	if err != nil {
		return nil, err
	}

	return withConstructor(runtime)
}

// constructionSetSelfDelegateInitCode compiles creation initcode that calls
// SETSELFDELEGATE(target) on the account under construction.
func constructionSetSelfDelegateInitCode(opcode byte, target common.Address) ([]byte, error) {
	replacer := strings.NewReplacer(
		"{{TARGET_ADDR}}", target.Hex(),
		"{{SETSELFDELEGATE_OP}}", fmt.Sprintf("0x%02x", opcode),
	)

	return compileGeas(fmt.Sprintf("construction-ssd(op=0x%02x)", opcode), replacer.Replace(constructionSSDSource))
}

// ecrecoverProbeRuntimeCode returns the compiled EIP-8151 ecRecover gas/result probe runtime.
func ecrecoverProbeRuntimeCode() ([]byte, error) {
	staticCompileOnce.Do(compileStaticContracts)

	if staticCompileErr != nil {
		return nil, staticCompileErr
	}

	return cloneBytes(ecrecoverProbeCode), nil
}

// ecrecoverProbeInitCode compiles deployment initcode for the ecRecover probe.
func ecrecoverProbeInitCode() ([]byte, error) {
	runtime, err := ecrecoverProbeRuntimeCode()
	if err != nil {
		return nil, err
	}

	return withConstructor(runtime)
}

// purePrecompileVerifierRuntimeCode compiles and caches a pure-context contract verifier
// that STATICCALLs the given single-byte precompile address with empty input and stops.
func purePrecompileVerifierRuntimeCode(precompile byte) ([]byte, error) {
	pureVerifierCacheMu.Lock()
	defer pureVerifierCacheMu.Unlock()

	if cached, ok := pureVerifierCache[precompile]; ok {
		return cloneBytes(cached), nil
	}

	src := strings.ReplaceAll(pureVerifierSource, "{{PRECOMPILE_ADDR}}", fmt.Sprintf("0x%02x", precompile))

	code, err := compileGeas(fmt.Sprintf("pure verifier 0x%02x", precompile), src)
	if err != nil {
		return nil, err
	}

	pureVerifierCache[precompile] = code

	return cloneBytes(code), nil
}

// purePrecompileVerifierInitCode compiles deployment initcode for a pure-context verifier.
func purePrecompileVerifierInitCode(precompile byte) ([]byte, error) {
	runtime, err := purePrecompileVerifierRuntimeCode(precompile)
	if err != nil {
		return nil, err
	}

	return withConstructor(runtime)
}

func pingCalldata() []byte {
	return []byte{selPing}
}

func sweepCalldata() []byte {
	return []byte{selSweep}
}

func inspectCodeCalldata() []byte {
	return []byte{selInspectCode}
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

func delegatecallSetCalldata(helper, target common.Address) []byte {
	data := make([]byte, 1+64)
	data[0] = selDelegatecall
	copy(data[1+12:1+32], helper.Bytes())
	copy(data[1+32+12:1+64], target.Bytes())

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

// vouchSlot computes the EIP-8151 transient storage slot for vouching a single
// ecRecover(hash, v, r, s) tuple:
//
//	slot = keccak256(VOUCH_PREFIX || hash || v_32 || r_32 || s_32)
func vouchSlot(hash, v, r, s common.Hash) common.Hash {
	return crypto.Keccak256Hash(EcrecoverVouchPrefix.Bytes(), hash.Bytes(), v.Bytes(), r.Bytes(), s.Bytes())
}

// vouchSlotFromInput computes the EIP-8151 transient storage vouch slot from a
// 128-byte ecRecover input buffer (hash || v_32 || r_32 || s_32).
func vouchSlotFromInput(input []byte) (common.Hash, error) {
	if len(input) != 128 {
		return common.Hash{}, fmt.Errorf("invalid ecRecover input length %d, want 128", len(input))
	}

	return vouchSlot(
		common.BytesToHash(input[0:32]),
		common.BytesToHash(input[32:64]),
		common.BytesToHash(input[64:96]),
		common.BytesToHash(input[96:128]),
	), nil
}

// vouchEcrecoverCalldata encodes calldata for op_vouch_ecrecover(input1, input2).
func vouchEcrecoverCalldata(input1, input2 []byte) []byte {
	data := make([]byte, 1+256)
	data[0] = selVouchEcrecover
	copy(data[1:129], input1)
	copy(data[129:257], input2)

	return data
}

// vouchLeaveCalldata encodes calldata for op_vouch_leave(input).
func vouchLeaveCalldata(input []byte) []byte {
	data := make([]byte, 1+128)
	data[0] = selVouchLeave
	copy(data[1:129], input)

	return data
}

// ecrecoverProbeCalldata builds calldata for ecrecover_probe.geas. When warm is true,
// a 32-byte non-zero flag is appended so the probe warms the recovered address via a
// preliminary full-gas ecRecover call before executing the measured STATICCALL.
func ecrecoverProbeCalldata(gasLimit uint64, input []byte, warm bool) []byte {
	size := 32 + len(input)
	if warm {
		size += 32
	}

	data := make([]byte, size)
	binary.BigEndian.PutUint64(data[24:32], gasLimit)
	copy(data[32:], input)

	if warm {
		data[len(data)-1] = 1
	}

	return data
}
