package frametxfuzz

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/txtypes"
)

// testKey signs the transactions the negative tests build, and its address is their
// sender so the default sender entry resolves to it.
var testKey, _ = crypto.HexToECDSA("ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")

// testChainID is the chain the negative tests sign for.
var testChainID = big.NewInt(1)

// validFrameTx builds the well-formed transaction every violation starts from.
func validFrameTx(extensions txtypes.FrameExtensions) *txtypes.FrameTx {
	sender := crypto.PubkeyToAddress(testKey.PublicKey)

	return txtypes.NewFrameTxWithExtensions(extensions, uint256.NewInt(1), sender, 0,
		txtypes.FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*txtypes.Frame{
			txtypes.Secp256k1ProofFrame(sender),
			txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: 5_000}),
			txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 21_000}),
		},
	)
}

// signTestTx signs a transaction the way the scenario does, after any violation has been
// applied: a structural violation has to be covered by the signature, or every case would
// be refused for a bad signature instead of for the thing being tested.
func signTestTx(t *testing.T, tx *txtypes.FrameTx, key *ecdsa.PrivateKey) {
	t.Helper()

	if err := tx.SignPayload(testChainID, key); err != nil {
		t.Fatalf("could not sign the transaction: %v", err)
	}
}

// TestBaselineIsValid guards the premise of the whole negative tier: the transaction the
// violations start from must itself be acceptable, or every case would be "rejected" for
// the wrong reason.
func TestBaselineIsValid(t *testing.T) {
	for _, ext := range []txtypes.FrameExtensions{0, txtypes.FrameExtAll} {
		t.Run(ext.String(), func(t *testing.T) {
			tx := validFrameTx(ext)
			signTestTx(t, tx, testKey)

			if err := tx.ValidatePayload(); err != nil {
				t.Fatalf("the unmutated transaction is invalid: %v", err)
			}

			if err := tx.VerifyProofs(); err != nil {
				t.Fatalf("the unmutated transaction does not verify: %v", err)
			}

			if err := tx.ValidateMempoolPrefix(); err != nil {
				t.Fatalf("the unmutated transaction would not propagate: %v", err)
			}
		})
	}
}

// TestViolationsProduceInvalidTransactions checks that every structural violation actually
// produces something a correct node must refuse, across both base EIP-8141 and EIP-8250.
//
// This is the guard that keeps the fuzzer honest: a violation that quietly stops being
// invalid would have its acceptance reported as a client finding, which is worse than
// having no case at all.
func TestViolationsProduceInvalidTransactions(t *testing.T) {
	for _, ext := range []txtypes.FrameExtensions{0, txtypes.FrameExtAll} {
		t.Run(ext.String(), func(t *testing.T) {
			for i := range violations {
				violator := &violations[i]

				if violator.apply == nil {
					continue
				}

				t.Run(violator.name, func(t *testing.T) {
					tx := validFrameTx(ext)

					if err := violator.apply(tx); err != nil {
						if errors.Is(err, errViolationNotApplicable) {
							t.Skipf("not applicable to %s", ext)
						}

						t.Fatalf("violation failed to apply: %v", err)
					}

					signTestTx(t, tx, testKey)

					payloadErr := tx.ValidatePayload()
					mempoolErr := tx.ValidateMempoolPrefix()

					if violator.alwaysInvalid {
						if payloadErr == nil {
							t.Errorf("violation is marked as always invalid but the payload validates")
						}

						return
					}

					// The remaining violations are mempool policy rather than block validity, so
					// they must be refused for propagation without being malformed.
					if mempoolErr == nil {
						t.Errorf("violation is marked as a policy violation but the transaction would propagate")
					}
				})
			}
		})
	}

	// Pinning --envelope base on an EIP-8250 chain must skip non-empty-nonce-keys.
	if v := findViolation("non-empty-nonce-keys"); v == nil || !v.skipWhenChainHas.Has(txtypes.FrameExtKeyedNonces) {
		t.Fatal("non-empty-nonce-keys must skip when the chain supports EIP-8250")
	}

	// proof-with-flags (0x8) and proof-with-read-flag (0x10) must insert a leading proof
	// over an explicit non-zero msg while keeping all proofs validly signed and frame 0's
	// sig-hash proof clean, so clients honoring removed PROOF_COMMIT_FLAG are caught and
	// only the flag check rejects the transaction.
	for _, tc := range []struct {
		name      string
		wantFlags uint8
	}{
		{"proof-with-flags", 0x8},
		{"proof-with-read-flag", 0x10},
	} {
		t.Run(tc.name+"-explicit-msg-signature-verifies", func(t *testing.T) {
			violator := findViolation(tc.name)
			if violator == nil {
				t.Fatalf("missing violation %q", tc.name)
			}

			tx := validFrameTx(0)
			if err := violator.apply(tx); err != nil {
				t.Fatal(err)
			}

			if tx.ProofCount() != 2 {
				t.Fatalf("ProofCount = %d, want 2", tx.ProofCount())
			}

			if tx.Frames[0].Flags != 0 {
				t.Fatalf("frame 0 flags = 0x%x, want 0 (sender sig-hash proof must remain clean)", tx.Frames[0].Flags)
			}

			flagged := tx.Frames[1]
			if flagged.Flags != tc.wantFlags {
				t.Fatalf("flagged proof flags = 0x%x, want 0x%x", flagged.Flags, tc.wantFlags)
			}

			_, msg, _, ok := flagged.ProofClaim()
			if !ok || bytes.Equal(msg, make([]byte, len(msg))) {
				t.Fatalf("flagged proof must carry a non-zero explicit msg, got ok=%v msg=%x", ok, msg)
			}

			signTestTx(t, tx, testKey)

			if err := tx.VerifyProofs(); err != nil {
				t.Fatalf("%s broke proof verification: %v", tc.name, err)
			}

			if err := tx.ValidateMempoolPrefix(); err != nil {
				t.Fatalf("%s broke mempool prefix: %v", tc.name, err)
			}

			if err := tx.ValidatePayload(); err == nil {
				t.Fatalf("%s passed ValidatePayload", tc.name)
			}
		})
	}
}

