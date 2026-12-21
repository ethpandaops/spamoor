package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// Tests for the max_fee budget, proof elision/pricing in the signature hash, and
// EIP-8250's single-use pricing exemption.

// feeListLength returns the number of fields in an encoded payload's fee list.
func feeListLength(t *testing.T, tx *FrameTx) int {
	t.Helper()

	var buf bytes.Buffer
	if err := tx.EncodePayload(&buf); err != nil {
		t.Fatalf("failed encoding: %v", err)
	}

	var env frameEnvelope
	if err := rlp.DecodeBytes(buf.Bytes(), &env); err != nil {
		t.Fatalf("failed decoding envelope: %v", err)
	}

	content, _, err := rlp.SplitList(env.Fees)
	if err != nil {
		t.Fatalf("fee field is not a list: %v", err)
	}

	count, err := rlp.CountValues(content)
	if err != nil {
		t.Fatalf("failed counting fee fields: %v", err)
	}

	return count
}

// TestFrameFeeBudgetRoundTrip checks that the 2-field fee budget encodes as specified
// and round-trips through both binary and JSON preserving hash and sig hash.
func TestFrameFeeBudgetRoundTrip(t *testing.T) {
	key := mustKey(t)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	tx := buildTransferTx(t, sender)
	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if got := feeListLength(t, tx); got != 2 {
		t.Fatalf("fee list has %d fields, want 2", got)
	}

	if tx.Fees.MaxFee == nil || tx.Fees.MaxFee.IsZero() {
		t.Fatal("signing did not derive max_fee")
	}

	if err := tx.ValidatePayload(); err != nil {
		t.Fatalf("rejected: %v", err)
	}

	sent := NewTx(tx)

	encoded, err := sent.MarshalBinary()
	if err != nil {
		t.Fatalf("failed encoding: %v", err)
	}

	decoded, err := DecodeTx(encoded)
	if err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	back, _ := decoded.Inner().(*FrameTx)
	if decoded.Hash() != sent.Hash() || sigHash(t, back) != sigHash(t, tx) {
		t.Fatal("hash or sig hash changed across binary round-trip")
	}

	asJSON, err := sent.MarshalJSON()
	if err != nil {
		t.Fatalf("failed JSON encoding: %v", err)
	}

	if !bytes.Contains(asJSON, []byte(`"maxFee"`)) {
		t.Fatalf("JSON missing maxFee: %s", asJSON)
	}

	fromJSON, err := UnmarshalJSONTx(asJSON)
	if err != nil {
		t.Fatalf("failed JSON decoding: %v", err)
	}

	if fromJSON.Hash() != sent.Hash() {
		t.Fatal("hash changed across JSON")
	}
}

// TestFrameSigHashCommitsToProofLength checks that a PROOF frame's proof bytes are
// elided to their length: rewriting proof bytes keeps the hash, changing length does not.
func TestFrameSigHashCommitsToProofLength(t *testing.T) {
	sender := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	tx := buildTransferTx(t, sender)

	base := sigHash(t, tx)

	tx.Frames[0].Data[Secp256k1ClaimLength] ^= 0x02
	if sigHash(t, tx) != base {
		t.Fatal("rewriting proof bytes changed the signature hash")
	}

	tx.Frames[0].Data = append(tx.Frames[0].Data, 0x03)
	if sigHash(t, tx) == base {
		t.Fatal("changing proof length did not change the signature hash")
	}
}

// TestFrameElidedProofPricing checks that proof bytes in a PROOF frame are priced at
// the flat all-non-zero rate while the variable-length claim uses weighted calldata pricing.
func TestFrameElidedProofPricing(t *testing.T) {
	sender := crypto.PubkeyToAddress(mustKey(t).PublicKey)
	zeros := make([]byte, 10)
	verifier := common.HexToAddress("0xc0de")
	keyHash := common.HexToHash("0x01")
	zeroMsg := common.Hash{}

	baseTx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{SelfVerifyFrame(FrameLimits{Execution: 5_000})})
	without := baseTx.IntrinsicGas()

	withProof := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			ProofFrame(verifier, keyHash[:], zeroMsg[:], zeros, 5_000),
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
		})

	claim := withProof.Frames[0].Data[:Secp256k1ClaimLength]
	want := uint64(FrameTxPerFrameCost) + StandardTokenCost*(weightedTokens(claim)+floorTokens(zeros))

	if got := withProof.IntrinsicGas() - without; got != want {
		t.Fatalf("proof frame cost = %d, want %d", got, want)
	}
}

// TestFrameDerivedMaxFeeCoversSigning checks that the budget derived before signing
// still covers the signed transaction, and that signing does not change it.
func TestFrameDerivedMaxFeeCoversSigning(t *testing.T) {
	key := mustKey(t)
	tx := buildTransferTx(t, crypto.PubkeyToAddress(key.PublicKey))
	tx.BlobHashes = nil

	before := sigHash(t, tx)

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if sigHash(t, tx) != before {
		t.Fatal("signing changed the signature hash")
	}

	required := new(big.Int).Mul(new(big.Int).SetUint64(tx.MaxGas()), tx.Fees.GasFeeCap.ToBig())
	if tx.GetMaxFee().Cmp(required) != 0 {
		t.Fatalf("max fee = %s, want MaxGas at the fee cap %s", tx.GetMaxFee(), required)
	}

	// GetGasFeeCap reports the budget per gas, so the engine's Cost covers max_fee.
	cost := NewTx(tx).Cost()
	cost.Sub(cost, NewTx(tx).Value())

	if cost.Cmp(tx.GetMaxFee()) < 0 {
		t.Fatalf("cost %s below max fee %s", cost, tx.GetMaxFee())
	}
}

