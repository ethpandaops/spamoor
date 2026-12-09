package frametxfuzz

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

// BurnerWalletName is the wallet deliberately invalid transactions are fired from. They
// are never mined, so they consume no nonce and one wallet can send them indefinitely.
const BurnerWalletName = "frametx-fuzz-burner"

// violation is a deliberate corruption of a well-formed transaction.
//
// Structural violations are applied before signing so the signature covers them, or every
// case would fail on the signature rather than on the thing being exercised. Byte-level
// corruption is applied to the encoded transaction.
type violation struct {
	name string

	// alwaysInvalid marks a mutation that is invalid regardless of chain state, so
	// acceptance is a genuine finding rather than an expected outcome.
	alwaysInvalid bool

	// skipWhenChainHas skips this violation when the target chain actually supports
	// the named extensions (even if --envelope pinned a smaller set).
	skipWhenChainHas txtypes.FrameExtensions

	// apply corrupts the transaction before it is signed.
	apply func(tx *txtypes.FrameTx) error

	// corrupt corrupts the encoded bytes after signing.
	corrupt func(raw []byte) []byte

	// rewrite re-encodes a signed transaction after altering something the signature
	// does not cover, such as a signature's own bytes.
	rewrite func(tx *txtypes.Transaction, raw []byte) []byte
}

