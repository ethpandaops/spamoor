package txtypes

import (
	"fmt"
	"math/big"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
)

// FrameSpecies classifies a frame for public mempool validation.
type FrameSpecies string

// Frame species recognized by the public mempool rules.
const (
	SpeciesSelfVerify   FrameSpecies = "self_verify"   // VERIFY, flags 0x3
	SpeciesOnlyVerify   FrameSpecies = "only_verify"   // VERIFY, flags 0x2
	SpeciesPay          FrameSpecies = "pay"           // VERIFY, flags 0x1
	SpeciesExpiryVerify FrameSpecies = "expiry_verify" // VERIFY, flags 0x0, target EXPIRY_VERIFIER
	SpeciesDeploy       FrameSpecies = "deploy"        // DEFAULT, flags 0x0
	SpeciesUserOp       FrameSpecies = "user_op"       // SENDER
	SpeciesPostOp       FrameSpecies = "post_op"       // DEFAULT with flags
	SpeciesAssert       FrameSpecies = "assert"        // ASSERT (EIP-7906)
	SpeciesProof        FrameSpecies = "proof"         // PROOF (EIP-8141, PROOF frame revision)
	SpeciesDepVerify    FrameSpecies = "dep_verify"    // DEP_VERIFY (EIP-8288)
	SpeciesOther        FrameSpecies = "other"

	// SpeciesRecentRootVerify is EIP-8272's canonical frame: VERIFY, flags 0x0, target
	// RECENT_ROOT_ADDRESS, whole tuples as data.
	SpeciesRecentRootVerify FrameSpecies = "recent_root_verify"
)

// Species classifies the frame for mempool prefix matching.
func (f *Frame) Species(sender common.Address) FrameSpecies {
	switch f.Mode {
	case FrameModeVerify:
		if f.IsExpiryVerifier() {
			return SpeciesExpiryVerify
		}

		if f.IsRecentRootVerifier() {
			return SpeciesRecentRootVerify
		}

		switch f.Flags {
		case ApproveExecutionAndPayment:
			return SpeciesSelfVerify
		case ApproveExecution:
			return SpeciesOnlyVerify
		case ApprovePayment:
			return SpeciesPay
		}

		return SpeciesOther

	case FrameModeDefault:
		if f.Flags == 0 {
			return SpeciesDeploy
		}

		return SpeciesPostOp

	case FrameModeSender:
		return SpeciesUserOp

	case FrameModeAssert:
		return SpeciesAssert

	case FrameModeProof:
		return SpeciesProof
	case FrameModeDepVerify:
		return SpeciesDepVerify
	}

	return SpeciesOther
}

// ValidatePayload checks the constraints that are decidable from the transaction
// fields alone under tx.Extensions, mirroring the static assertions in EIP-8141.
func (tx *FrameTx) ValidatePayload() error {
	return tx.ValidatePayloadFor(tx.Extensions)
}

// ValidatePayloadFor checks the static payload constraints under the given protocol
// extensions. Use this to validate a decoded transaction against a specific chain
// fork (for example, passing 0 to reject non-empty nonce_keys on a base EIP-8141
// chain even though generic DecodeTx inferred FrameExtKeyedNonces from the wire).
func (tx *FrameTx) ValidatePayloadFor(ext FrameExtensions) error {
	if len(tx.Frames) == 0 || len(tx.Frames) > MaxFrames {
		return fmt.Errorf("%w: frame count %d must be between 1 and %d", ErrInvalidFrameTx, len(tx.Frames), MaxFrames)
	}

	for i, hash := range tx.BlobHashes {
		if hash[0] != VersionedHashVersionKZG {
			return fmt.Errorf("%w: blob hash %d has wrong version byte 0x%02x", ErrInvalidFrameTx, i, hash[0])
		}
	}

	if err := tx.validateNonceFor(ext); err != nil {
		return err
	}

	if err := tx.validateFees(); err != nil {
		return err
	}

	if err := tx.validateExpiryFrames(); err != nil {
		return err
	}

	if err := tx.validateProofFrames(); err != nil {
		return err
	}

	return tx.validateFramesFor(ext)
}

