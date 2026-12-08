package frametxfuzz

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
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

	// proof-with-flags must keep the sender's signature valid so only the flag check rejects it.
	t.Run("proof-with-flags-signature-verifies", func(t *testing.T) {
		tx := validFrameTx(0)
		if err := findViolation("proof-with-flags").apply(tx); err != nil {
			t.Fatal(err)
		}

		signTestTx(t, tx, testKey)

		if err := tx.VerifyProofs(); err != nil {
			t.Fatalf("proof-with-flags broke proof verification: %v", err)
		}

		if err := tx.ValidatePayload(); err == nil {
			t.Fatal("proof-with-flags passed ValidatePayload")
		}
	})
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

	// The baseline carries one secp256k1 sender signature and no P256 entry.
	for name, wantApplicable := range map[string]bool{
		"high-s-signature":               true,
		"p256-signature-does-not-verify": false,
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
