package frametxlean

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/scenarios/frametx"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

// testScenario returns a scenario with two prepared accounts and no chain behind it.
func testScenario(t *testing.T, shapes string) *Scenario {
	t.Helper()

	s := &Scenario{options: ScenarioDefaultOptions, logger: logrus.NewEntry(logrus.New())}

	var err error
	if s.shapes, err = frametx.ParseShapes(shapes); err != nil {
		t.Fatal(err)
	}

	for i := range 2 {
		ownerKey, err := crypto.ToECDSA(crypto.Keccak256([]byte{byte(i)}))
		if err != nil {
			t.Fatal(err)
		}

		acct := newAccount(s.logger, spamoor.NewWallet(ownerKey, crypto.PubkeyToAddress(ownerKey.PublicKey)))
		if err := acct.deriveKey(); err != nil {
			t.Fatal(err)
		}

		acct.address = common.BytesToAddress([]byte{0xac, byte(i)})
		acct.wallet = spamoor.NewWallet(ownerKey, acct.address)
		acct.wallet.SetChainId(big.NewInt(7))

		s.accounts = append(s.accounts, acct)
	}

	return s
}

// TestBuildTx builds every default shape from a post-quantum account and checks that
// the transaction is valid, mempool-legal and proven by the account's 40-byte key.
func TestBuildTx(t *testing.T) {
	s := testScenario(t, "all")
	acct := s.accounts[0]
	wantPK := acct.publicKey()
	wantZeroMsg := make([]byte, txtypes.LeanSphincsMessageLength)

	for txIdx := range uint64(12) {
		shape, err := s.buildShapeFor(txIdx, acct)
		if err != nil {
			t.Fatal(err)
		}

		tx, err := s.buildTx(acct, shape.Frames, big.NewInt(20e9), big.NewInt(2e9))
		if err != nil {
			t.Fatalf("%s: %v", shape.Name, err)
		}

		frameTx, ok := tx.Inner().(*txtypes.FrameTx)
		if !ok {
			t.Fatalf("%s: not a frame transaction", shape.Name)
		}

		if frameTx.Sender != acct.address || frameTx.NonceSeq != txIdx {
			t.Fatalf("%s: sender %s nonce %d", shape.Name, frameTx.Sender, frameTx.NonceSeq)
		}

		if len(frameTx.Frames) != len(shape.ExpectedStatus) {
			t.Fatalf("%s: %d frames, %d expected statuses", shape.Name, len(frameTx.Frames), len(shape.ExpectedStatus))
		}

		proof := frameTx.Frames[0]
		key, msg, proofBytes, ok := proof.ProofClaim()

		if !ok || proof.Flags != 0 || *proof.Target != txtypes.LeanSphincsVerifier ||
			!bytes.Equal(key, wantPK[:]) || !bytes.Equal(msg, wantZeroMsg) ||
			len(proofBytes) != txtypes.LeanSphincsProofLength ||
			len(proof.Data) != txtypes.LeanSphincsClaimLength+txtypes.LeanSphincsProofLength ||
			proof.Limits.Execution != txtypes.ProtocolVerifierEntryGas+txtypes.LeanSphincsVerifierGas {
			t.Fatalf("%s: frame 0 is not the account's 160-bit leanSPHINCS proof over the 40-byte signature hash", shape.Name)
		}

		if len(frameTx.NonceKeys) != 0 {
			t.Fatalf("%s: expected empty nonce_keys, got %d", shape.Name, len(frameTx.NonceKeys))
		}

		// Round-trip through binary encoding to verify the 7-field EIP-8141 payload.
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatalf("%s: marshal binary: %v", shape.Name, err)
		}

		decoded, err := txtypes.DecodeTx(raw)
		if err != nil {
			t.Fatalf("%s: decode binary: %v", shape.Name, err)
		}

		if decoded.Hash() != tx.Hash() {
			t.Fatalf("%s: decoded hash %s != %s", shape.Name, decoded.Hash(), tx.Hash())
		}

		// Under EIPs#12973, the 6,772-byte signature is priced at 48 gas/byte and the
		// 82-byte claim at 64 gas/byte.
		minProofFloor := txtypes.SignatureFloorGasPerByte*uint64(txtypes.LeanSphincsProofLength) +
			txtypes.FloorGasPerByte*uint64(txtypes.LeanSphincsClaimLength)
		if gas := frameTx.MaxGas(); gas < minProofFloor {
			t.Fatalf("%s: max gas %d is below the signature floor %d", shape.Name, gas, minProofFloor)
		}
	}
}

func TestAccountModeRejectsAdopt(t *testing.T) {
	s := &Scenario{
		options: ScenarioDefaultOptions,
		logger:  logrus.NewEntry(logrus.New()),
	}
	s.options.AccountMode = "adopt"

	err := s.Init(&scenario.Options{})
	if err == nil || !strings.Contains(err.Error(), "want deploy, migrate or initcode") {
		t.Fatalf("expected Init to reject dropped adopt mode, got: %v", err)
	}
}

func TestExpectedAccountCode(t *testing.T) {
	template := common.HexToAddress("0x00000000000000000000000000000000000a11ce")
	runtime, err := accountRuntimeCode()
	if err != nil {
		t.Fatal(err)
	}

	sDeploy := &Scenario{options: ScenarioOptions{AccountMode: AccountModeDeploy}, template: template}
	gotDeploy, err := sDeploy.expectedAccountCode()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(gotDeploy, runtime) {
		t.Fatalf("deploy mode expected runtime code, got %x", gotDeploy)
	}

	wantDelegation := append([]byte{0xef, 0x01, 0x01}, template.Bytes()...)

	for _, mode := range []string{AccountModeMigrate, AccountModeInitcode} {
		s := &Scenario{options: ScenarioOptions{AccountMode: mode}, template: template}
		got, err := s.expectedAccountCode()
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, wantDelegation) {
			t.Fatalf("%s mode expected EIP-7851 indicator %x, got %x", mode, wantDelegation, got)
		}
	}
}