// validateFees checks that the fee fields on the wire fit in 128 bits.
func (tx *FrameTx) validateFees() error {
	if tx.Fees.MaxFee != nil && tx.Fees.MaxFee.BitLen() > 128 {
		return fmt.Errorf("%w: max_fee does not fit in 128 bits", ErrInvalidFrameTx)
	}

	if tx.Fees.GasTipCap != nil && tx.Fees.GasTipCap.BitLen() > 128 {
		return fmt.Errorf("%w: max_priority_fee_per_gas does not fit in 128 bits", ErrInvalidFrameTx)
	}

	return nil
}

// validateExpiryFrames checks the expiry verifier frame's own validity rules. A
// transaction may carry at most one, and it must carry nothing but the deadline.
func (tx *FrameTx) validateExpiryFrames() error {
	seen := false

	for i, frame := range tx.Frames {
		if !frame.IsExpiryVerifier() {
			continue
		}

		if seen {
			return fmt.Errorf("%w: more than one expiry verifier frame", ErrInvalidFrameTx)
		}

		seen = true

		if frame.Flags != 0 {
			return fmt.Errorf("%w: expiry verifier frame %d must have zero flags", ErrInvalidFrameTx, i)
		}

		if frame.Value != nil && !frame.Value.IsZero() {
			return fmt.Errorf("%w: expiry verifier frame %d must carry no value", ErrInvalidFrameTx, i)
		}

		if frame.Limits.State != 0 {
			return fmt.Errorf("%w: expiry verifier frame %d must budget no state gas", ErrInvalidFrameTx, i)
		}

		if len(frame.Data) != ExpiryDataLength {
			return fmt.Errorf("%w: expiry verifier frame %d data must be %d bytes, got %d",
				ErrInvalidFrameTx, i, ExpiryDataLength, len(frame.Data))
		}
	}

	return nil
}

// validateNonceFor checks the EIP-8141 and EIP-8250 nonce constraints under ext:
// without EIP-8250, nonce_keys must be empty and nonce must be strictly below 2^64-1;
// with EIP-8250, at most MaxNonceKeys strictly increasing keys are allowed, and the
// single-use sequence needs a non-empty key set.
func (tx *FrameTx) validateNonceFor(ext FrameExtensions) error {
	if len(tx.NonceKeys) == 0 && tx.NonceSeq == MaxNonceSeq {
		return fmt.Errorf("%w: nonce must be below 2^64-1 without nonce keys", ErrInvalidFrameTx)
	}

	if !ext.Has(FrameExtKeyedNonces) {
		if len(tx.NonceKeys) > 0 {
			return fmt.Errorf("%w: nonce keys must be empty without the EIP-8250 extension", ErrInvalidFrameTx)
		}

		return nil
	}

	if len(tx.NonceKeys) > MaxNonceKeys {
		return fmt.Errorf("%w: nonce key count %d exceeds %d", ErrInvalidFrameTx, len(tx.NonceKeys), MaxNonceKeys)
	}

	for i, key := range tx.NonceKeys {
		if key == nil {
			return fmt.Errorf("%w: nonce key %d is nil", ErrInvalidFrameTx, i)
		}

		if i > 0 && key.Cmp(tx.NonceKeys[i-1]) <= 0 {
			return fmt.Errorf("%w: nonce keys must be strictly increasing", ErrInvalidFrameTx)
		}
	}

	return nil
}

// validateCurveValues checks that r and s are canonical with a low s.
func validateCurveValues(index int, r, s, order *big.Int) error {
	if r.Sign() <= 0 || r.Cmp(order) >= 0 {
		return fmt.Errorf("%w: signature %d has a non-canonical r value", ErrInvalidFrameTx, index)
	}

	halfOrder := new(big.Int).Rsh(order, 1)
	if s.Sign() <= 0 || s.Cmp(halfOrder) > 0 {
		return fmt.Errorf("%w: signature %d has a non-canonical or high s value", ErrInvalidFrameTx, index)
	}

	return nil
}