// violations is the catalog a recipe draws from. Each is expected to be refused; the
// ones marked alwaysInvalid are refused by the payload format itself rather than by
// chain state or by mempool policy.
var violations = []violation{
	{
		// A VERIFY frame that approves nothing leaves the transaction without a
		// validation prefix, so no frame ever sets the payer.
		name:          "no-payment-approval",
		alwaysInvalid: false,
		apply: func(tx *txtypes.FrameTx) error {
			for _, frame := range tx.Frames {
				if frame.Mode == txtypes.FrameModeVerify {
					frame.Flags &^= txtypes.ApproveScopeMask
				}
			}

			return nil
		},
	},
	{
		// Approving execution commits the sender's account, so only the sender may be
		// the target of a frame that does it.
		name:          "approve-execution-for-foreign-target",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			foreign := common.HexToAddress("0x00000000000000000000000000000000deadbeef")

			for _, frame := range tx.Frames {
				if frame.Flags&txtypes.ApproveExecution != 0 {
					frame.Target = &foreign

					return nil
				}
			}

			return errViolationNotApplicable
		},
	},
	{
		// No frame in the validation prefix may be batched.
		name:          "batched-prefix-frame",
		alwaysInvalid: false,
		apply: func(tx *txtypes.FrameTx) error {
			idx := tx.ProofCount()
			if idx >= len(tx.Frames) {
				return errViolationNotApplicable
			}

			tx.Frames[idx].Flags |= txtypes.AtomicBatchFlag

			return nil
		},
	},
	{
		name:          "truncated",
		alwaysInvalid: true,
		corrupt: func(raw []byte) []byte {
			if len(raw) < 8 {
				return raw
			}

			return raw[:len(raw)-4]
		},
	},
	{
		name:          "corrupt-rlp",
		alwaysInvalid: true,
		corrupt: func(raw []byte) []byte {
			corrupted := append([]byte{}, raw...)
			corrupted[len(corrupted)/2] ^= 0xff

			return corrupted
		},
	},
	{
		name:          "too-many-frames",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			for len(tx.Frames) <= txtypes.MaxFrames {
				tx.Frames = append(tx.Frames, txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 1_000}))
			}

			return nil
		},
	},
	{
		name:          "value-outside-sender",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.PostOpFrame(tx.Sender, nil, txtypes.FrameLimits{Execution: 21_000})
			frame.Value = uint256.NewInt(1)
			tx.Frames = append(tx.Frames, frame)

			return nil
		},
	},
	{
		name:          "reserved-mode",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 21_000})
			frame.Mode = txtypes.FrameModeDepVerify + 1
			tx.Frames = append(tx.Frames, frame)

			return nil
		},
	},
	{
		name:          "reserved-flags",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 21_000})
			frame.Flags = txtypes.FrameFlagsMask + 1
			tx.Frames = append(tx.Frames, frame)

			return nil
		},
	},
	{
		name:          "batch-on-last-frame",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames[len(tx.Frames)-1].WithAtomicBatch()

			return nil
		},
	},
	{
		// The expiry frame's placement is a mempool rule rather than a payload
		// constraint: such a transaction is refused for propagation but is perfectly
		// valid inside a block.
		name:          "expiry-not-first",
		alwaysInvalid: false,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames = append(tx.Frames, txtypes.ExpiryFrame(1<<40, 5_000))

			return nil
		},
	},
	{
		// Also mempool policy: a VERIFY frame after the prefix could invalidate the
		// whole transaction on revert, which the public mempool refuses to carry, but
		// nothing in the payload format forbids it.
		name:          "verify-after-prefix",
		alwaysInvalid: false,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames = append(tx.Frames, txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: 5_000}))

			return nil
		},
	},
	{
		name:          "assert-not-suffix",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames = append(tx.Frames,
				txtypes.AssertFrame(txtypes.ExpiryVerifier, expiryData(1<<40), txtypes.FrameLimits{Execution: 5_000}),
				txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 21_000}),
			)

			return nil
		},
	},
	{
		// The atomic batch flag is only valid with DEFAULT and SENDER, and an ASSERT
		// failure reverts the whole body anyway.
		name:          "assert-batched",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames = append(tx.Frames,
				txtypes.AssertFrame(txtypes.ExpiryVerifier, expiryData(1<<40), txtypes.FrameLimits{Execution: 5_000}).WithAtomicBatch(),
				txtypes.AssertFrame(txtypes.ExpiryVerifier, expiryData(1<<40), txtypes.FrameLimits{Execution: 5_000}),
			)

			return nil
		},
	},
	{
		// Nor may the frame directly before an ASSERT frame batch into it.
		name:          "batch-into-assert",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames[len(tx.Frames)-1].WithAtomicBatch()
			tx.Frames = append(tx.Frames,
				txtypes.AssertFrame(txtypes.ExpiryVerifier, expiryData(1<<40), txtypes.FrameLimits{Execution: 5_000}))

			return nil
		},
	},
	{
		name:          "prefix-over-verify-gas",
		alwaysInvalid: false, // mempool policy, not block validity
		apply: func(tx *txtypes.FrameTx) error {
			idx := tx.ProofCount()
			if idx >= len(tx.Frames) {
				return errViolationNotApplicable
			}

			tx.Frames[idx].Limits.Execution = txtypes.MaxVerifyGas + 1

			return nil
		},
	},
	{
		// A recent root verifier frame counts toward the verification gas cap like every
		// other prefix frame, so one that alone fills the cap pushes the prefix over it.
		// Still mempool policy: the frame itself executes normally.
		name:          "recent-root-frame-over-verify-gas",
		alwaysInvalid: false,
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.RecentRootVerifyFrame([]*txtypes.RecentRootReference{{}}, txtypes.MaxVerifyGas)
			insertAfterProofs(tx, frame)

			return nil
		},
	},
	{
		name:          "too-many-nonce-keys",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			if !tx.HasKeyedNonces() {
				return errViolationNotApplicable
			}

			keys := make([]*uint256.Int, 0, txtypes.MaxNonceKeys+1)
			for i := 0; i <= txtypes.MaxNonceKeys; i++ {
				keys = append(keys, uint256.NewInt(uint64(i)+1))
			}

			tx.NonceKeys = keys

			return nil
		},
	},
	{
		name:          "unsorted-nonce-keys",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			if !tx.HasKeyedNonces() {
				return errViolationNotApplicable
			}

			tx.NonceKeys = []*uint256.Int{uint256.NewInt(9), uint256.NewInt(7)}

			return nil
		},
	},
	{
		// Base EIP-8141 reserves nonce_keys as an empty list. Skip when the chain runs
		// EIP-8250 (even if --envelope base is pinned), where non-empty keys are valid.
		name:             "non-empty-nonce-keys",
		alwaysInvalid:    true,
		skipWhenChainHas: txtypes.FrameExtKeyedNonces,
		apply: func(tx *txtypes.FrameTx) error {
			if tx.HasKeyedNonces() {
				return errViolationNotApplicable
			}

			tx.NonceKeys = []*uint256.Int{uint256.NewInt(1)}

			return nil
		},
	},
	{
		// The single-use sequence needs a non-empty key set (and base EIP-8141 requires
		// nonce < 2^64-1).
		name:          "single-use-without-keys",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.NonceKeys = nil
			tx.NonceSeq = txtypes.MaxNonceSeq

			return nil
		},
	},
	{
		// Seventeen tuples: the recent root contract reverts, and a reverting VERIFY
		// frame invalidates the transaction. Without EIP-8272 the frame runs the
		// default code with no approval scope, which reverts as well. The payload
		// itself is well-formed, so this is refused by execution rather than by format.
		name: "recent-root-frame-too-many-tuples",
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.RecentRootVerifyFrame(nil, txtypes.RecentRootVerifyGas(txtypes.MaxRecentRootReferences+1))
			frame.Data = make([]byte, (txtypes.MaxRecentRootReferences+1)*txtypes.RecentRootTupleBytes)
			insertAfterProofs(tx, frame)

			return nil
		},
	},
	{
		// One byte past a whole tuple, which the contract refuses before reading any.
		name: "recent-root-frame-misaligned-data",
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.RecentRootVerifyFrame(nil, txtypes.RecentRootVerifyGas(1))
			frame.Data = make([]byte, txtypes.RecentRootTupleBytes+1)
			insertAfterProofs(tx, frame)

			return nil
		},
	},
	{
		// A well-shaped recent root frame placed after account validation. The frame
		// executes normally in a block, but the public mempool only recognizes it
		// directly behind the optional expiry frame.
		name: "recent-root-frame-after-validation",
		apply: func(tx *txtypes.FrameTx) error {
			prefixLen := tx.ValidationPrefixLength()
			if prefixLen == 0 {
				return errViolationNotApplicable
			}

			frame := txtypes.RecentRootVerifyFrame([]*txtypes.RecentRootReference{{}}, txtypes.RecentRootVerifyGas(1))

			frames := make([]*txtypes.Frame, 0, len(tx.Frames)+1)
			frames = append(frames, tx.Frames[:prefixLen]...)
			frames = append(frames, frame)
			frames = append(frames, tx.Frames[prefixLen:]...)
			tx.Frames = frames

			return nil
		},
	},
	{
		// PROOF frames must form a leading prefix of the frame list.
		name:          "proof-after-non-proof",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			tx.Frames = append(tx.Frames, txtypes.Secp256k1ProofFrame(common.HexToAddress("0xdead")))

			return nil
		},
	},
	{
		// PROOF frames must set zero flags (EIPs#12848 removed bit 3, PROOF_COMMIT_FLAG).
		// Inserting a leading proof with an explicit non-zero msg and flag 0x8 catches
		// clients still honoring PROOF_COMMIT_FLAG (which already rejected 0x8 on a
		// msg == 0 sig-hash proof), while keeping all proofs validly signed.
		name:          "proof-with-flags",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			return insertFlaggedExplicitProof(tx, 0x8)
		},
	},
	{
		// PROOF frames must also reject bit 4 (0x10, reserved / removed read flag).
		name:          "proof-with-read-flag",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			return insertFlaggedExplicitProof(tx, 0x10)
		},
	},
	{
		// Every PROOF frame must carry a non-zero claim key.
		name:          "zero-key-proof",
		alwaysInvalid: true,
		apply: func(tx *txtypes.FrameTx) error {
			frame := txtypes.ProofFrame(
				txtypes.Secp256k1Verifier,
				common.Hash{},
				common.HexToHash("0x01"),
				bytes.Repeat([]byte{0x11}, txtypes.Secp256k1ProofLength),
				txtypes.ProtocolVerifierEntryGas+txtypes.Secp256k1VerifierGas,
			)
			tx.Frames = append([]*txtypes.Frame{frame}, tx.Frames...)

			return nil
		},
	},
	{
		// Pre-EIPs#12852 6-field payload omitting nonce_keys: every conformant client
		// must reject it at RLP decode, catching clients still accepting the legacy
		// 6-field layout.
		name:          "legacy-six-field-payload",
		alwaysInvalid: true,
		rewrite:       stripNonceKeysField,
	},
	{
		// Flipping s to its high form keeps the signature recoverable but
		// non-canonical, which the protocol excludes so that each signature has
		// exactly one valid encoding.
		name:          "high-s-signature",
		alwaysInvalid: true,
		rewrite:       flipSignatureS,
	},
	{
		// A P256 proof whose public key is left intact but whose signature no longer
		// verifies. The distinction matters: a proof with a corrupted key fails the
		// key-match check before verifying the ECDSA signature.
		name:          "p256-signature-does-not-verify",
		alwaysInvalid: true,
		rewrite:       corruptP256Signature,
	},
}

