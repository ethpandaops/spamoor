package frametxlean

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

func TestContractsCompile(t *testing.T) {
	runtime, err := accountRuntimeCode()
	if err != nil {
		t.Fatal(err)
	}

	// The public mempool refuses a sender whose validation code could change, and the
	// template must stay a valid delegate target: no SETSELFDELEGATE, and no EOF or
	// delegation prefix.
	if bytes.IndexByte(runtime, 0xa7) >= 0 || runtime[0] == 0xef {
		t.Fatalf("account code %x is not a valid delegate target", runtime)
	}

	for _, op := range []byte{0xaa, 0xb0, 0xb3, 0xb4, 0x54} {
		if bytes.IndexByte(runtime, op) < 0 {
			t.Errorf("account code lacks instruction 0x%02x", op)
		}
	}

	// Account code must not use dropped TXPARAM_SIG_HASH (0x08).
	if bytes.Contains(runtime, []byte{0x60, 0x08, 0xb0}) {
		t.Fatalf("account code still queries removed TXPARAM_SIG_HASH (0x08)")
	}

	var publicKey [leansphincs.PublicKeySize]byte
	for i := range publicKey {
		publicKey[i] = byte(i + 1)
	}

	slot0, slot1 := keySlots(publicKey)
	template := common.HexToAddress("0x00000000000000000000000000000000000a11ce")

	deploy, err := deployInitcode(publicKey)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(deploy, slot0[:]) || !bytes.Contains(deploy, slot1[:]) || !bytes.HasSuffix(deploy, runtime) {
		t.Fatalf("deploy initcode %x does not store both key slots and return the account code", deploy)
	}

	initcodeDeleg, err := initcodeAccountInitcode(publicKey, template)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(initcodeDeleg, slot0[:]) || !bytes.Contains(initcodeDeleg, slot1[:]) || !bytes.HasSuffix(initcodeDeleg, []byte{0xa7}) {
		t.Fatalf("initcode-delegate constructor %x must store both key slots and terminate with SETSELFDELEGATE (0xa7)", initcodeDeleg)
	}

	if _, err := templateInitcode(); err != nil {
		t.Fatal(err)
	}

	migrator, err := migratorInitcode()
	if err != nil {
		t.Fatal(err)
	}

	// Per EIP-7851 (EIPs#12853, 3e077bf4), SETSELFDELEGATE (0xa7) terminates the call
	// frame like RETURN without pushing a stack value, so the migrator runtime must end
	// directly on 0xa7.
	if !bytes.HasSuffix(migrator, []byte{0xa7}) {
		t.Fatalf("migrator code %x must terminate with SETSELFDELEGATE (0xa7)", migrator)
	}

	data := migrateCalldata(publicKey, template)
	if len(data) != 96 || !bytes.Equal(data[:32], slot0[:]) || !bytes.Equal(data[32:64], slot1[:]) || !bytes.Equal(data[76:96], template[:]) {
		t.Fatalf("migrate calldata %x", data)
	}

	delegation := ecdsaDisabledDelegation(template)
	if len(delegation) != 23 || !bytes.Equal(delegation[:3], []byte{0xef, 0x01, 0x01}) || !bytes.Equal(delegation[3:], template[:]) {
		t.Fatalf("unexpected EIP-7851 delegation indicator %x", delegation)
	}
}