// validateFramesFor checks per-frame constraints and the aggregate gas limits under ext.
func (tx *FrameTx) validateFramesFor(ext FrameExtensions) error {
	totalGas := uint64(0)

	for i, frame := range tx.Frames {
		if frame.Mode > FrameModeDepVerify {
			return fmt.Errorf("%w: frame %d has unknown mode %d", ErrInvalidFrameTx, i, frame.Mode)
		}

		if frame.IsDependency() {
			if err := tx.validateDependencyFrame(i, frame); err != nil {
				return err
			}
		}

		// A proof frame's flags are checked by validateProofFrames.
		if !frame.IsProof() && frame.Flags&^FrameFlagsMask != 0 {
			return fmt.Errorf("%w: frame %d sets reserved flag bits 0x%02x", ErrInvalidFrameTx, i, frame.Flags)
		}

		if frame.Mode != FrameModeSender && frame.Value != nil && !frame.Value.IsZero() {
			return fmt.Errorf("%w: frame %d carries value outside SENDER mode", ErrInvalidFrameTx, i)
		}

		frameGas, carry := bits.Add64(frame.Limits.Execution, frame.Limits.State, 0)
		if carry != 0 {
			return fmt.Errorf("%w: frame %d gas limits overflow 64 bits", ErrInvalidFrameTx, i)
		}

		totalGas, carry = bits.Add64(totalGas, frameGas, 0)
		if carry != 0 {
			return fmt.Errorf("%w: total frame gas overflows 64 bits", ErrInvalidFrameTx)
		}

		// Approving execution commits the sender's account, so only the sender may
		// be the target.
		if frame.Flags&ApproveExecution != 0 && frame.Target != nil && *frame.Target != tx.Sender {
			return fmt.Errorf("%w: frame %d approves execution for a foreign target", ErrInvalidFrameTx, i)
		}

		if frame.IsAtomicBatch() {
			// The flag is only valid with DEFAULT and SENDER, on the frame itself and
			// on the one it batches with (EIP-7906).
			if !batchable(frame.Mode) {
				return fmt.Errorf("%w: frame %d batches in mode %d", ErrInvalidFrameTx, i, frame.Mode)
			}

			if i+1 >= len(tx.Frames) {
				return fmt.Errorf("%w: frame %d batches but is the last frame", ErrInvalidFrameTx, i)
			}

			if next := tx.Frames[i+1].Mode; !batchable(next) {
				return fmt.Errorf("%w: frame %d batches with a mode %d frame", ErrInvalidFrameTx, i, next)
			}
		}

		inBatch := frame.IsAtomicBatch() || (i > 0 && tx.Frames[i-1].IsAtomicBatch())
		if inBatch && frame.ApprovalScope() != ApproveNone {
			return fmt.Errorf("%w: frame %d combines batching with an approval scope", ErrInvalidFrameTx, i)
		}
	}

	if err := tx.validateAssertSuffix(); err != nil {
		return err
	}

	if executionGas := tx.ExecutionGasFor(ext); executionGas > TxMaxGasLimit {
		return fmt.Errorf("%w: execution gas %d exceeds the per-transaction cap %d",
			ErrInvalidFrameTx, executionGas, TxMaxGasLimit)
	}

	if maxGas := tx.MaxGasFor(ext); maxGas > TxMaxTotalGasLimit {
		return fmt.Errorf("%w: total gas %d exceeds the per-transaction cap %d",
			ErrInvalidFrameTx, maxGas, uint64(TxMaxTotalGasLimit))
	}

	return nil
}

// batchable reports whether the atomic batch flag may sit on, or point at, a frame of
// the given mode.
func batchable(mode FrameMode) bool {
	return mode == FrameModeDefault || mode == FrameModeSender
}

