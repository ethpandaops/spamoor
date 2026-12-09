package frametxlean

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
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

	publicKey := common.HexToHash("0x1122334455667788990011223344556677889900112233445566778899001122")
	template := common.HexToAddress("0x00000000000000000000000000000000000a11ce")

	deploy, err := deployInitcode(publicKey)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(deploy, publicKey[:]) || !bytes.HasSuffix(deploy, runtime) {
		t.Fatalf("deploy initcode %x does not store the key and return the account code", deploy)
	}

	if _, err := templateInitcode(); err != nil {
		t.Fatal(err)
	}

	migrator, err := migratorInitcode()
	if err != nil {
		t.Fatal(err)
	}

	if bytes.IndexByte(migrator, 0xa7) < 0 {
		t.Fatalf("migrator code %x lacks SETSELFDELEGATE", migrator)
	}

	if data := migrateCalldata(publicKey, template); len(data) != 64 || !bytes.Equal(data[44:], template[:]) {
		t.Fatalf("migrate calldata %x", data)
	}

	delegation := ecdsaDisabledDelegation(template)
	if len(delegation) != 23 || !bytes.Equal(delegation[:3], []byte{0xef, 0x01, 0x01}) || !bytes.Equal(delegation[3:], template[:]) {
		t.Fatalf("unexpected EIP-7851 delegation indicator %x", delegation)
	}
}
