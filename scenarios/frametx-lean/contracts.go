package frametxlean

import (
	_ "embed"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	geas "github.com/fjl/geas/asm"

	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

//go:embed account.geas
var accountSource string

//go:embed migrator.geas
var migratorSource string

// Storage slots holding the 40-byte leanSPHINCS public key:
// slot 0 = pk[0:32], slot 1 = pk[32:40] || bytes24(0).
var (
	keySlot0 = common.BigToHash(common.Big0)
	keySlot1 = common.BigToHash(common.Big1)
)

// keySlots splits a 40-byte leanSPHINCS public key into the two 32-byte storage words
// read by account.geas.
func keySlots(pk [leansphincs.PublicKeySize]byte) (slot0, slot1 common.Hash) {
	copy(slot0[:], pk[:32])
	copy(slot1[:], pk[32:])

	return slot0, slot1
}

// ecdsaDisabledPrefix is the EIP-7851 ECDSA-disabled delegation indicator prefix.
var ecdsaDisabledPrefix = []byte{0xef, 0x01, 0x01}

// ecdsaDisabledDelegation builds the 23-byte EIP-7851 ECDSA-disabled delegation
// indicator (0xef0101 || target).
func ecdsaDisabledDelegation(target common.Address) []byte {
	code := make([]byte, 0, len(ecdsaDisabledPrefix)+common.AddressLength)
	code = append(code, ecdsaDisabledPrefix...)

	return append(code, target.Bytes()...)
}

// constructorSource returns the code that follows it, the standard constructor of a
// contract without constructor arguments.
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

// deployKeySource stores the 40-byte public key across slots 0 and 1, then returns the
// account runtime code that follows it.
const deployKeySource = `
	push %s
	push 0
	sstore
	push %s
	push 1
	sstore
` + constructorSource

// initcodeDelegateSource stores the 40-byte public key across slots 0 and 1, then
// terminates with SETSELFDELEGATE (0xa7) to deposit 0xef0101 || template directly from
// initcode (EIP-7851, EIPs#12947).
const initcodeDelegateSource = `
	push %s
	push 0
	sstore
	push %s
	push 1
	sstore
	push %s
	#bytes 0xa7
`

var (
	compileOnce    sync.Once
	accountCode    []byte
	migratorCode   []byte
	compileFailure error
)

func compile(name, source string) ([]byte, error) {
	compiler := geas.NewCompiler(nil)

	code := compiler.CompileString(source)
	if code == nil || compiler.Failed() {
		return nil, fmt.Errorf("failed to compile %s: %v", name, compiler.Errors())
	}

	return code, nil
}

func compileContracts() {
	if accountCode, compileFailure = compile("the account contract", accountSource); compileFailure != nil {
		return
	}

	migratorCode, compileFailure = compile("the migrator contract", migratorSource)
}

// accountRuntimeCode returns the code every account runs.
func accountRuntimeCode() ([]byte, error) {
	compileOnce.Do(compileContracts)

	return accountCode, compileFailure
}

// withConstructor prepends the constructor that returns runtime.
func withConstructor(name, constructor string, runtime []byte) ([]byte, error) {
	prefix, err := compile(name, constructor)
	if err != nil {
		return nil, err
	}

	return append(prefix, runtime...), nil
}

// templateInitcode deploys the account code without a key: the delegate target
// migrated and initcode-delegated accounts point to via EIP-7851 SETSELFDELEGATE.
func templateInitcode() ([]byte, error) {
	runtime, err := accountRuntimeCode()
	if err != nil {
		return nil, err
	}

	return withConstructor("the template constructor", constructorSource, runtime)
}

// migratorInitcode deploys the migrator contract.
func migratorInitcode() ([]byte, error) {
	compileOnce.Do(compileContracts)

	if compileFailure != nil {
		return nil, compileFailure
	}

	return withConstructor("the migrator constructor", constructorSource, migratorCode)
}

// deployInitcode deploys an account that carries its own copy of the account code.
func deployInitcode(publicKey [leansphincs.PublicKeySize]byte) ([]byte, error) {
	runtime, err := accountRuntimeCode()
	if err != nil {
		return nil, err
	}

	slot0, slot1 := keySlots(publicKey)

	return withConstructor("the account constructor", fmt.Sprintf(deployKeySource, slot0.Hex(), slot1.Hex()), runtime)
}

// initcodeAccountInitcode builds CREATE2 initcode that stores the 40-byte public key
// across slots 0 and 1 and delegates directly to template via SETSELFDELEGATE in
// initcode (EIP-7851, EIPs#12947), depositing only the 23-byte indicator.
func initcodeAccountInitcode(publicKey [leansphincs.PublicKeySize]byte, template common.Address) ([]byte, error) {
	slot0, slot1 := keySlots(publicKey)

	return compile("the initcode-delegate constructor", fmt.Sprintf(initcodeDelegateSource, slot0.Hex(), slot1.Hex(), template.Hex()))
}

// migrateCalldata is the 96-byte calldata of an EOA's call to itself while delegated to
// the migrator: slot0 (32) || slot1 (32) || bytes32(template).
func migrateCalldata(publicKey [leansphincs.PublicKeySize]byte, template common.Address) []byte {
	slot0, slot1 := keySlots(publicKey)

	data := make([]byte, 0, 96)
	data = append(data, slot0[:]...)
	data = append(data, slot1[:]...)

	return append(data, common.BytesToHash(template.Bytes()).Bytes()...)
}