// validateAssertSuffix checks EIP-7906's placement rule: once a frame has mode ASSERT,
// every later frame must too.
func (tx *FrameTx) validateAssertSuffix() error {
	seen := false

	for i, frame := range tx.Frames {
		switch {
		case frame.Mode == FrameModeAssert:
			seen = true
		case seen:
			return fmt.Errorf("%w: frame %d follows an ASSERT frame but is mode %d; ASSERT frames must be a trailing suffix",
				ErrInvalidFrameTx, i, frame.Mode)
		}
	}

	return nil
}

// AssertIndex returns the index of the first ASSERT frame, or -1 when the transaction
// has none.
func (tx *FrameTx) AssertIndex() int {
	for i, frame := range tx.Frames {
		if frame.Mode == FrameModeAssert {
			return i
		}
	}

	return -1
}

// ValidationPrefixLength returns the number of leading frames that make up the
// validation prefix: the shortest prefix whose successful execution sets the payer.
// It returns 0 when no frame in the transaction approves payment.
func (tx *FrameTx) ValidationPrefixLength() int {
	for i, frame := range tx.Frames {
		if frame.ApprovalScope()&ApprovePayment != 0 {
			return i + 1
		}
	}

	return 0
}

// ValidateMempoolPrefix checks the public mempool policy of EIP-8141, EIP-8272 and
// EIP-8288: the validation prefix, after the optional leading protocol verifier frames,
// must match one of the two recognized shapes, in which the sender approves execution
// and payment in one frame, and stay within the verification gas caps, and the
// transaction within the dependency limits. Proof frames must name a protocol verifier.
//
// Dependency frames run no code, so the prefix grammar skips them wherever they sit.
//
// A transaction failing this check may still be valid in a block; it just will not
// propagate through the public mempool.
func (tx *FrameTx) ValidateMempoolPrefix() error {
	prefixLen := tx.ValidationPrefixLength()
	if prefixLen == 0 {
		return fmt.Errorf("%w: no frame approves payment", ErrMempoolPolicy)
	}

	// The prefix frames the grammar is matched against, and what each of them is.
	indices := make([]int, 0, prefixLen)
	species := make([]FrameSpecies, 0, prefixLen)

	for i := 0; i < prefixLen; i++ {
		if tx.Frames[i].IsDependency() {
			continue
		}

		indices = append(indices, i)
		species = append(species, tx.Frames[i].Species(tx.Sender))
	}

	// The protocol verifier frames lead the frame list in a fixed order, an expiry
	// frame then a recent root frame, each at most once, and are skipped when the
	// prefix is matched against the recognized shapes.
	if err := tx.validateProtocolVerifierPlacement(); err != nil {
		return err
	}

	// Leading proof frames are skipped too; their budgets still count toward the caps.
	shape := species
	for len(shape) > 0 && shape[0] == SpeciesProof {
		shape = shape[1:]
	}

	if len(shape) > 0 && shape[0] == SpeciesExpiryVerify {
		shape = shape[1:]
	}

	if len(shape) > 0 && shape[0] == SpeciesRecentRootVerify {
		shape = shape[1:]
	}

	if !matchesRecognizedPrefix(shape) {
		return fmt.Errorf("%w: validation prefix %v is not a recognized shape", ErrMempoolPolicy, shape)
	}

	// A deploy frame leads what remains.
	deployIndex := indices[len(species)-len(shape)]

	for n, i := range indices {
		frame := tx.Frames[i]

		if frame.IsAtomicBatch() {
			return fmt.Errorf("%w: frame %d in the validation prefix is batched", ErrMempoolPolicy, i)
		}

		switch species[n] {
		case SpeciesProof:
			if _, ok := ProtocolVerifierName(frame.ResolvedTarget(tx.Sender)); !ok {
				return fmt.Errorf("%w: proof frame %d does not target a protocol verifier", ErrMempoolPolicy, i)
			}
		case SpeciesSelfVerify:
			if frame.Target != nil && *frame.Target != tx.Sender {
				return fmt.Errorf("%w: frame %d must verify the sender", ErrMempoolPolicy, i)
			}
		case SpeciesDeploy:
			if i != deployIndex {
				return fmt.Errorf("%w: deploy frame must lead the validation prefix", ErrMempoolPolicy)
			}
		}
	}

	// No VERIFY frame may follow the prefix: its revert would invalidate the whole
	// transaction after payment was already approved.
	for i := prefixLen; i < len(tx.Frames); i++ {
		if tx.Frames[i].Mode == FrameModeVerify {
			return fmt.Errorf("%w: frame %d is a VERIFY frame after the validation prefix", ErrMempoolPolicy, i)
		}
	}

	if err := tx.validatePrefixGas(prefixLen); err != nil {
		return err
	}

	return tx.validateDependencyLimits()
}

