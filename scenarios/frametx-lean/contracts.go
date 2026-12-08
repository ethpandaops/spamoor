package frametxlean

import (
	_ "embed"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	geas "github.com/fjl/geas/asm"
)

//go:embed account.geas
var accountSource string

//go:embed migrator.geas
var migratorSource string

// keySlot is the storage slot of an account's leanSPHINCS public key.
var keySlot = common.Hash{}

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

// deployKeySource stores the public key, then returns the account code that follows it.
const deployKeySource = `
	push %s
	push 0
	sstore
` + constructorSource

// adoptSource stores the public key and adopts the code of the account template with
// SETCODEFROM (0xa7). It returns nothing: a creation that adopts code must not return
// code of its own.
const adoptSource = `
	push %s
	push 0
	sstore

	push %s
	#bytes 0xa7
	push @adopted
	jumpi
	push 0
	push 0
	revert

adopted:
	stop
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

// templateInitcode deploys the account code without a key: the template whose code
// accounts adopt.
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
func deployInitcode(publicKey common.Hash) ([]byte, error) {
	runtime, err := accountRuntimeCode()
	if err != nil {
		return nil, err
	}

	return withConstructor("the account constructor", fmt.Sprintf(deployKeySource, publicKey.Hex()), runtime)
}

// adoptInitcode deploys an account that adopts the template's code (EIP-8298).
func adoptInitcode(publicKey common.Hash, template common.Address) ([]byte, error) {
	return compile("the adopting account constructor", fmt.Sprintf(adoptSource, publicKey.Hex(), template.Hex()))
}

// migrateCalldata is the calldata of an EOA's call to itself while delegated to the
// migrator.
func migrateCalldata(publicKey common.Hash, template common.Address) []byte {
	data := make([]byte, 0, 64)
	data = append(data, publicKey[:]...)

	return append(data, common.BytesToHash(template.Bytes()).Bytes()...)
}
