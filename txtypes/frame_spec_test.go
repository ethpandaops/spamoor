package txtypes

import (
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// Tests for EIP-8141 reserved empty nonce_keys encoding, EIP-7906's ASSERT
// batch rules, EIP-8272's verification gas, and static validation rules.

// TestFrameEmptyNonceKeysRoundTrip checks that the reserved empty nonce_keys field
// round-trips cleanly through binary and JSON encoding.
func TestFrameEmptyNonceKeysRoundTrip(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	tx := NewFrameTx(testChainID, sender, 7, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{Secp256k1ProofFrame(sender), SelfVerifyFrame(FrameLimits{Execution: 5_000})})
	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if len(tx.NonceKeys) != 0 {
		t.Fatalf("built keys %v", tx.NonceKeys)
	}

	encoded, err := NewTx(tx).MarshalBinary()
	if err != nil {
		t.Fatalf("failed encoding: %v", err)
	}

	decoded, err := DecodeTx(encoded)
	if err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	back, _ := decoded.Inner().(*FrameTx)
	if len(back.NonceKeys) != 0 {
		t.Fatalf("decoded keys=%v, want empty", back.NonceKeys)
	}

	if decoded.Hash() != NewTx(tx).Hash() {
		t.Fatal("hash changed across encoding")
	}

	asJSON, err := NewTx(tx).MarshalJSON()
	if err != nil {
		t.Fatalf("failed JSON encoding: %v", err)
	}

	fromJSON, err := UnmarshalJSONTx(asJSON)
	if err != nil {
		t.Fatalf("failed JSON decoding: %v", err)
	}

	if fromJSON.Hash() != NewTx(tx).Hash() {
		t.Fatal("hash changed across JSON")
	}
}

// TestFrameGasOverflowRejected checks that frame limits overflowing 64 bits are
// rejected and that the gas helpers saturate rather than report a small wrapped total.
func TestFrameGasOverflowRejected(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	build := func(frames ...*Frame) *FrameTx {
		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	for name, tx := range map[string]*FrameTx{
		"one frame wraps": build(
			SelfVerifyFrame(FrameLimits{Execution: math.MaxUint64, State: 2}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 21_000})),
		"the total wraps": build(
			SelfVerifyFrame(FrameLimits{Execution: 1 << 63}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 1 << 63})),
		"intrinsic plus execution wraps": build(
			SelfVerifyFrame(FrameLimits{Execution: math.MaxUint64 - 100}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 0})),
	} {
		t.Run(name, func(t *testing.T) {
			if err := tx.ValidatePayload(); err == nil {
				t.Fatal("overflowing frame gas was accepted")
			}

			if tx.ExecutionGas() <= TxMaxGasLimit {
				t.Fatalf("ExecutionGas wrapped to %d", tx.ExecutionGas())
			}

			if tx.MaxGas() <= TxMaxGasLimit {
				t.Fatalf("MaxGas wrapped to %d", tx.MaxGas())
			}
		})
	}
}

// TestFrameAssertBatchRules checks EIP-7906's rule that the atomic batch flag is valid
// neither on an ASSERT frame nor on the frame directly before one.
func TestFrameAssertBatchRules(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	assertions := common.HexToAddress("0xeeee000000000000000000000000000000000006")

	build := func(frames ...*Frame) *FrameTx {
		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	verify := func() *Frame { return SelfVerifyFrame(FrameLimits{Execution: 5_000}) }
	userOp := func() *Frame { return UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000}) }
	assert := func() *Frame { return AssertFrame(assertions, nil, FrameLimits{Execution: 20_000}) }

	for name, tc := range map[string]struct {
		tx    *FrameTx
		valid bool
	}{
		"batch closed before the suffix": {build(verify(), userOp().WithAtomicBatch(), userOp(), assert()), true},
		"batch into an assert frame":     {build(verify(), userOp().WithAtomicBatch(), assert(), assert()), false},
		"batched assert frame":           {build(verify(), userOp(), assert().WithAtomicBatch(), assert()), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.tx.ValidatePayload()
			if tc.valid && err != nil {
				t.Fatalf("rejected: %v", err)
			}

			if !tc.valid && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// TestFrameP256Verification checks that VerifyProofs verifies P256 proof frames, not
// just their encoding.
func TestFrameP256Verification(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	p256Key, err := generateP256Key()
	if err != nil {
		t.Fatalf("failed generating P256 key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	p256Frame, err := ProtocolProofFrame(P256Verifier, common.Hash{1}, common.Hash{})
	if err != nil {
		t.Fatalf("failed building P256 proof frame: %v", err)
	}

	tx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			p256Frame,
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
		})

	if err := tx.SignProofP256(1, p256Key); err != nil {
		t.Fatalf("failed signing P256 proof: %v", err)
	}

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if err := tx.VerifyProofs(); err != nil {
		t.Fatalf("valid proofs rejected: %v", err)
	}

	// A flipped signature byte keeps the key and signer consistent but no longer
	// verifies, which only a real P256VERIFY notices.
	tampered := tx.CopyTx().(*FrameTx)
	tampered.Frames[1].Data[ProofClaimLength+5] ^= 0x01

	if err := tampered.VerifyProofs(); err == nil {
		t.Fatal("a tampered P256 proof verified")
	}

	// A point off the curve, with a key derived from it so the key match passes.
	offCurve := tx.CopyTx().(*FrameTx)
	proof := offCurve.Frames[1].Data[ProofClaimLength:]
	clear(proof[64:128])
	proof[95] = 1
	proof[127] = 1
	offCurveKey := common.BytesToHash(P256Signer(uint256.NewInt(1).ToBig(), uint256.NewInt(1).ToBig()).Bytes())
	copy(offCurve.Frames[1].Data[:32], offCurveKey[:])

	if err := offCurve.VerifyProofs(); err == nil {
		t.Fatal("a public key off the curve verified")
	}
}

// TestRecentRootVerifyGasFitsCap checks that a full recent root frame still leaves room
// for the account validation inside MaxVerifyGas now that it counts.
func TestRecentRootVerifyGasFitsCap(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	references := make([]*RecentRootReference, 0, MaxRecentRootReferences)
	for i := 0; i < MaxRecentRootReferences; i++ {
		references = append(references, &RecentRootReference{Slot: uint64(i + 1)})
	}

	// Sixteen cold tuples cost 3119 + 16*2396 = 41455 by the bytecode.
	budget := RecentRootVerifyGas(MaxRecentRootReferences)
	if budget < 41_455 || budget > 45_000 {
		t.Fatalf("budget for sixteen tuples = %d", budget)
	}

	tx := NewFrameTx(testChainID, sender, 0, FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			RecentRootVerifyFrame(references, budget),
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000}),
		})

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	if err := tx.ValidateMempoolPrefix(); err != nil {
		t.Fatalf("a full recent root frame does not fit the cap: %v", err)
	}
}