// validateProtocolVerifierPlacement checks where the protocol-defined verifier frames
// may sit for public mempool eligibility: an expiry frame only first, a recent root
// frame only directly after it or first, and no more than one of each. Positions are
// counted without the leading proof frames and the dependency frames, which the prefix
// grammar skips.
func (tx *FrameTx) validateProtocolVerifierPlacement() error {
	position := 0
	leadingExpiry := false
	recentRootSeen := false
	proofCount := tx.ProofCount()

	for i, frame := range tx.Frames {
		if i < proofCount || frame.IsDependency() {
			continue
		}

		if frame.IsExpiryVerifier() {
			if position != 0 {
				return fmt.Errorf("%w: expiry verifier frame must be the first frame after the proof frames", ErrMempoolPolicy)
			}

			leadingExpiry = true
		}

		if frame.IsRecentRootVerifier() {
			if recentRootSeen {
				return fmt.Errorf("%w: more than one recent root verifier frame", ErrMempoolPolicy)
			}

			recentRootSeen = true

			allowed := 0
			if leadingExpiry {
				allowed = 1
			}

			if position != allowed {
				return fmt.Errorf("%w: recent root verifier frame must directly follow the expiry frame or lead the frame list", ErrMempoolPolicy)
			}
		}

		position++
	}

	return nil
}

// validatePrefixGas checks the verification gas caps over the validation prefix. Every
// prefix frame that runs code counts, including leading PROOF frames and EIP-8272's
// recent root verifier frame; a dependency frame's budget is not verification work.
func (tx *FrameTx) validatePrefixGas(prefixLen int) error {
	executionGas := uint64(0)
	stateGas := uint64(0)

	for i := 0; i < prefixLen; i++ {
		if tx.Frames[i].IsDependency() {
			continue
		}

		executionGas = saturatingAdd(executionGas, tx.Frames[i].Limits.Execution)
		stateGas = saturatingAdd(stateGas, tx.Frames[i].Limits.State)
	}

	if executionGas > MaxVerifyGas {
		return fmt.Errorf("%w: validation prefix uses %d verification gas, cap is %d",
			ErrMempoolPolicy, executionGas, MaxVerifyGas)
	}

	if stateGas > MaxVerifyStateGas {
		return fmt.Errorf("%w: validation prefix budgets %d state gas, cap is %d",
			ErrMempoolPolicy, stateGas, MaxVerifyStateGas)
	}

	return nil
}

// recognizedPrefixes are the validation prefix shapes the public mempool accepts. A
// payer other than the sender is not among them.
var recognizedPrefixes = [][]FrameSpecies{
	{SpeciesSelfVerify},
	{SpeciesDeploy, SpeciesSelfVerify},
}

// matchesRecognizedPrefix reports whether shape is one of the recognized prefixes.
func matchesRecognizedPrefix(shape []FrameSpecies) bool {
	for _, candidate := range recognizedPrefixes {
		if len(candidate) != len(shape) {
			continue
		}

		match := true

		for i := range candidate {
			if candidate[i] != shape[i] {
				match = false

				break
			}
		}

		if match {
			return true
		}
	}

	return false
}