// TestByteViolationsChangeTheEncoding checks that the byte-level cases actually alter the
// transaction, so a no-op corruption is not mistaken for a client accepting a malformed
// payload.
func TestByteViolationsChangeTheEncoding(t *testing.T) {
	raw := []byte{0x06, 0xf8, 0x40, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}

	for i := range violations {
		violator := &violations[i]

		if violator.corrupt == nil {
			continue
		}

		t.Run(violator.name, func(t *testing.T) {
			corrupted := violator.corrupt(raw)

			if string(corrupted) == string(raw) {
				t.Error("corruption left the encoding unchanged")
			}
		})
	}
}

// TestRewriteViolationsReportWhenNotApplicable checks that a signature rewrite with nothing
// to rewrite is reported as not applicable instead of sending the valid transaction as a
// violation, which would surface as "the chain accepted a transaction carrying the
// violation" against every client.
func TestRewriteViolationsReportWhenNotApplicable(t *testing.T) {
	frameTx := validFrameTx(txtypes.FrameExtAll)
	signTestTx(t, frameTx, testKey)

	tx := txtypes.NewTx(frameTx)

	raw, err := tx.MarshalNetwork()
	if err != nil {
		t.Fatalf("could not encode the transaction: %v", err)
	}

	// The baseline carries one secp256k1 sender proof.
	for name, wantApplicable := range map[string]bool{
		"legacy-six-field-payload": true,
		"high-s-signature":         true,
	} {
		t.Run(name, func(t *testing.T) {
			violator := findViolation(name)
			if violator == nil {
				t.Fatalf("unknown violation %q", name)
			}

			mutated, applicable := violator.mutateSigned(tx, raw)
			if applicable != wantApplicable {
				t.Fatalf("applicable = %v, want %v", applicable, wantApplicable)
			}

			if applicable && string(mutated) == string(raw) {
				t.Error("an applicable rewrite left the encoding unchanged")
			}
		})
	}

	// A transaction with no secp256k1 proof must report high-s-signature not applicable.
	t.Run("high-s-without-secp256k1-proof", func(t *testing.T) {
		noProof := validFrameTx(0)
		noProof.Frames = noProof.Frames[1:]
		noProofTx := txtypes.NewTx(noProof)

		noProofRaw, err := noProofTx.MarshalNetwork()
		if err != nil {
			t.Fatal(err)
		}

		violator := findViolation("high-s-signature")
		if _, applicable := violator.mutateSigned(noProofTx, noProofRaw); applicable {
			t.Fatal("high-s-signature reported applicable without a secp256k1 proof")
		}
	})
}

// TestAssertLastKeepsTheSuffix checks that frames appended after the body move in front
// of the ASSERT suffix, keeping their order.
func TestAssertLastKeepsTheSuffix(t *testing.T) {
	limits := txtypes.FrameLimits{Execution: 21_000}
	verify := txtypes.SelfVerifyFrame(limits)
	body := txtypes.UserOpFrame(nil, nil, nil, limits)
	post := txtypes.AssertFrame(txtypes.ExpiryVerifier, nil, limits)
	rideAlong1 := txtypes.UserOpFrame(nil, nil, nil, limits)
	rideAlong2 := txtypes.UserOpFrame(nil, nil, nil, limits)

	got := assertLast([]*txtypes.Frame{verify, body, post, rideAlong1, rideAlong2})
	want := []*txtypes.Frame{verify, body, rideAlong1, rideAlong2, post}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frame %d is out of place", i)
		}
	}
}