// insertFlaggedExplicitProof appends a leading secp256k1 PROOF frame over an explicit
// non-zero message with the given non-zero flags. Signing later signs both the sender's
// sig-hash proof and this explicit-msg proof, so only the flag check rejects the tx.
func insertFlaggedExplicitProof(tx *txtypes.FrameTx, flags uint8) error {
	if tx.Sender == (common.Address{}) || len(tx.Frames) >= txtypes.MaxFrames {
		return errViolationNotApplicable
	}

	frame, err := txtypes.ProtocolProofFrame(
		txtypes.Secp256k1Verifier,
		common.BytesToHash(tx.Sender.Bytes()),
		common.HexToHash("0x01"),
	)
	if err != nil {
		return err
	}

	frame.Flags = flags
	insertAfterProofs(tx, frame)

	return nil
}

// insertAfterProofs inserts frame directly after the leading PROOF frames.
func insertAfterProofs(tx *txtypes.FrameTx, frame *txtypes.Frame) {
	idx := tx.ProofCount()
	frames := make([]*txtypes.Frame, 0, len(tx.Frames)+1)
	frames = append(frames, tx.Frames[:idx]...)
	frames = append(frames, frame)
	frames = append(frames, tx.Frames[idx:]...)
	tx.Frames = frames
}