// TestFrameMaxCost checks the fee budget's collection rule: the worst-case base fee
// charge plus the tip, capped by what remains of max_fee.
func TestFrameMaxCost(t *testing.T) {
	tx := buildTransferTx(t, testTarget)
	maxGas := new(big.Int).SetUint64(tx.MaxGas())
	gas := func(perGas int64) *big.Int { return new(big.Int).Mul(maxGas, big.NewInt(perGas)) }

	tx.Fees.MaxFee = uint256.MustFromBig(gas(10))
	tx.Fees.GasTipCap = uint256.NewInt(2)

	for _, tc := range []struct {
		baseFee int64
		want    *big.Int
	}{
		{5, gas(7)},  // full tip fits
		{9, gas(10)}, // tip clipped to the remaining budget
		{10, gas(10)},
		{11, nil}, // below the required max fee
	} {
		got := tx.MaxCost(big.NewInt(tc.baseFee), nil)
		if (got == nil) != (tc.want == nil) || (got != nil && got.Cmp(tc.want) != 0) {
			t.Fatalf("base fee %d: max cost %v, want %v", tc.baseFee, got, tc.want)
		}
	}
}

// TestFrameSingleUseNonceSeqUnpriced checks EIPs#12534: the single-use sequence is not
// priced as transaction data, while the keys still are.
func TestFrameSingleUseNonceSeqUnpriced(t *testing.T) {
	key := mustKey(t)
	sequential := signedKeyedTx(t, key, keys(7), 0)
	singleUse := signedKeyedTx(t, key, keys(7), MaxNonceSeq)

	if got := singleUse.extensionCalldataFor(singleUse.Extensions); !bytes.Equal(got, []byte{0xc1, 0x07}) {
		t.Fatalf("single-use nonce calldata = %x, want rlp([7])", got)
	}

	// rlp(0) = 0x80 is one non-zero byte.
	if got, want := singleUse.IntrinsicGas(), sequential.IntrinsicGas()-StandardTokenCost*4; got != want {
		t.Fatalf("single-use intrinsic gas = %d, want %d", got, want)
	}
}

func sigHash(t *testing.T, tx *FrameTx) common.Hash {
	t.Helper()

	hash, err := tx.SigHash()
	if err != nil {
		t.Fatalf("failed computing the signature hash: %v", err)
	}

	return hash
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	return key
}

// TestFrameMaxFeeBelowRequired checks that a budget below the worst-case base fee
// charge is refused at that base fee: there is nothing for APPROVE to collect.
func TestFrameMaxFeeBelowRequired(t *testing.T) {
	key := mustKey(t)
	tx := buildTransferTx(t, crypto.PubkeyToAddress(key.PublicKey))

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	// The budget was derived at a 20 gwei cap, so it covers exactly that base fee.
	if tx.MaxCost(big.NewInt(20e9), nil) == nil {
		t.Fatal("max_fee at the required max fee was refused")
	}

	if cost := tx.MaxCost(big.NewInt(20e9+1), nil); cost != nil {
		t.Fatalf("max_fee below the required max fee collects %s", cost)
	}
}

// TestFrameMixedProofShapes checks that a key signing both an explicit-msg proof and a
// sig-hash proof verifies cleanly, and that signing a sig-hash proof succeeds even when
// another party's explicit-msg proof is still unsigned (unordered signing, EIPs#12848).
func TestFrameMixedProofShapes(t *testing.T) {
	key := mustKey(t)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	senderKey := common.BytesToHash(sender.Bytes())
	explicitMsg := common.HexToHash("0x42")

	explicit, err := ProtocolProofFrame(Secp256k1Verifier, senderKey[:], explicitMsg[:])
	if err != nil {
		t.Fatal(err)
	}

	tx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			explicit,
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
		})

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if err := tx.VerifyProofs(); err != nil {
		t.Fatalf("mixed proofs do not verify: %v", err)
	}

	// Another party's explicit-msg proof still unsigned: because proof bytes are elided
	// from the canonical signature hash, signing the sig-hash proof first works and
	// stays valid after the other party signs later.
	otherKey := mustKey(t)
	otherAddr := crypto.PubkeyToAddress(otherKey.PublicKey)
	otherKeyHash := common.BytesToHash(otherAddr.Bytes())

	pending, err := ProtocolProofFrame(Secp256k1Verifier, otherKeyHash[:], explicitMsg[:])
	if err != nil {
		t.Fatal(err)
	}

	other := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			pending,
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
		})

	if err := other.SignProof(0, key); err != nil {
		t.Fatalf("signing sig-hash proof before another party's explicit-msg proof failed: %v", err)
	}

	if err := other.SignProof(1, otherKey); err != nil {
		t.Fatalf("signing second party's explicit-msg proof failed: %v", err)
	}

	if err := other.VerifyProofs(); err != nil {
		t.Fatalf("unordered multi-party proofs do not verify: %v", err)
	}
}

// TestFrameFeeListShapes checks that the decoder accepts only the 2-field fee budget
// list and refuses any other length.
func TestFrameFeeListShapes(t *testing.T) {
	for count, wantOK := range map[int]bool{1: false, 2: true, 3: false, 4: false} {
		fields := make([]*uint256.Int, count)
		for i := range fields {
			fields[i] = uint256.NewInt(uint64(i + 1))
		}

		raw, err := rlp.EncodeToBytes(fields)
		if err != nil {
			t.Fatalf("failed encoding: %v", err)
		}

		tx := &FrameTx{}
		err = tx.decodeFees(raw)

		if (err == nil) != wantOK {
			t.Errorf("%d-field fee list: err=%v, wantOK=%v", count, err, wantOK)
		}
	}
}