// TestLegacySixFieldPayloadViolation checks that legacy-six-field-payload strips
// nonce_keys to emit a pre-EIPs#12852 6-field RLP payload (both bare and sidecar-wrapped)
// that txtypes.DecodeTx rejects.
func TestLegacySixFieldPayloadViolation(t *testing.T) {
	violator := findViolation("legacy-six-field-payload")
	if violator == nil {
		t.Fatal("missing legacy-six-field-payload violation")
	}

	if !violator.alwaysInvalid {
		t.Fatal("legacy-six-field-payload must be marked alwaysInvalid")
	}

	for _, ext := range []txtypes.FrameExtensions{0, txtypes.FrameExtAll} {
		t.Run(ext.String(), func(t *testing.T) {
			frameTx := validFrameTx(ext)
			if ext.Has(txtypes.FrameExtKeyedNonces) {
				frameTx.WithNonceKeys([]*uint256.Int{uint256.NewInt(7)}, 1)
			}

			signTestTx(t, frameTx, testKey)

			tx := txtypes.NewTx(frameTx)

			raw, err := tx.MarshalNetwork()
			if err != nil {
				t.Fatalf("MarshalNetwork: %v", err)
			}

			mutated, applicable := violator.mutateSigned(tx, raw)
			if !applicable {
				t.Fatal("legacy-six-field-payload reported not applicable")
			}

			if len(mutated) <= 1 || mutated[0] != txtypes.FrameTxType {
				t.Fatalf("unexpected type byte: %x", mutated)
			}

			var origFields, sixFields []rlp.RawValue
			if err := rlp.DecodeBytes(raw[1:], &origFields); err != nil {
				t.Fatalf("decode original fields: %v", err)
			}

			if err := rlp.DecodeBytes(mutated[1:], &sixFields); err != nil {
				t.Fatalf("decode mutated fields: %v", err)
			}

			if len(sixFields) != 6 {
				t.Fatalf("mutated payload has %d fields, want 6", len(sixFields))
			}

			if string(sixFields[0]) != string(origFields[0]) || string(sixFields[1]) != string(origFields[2]) {
				t.Fatal("mutated payload did not preserve chain_id and nonce after dropping nonce_keys")
			}

			if _, err := txtypes.DecodeTx(mutated); err == nil {
				t.Fatal("txtypes.DecodeTx accepted legacy 6-field payload")
			}
		})
	}

	t.Run("sidecar-wrapper", func(t *testing.T) {
		frameTx := validFrameTx(0)
		frameTx.BlobHashes = []common.Hash{{txtypes.VersionedHashVersionKZG, 0x01}}
		frameTx.SetBlobSidecar(&txtypes.BlobSidecar{
			Version:     txtypes.FrameBlobSidecarVersion1,
			Blobs:       []kzg4844.Blob{{}},
			Commitments: []kzg4844.Commitment{{}},
			Proofs:      []kzg4844.Proof{{}},
		})
		signTestTx(t, frameTx, testKey)

		tx := txtypes.NewTx(frameTx)

		raw, err := tx.MarshalNetwork()
		if err != nil {
			t.Fatalf("MarshalNetwork: %v", err)
		}

		mutated, applicable := violator.mutateSigned(tx, raw)
		if !applicable {
			t.Fatal("legacy-six-field-payload reported not applicable for sidecar tx")
		}

		var wrapper []rlp.RawValue
		if err := rlp.DecodeBytes(mutated[1:], &wrapper); err != nil || len(wrapper) != 5 {
			t.Fatalf("sidecar wrapper malformed after mutation: len=%d err=%v", len(wrapper), err)
		}

		var sixFields []rlp.RawValue
		if err := rlp.DecodeBytes(wrapper[0], &sixFields); err != nil || len(sixFields) != 6 {
			t.Fatalf("inner sidecar tx has %d fields (err=%v), want 6", len(sixFields), err)
		}

		if _, err := txtypes.DecodeTx(mutated); err == nil {
			t.Fatal("txtypes.DecodeTx accepted sidecar-wrapped legacy 6-field payload")
		}
	})

	t.Run("non-frame-not-applicable", func(t *testing.T) {
		nonFrame := []byte{txtypes.DynamicFeeTxType, 0xc0}
		if _, applicable := violator.mutateSigned(nil, nonFrame); applicable {
			t.Fatal("legacy-six-field-payload reported applicable for non-frame tx")
		}
	})
}