// errViolationNotApplicable reports that a mutation cannot be expressed for this
// transaction or active extension set, so the transaction is skipped rather than sent wrong.
var errViolationNotApplicable = fmt.Errorf("violation not applicable to this transaction")

// violationNames lists the catalog for the draw and for help text.
func violationNames() []string {
	names := make([]string, len(violations))
	for i := range violations {
		names[i] = violations[i].name
	}

	return names
}

// findViolation returns a violation by name.
func findViolation(name string) *violation {
	for i := range violations {
		if violations[i].name == name {
			return &violations[i]
		}
	}

	return nil
}

// mutateSigned applies the violation's post-signing mutations to the encoded transaction.
// It reports false when a mutation left the bytes unchanged, which is how a rewrite says
// the transaction has nothing it can alter (a P256 corruption on a transaction without a
// P256 entry, a high-s flip without a secp256k1 signature). Sending those would report a
// valid transaction as an accepted violation.
func (v *violation) mutateSigned(tx *txtypes.Transaction, raw []byte) ([]byte, bool) {
	if v.rewrite == nil && v.corrupt == nil {
		return raw, true
	}

	mutated := raw

	if v.rewrite != nil {
		mutated = v.rewrite(tx, mutated)
	}

	if v.corrupt != nil {
		mutated = v.corrupt(mutated)
	}

	return mutated, !bytes.Equal(mutated, raw)
}

// sendInvalid submits a transaction carrying a deliberate violation, out of pool: the
// RPC's accept or reject is the whole result. What happened is recorded, not judged.
func (s *Scenario) sendInvalid(ctx context.Context, client *spamoor.Client, result *build) error {
	violator := findViolation(result.recipe.Invalid)
	if violator == nil {
		return fmt.Errorf("unknown violation %q", result.recipe.Invalid)
	}

	// The nonce comes from the chain, since an invalid transaction never lands and the
	// pool's sequence would run away from the account's. A keyed nonce is not the
	// account's and keeps the sequence the ledger chose.
	if result.tx.UsesLegacyNonce() {
		nonce, err := client.GetPendingNonceAt(ctx, result.sender.GetAddress())
		if err != nil {
			return err
		}

		result.tx.NonceSeq = nonce
	}

	if violator.skipWhenChainHas != 0 && s.env != nil && s.env.chainExtensions.Has(violator.skipWhenChainHas) {
		return nil
	}

	if violator.apply != nil {
		if err := violator.apply(result.tx); err != nil {
			if errors.Is(err, errViolationNotApplicable) {
				return nil
			}

			return err
		}
	}

	tx, err := result.sender.SignFrameTx(result.tx)
	if err != nil {
		return err
	}

	if result.p256 != nil {
		if signed, ok := tx.Inner().(*txtypes.FrameTx); ok {
			if idx := p256ProofIndex(signed); idx >= 0 {
				if err := signed.SignProofP256(idx, result.p256); err != nil {
					return err
				}

				tx = txtypes.NewTx(signed)
			}
		}
	}

	raw, err := tx.MarshalNetwork()
	if err != nil {
		return err
	}

	raw, applicable := violator.mutateSigned(tx, raw)
	if !applicable {
		return nil
	}

	if err := client.SendRawTransaction(ctx, raw); err != nil {
		s.coverage.refusedOne(result.recipe, err.Error())
		s.coverage.invalidSubmitted(result.recipe, false)

		return nil
	}

	s.coverage.invalidSubmitted(result.recipe, true)

	return nil
}

// flipSignatureS rewrites the first secp256k1 PROOF frame's s value to its high form,
// which keeps the signature recoverable but non-canonical.
func flipSignatureS(tx *txtypes.Transaction, raw []byte) []byte {
	frameTx, ok := tx.Inner().(*txtypes.FrameTx)
	if !ok {
		return raw
	}

	for _, frame := range frameTx.Frames {
		_, _, proof, ok := frame.ProofClaim()
		if !ok || frame.Target == nil || *frame.Target != txtypes.Secp256k1Verifier || len(proof) != txtypes.Secp256k1ProofLength {
			continue
		}

		original := common.CopyBytes(proof)

		order := new(big.Int).SetBytes(common.FromHex("0xfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141"))
		s := new(big.Int).SetBytes(original[33:65])
		high := new(big.Int).Sub(order, s)

		high.FillBytes(proof[33:65])

		mutated, err := tx.MarshalNetwork()
		copy(proof, original)

		if err != nil {
			return raw
		}

		return mutated
	}

	return raw
}

// corruptP256Signature flips a bit of a P256 PROOF frame's r value, leaving the public
// key in place so the proof still matches the claim key.
func corruptP256Signature(tx *txtypes.Transaction, raw []byte) []byte {
	frameTx, ok := tx.Inner().(*txtypes.FrameTx)
	if !ok {
		return raw
	}

	for _, frame := range frameTx.Frames {
		_, _, proof, ok := frame.ProofClaim()
		if !ok || frame.Target == nil || *frame.Target != txtypes.P256Verifier || len(proof) != txtypes.P256ProofLength {
			continue
		}

		original := common.CopyBytes(proof)
		proof[31] ^= 0x01

		mutated, err := tx.MarshalNetwork()
		copy(proof, original)

		if err != nil {
			return raw
		}

		return mutated
	}

	return raw
}

// stripNonceKeysField rewrites a canonical 7-field frame transaction payload (or its
// EIP-7594 sidecar wrapper) into the legacy pre-EIPs#12852 6-field payload by omitting
// the nonce_keys element at index 1.
func stripNonceKeysField(_ *txtypes.Transaction, raw []byte) []byte {
	if len(raw) <= 1 || raw[0] != txtypes.FrameTxType {
		return raw
	}

	firstElem, _, err := rlp.SplitList(raw[1:])
	if err != nil {
		return raw
	}

	firstKind, _, _, err := rlp.Split(firstElem)
	if err != nil {
		return raw
	}

	// EIP-7594 sidecar wrapper: [tx_body, version, blobs, commitments, proofs].
	if firstKind == rlp.List {
		var wrapper []rlp.RawValue
		if err := rlp.DecodeBytes(raw[1:], &wrapper); err != nil || len(wrapper) != 5 {
			return raw
		}

		stripped, ok := stripSecondRLPField(wrapper[0])
		if !ok {
			return raw
		}

		wrapper[0] = stripped

		encoded, err := rlp.EncodeToBytes(wrapper)
		if err != nil {
			return raw
		}

		return append([]byte{txtypes.FrameTxType}, encoded...)
	}

	stripped, ok := stripSecondRLPField(raw[1:])
	if !ok {
		return raw
	}

	return append([]byte{txtypes.FrameTxType}, stripped...)
}

// stripSecondRLPField removes element 1 (nonce_keys) from a 7-field RLP list.
func stripSecondRLPField(payload []byte) ([]byte, bool) {
	var fields []rlp.RawValue
	if err := rlp.DecodeBytes(payload, &fields); err != nil || len(fields) != 7 {
		return nil, false
	}

	six := append(append([]rlp.RawValue{}, fields[0]), fields[2:]...)

	encoded, err := rlp.EncodeToBytes(six)
	if err != nil {
		return nil, false
	}

	return encoded, true
}
