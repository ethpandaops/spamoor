package txtypes

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
)

// Builders for the frame shapes EIP-8141 defines. They encode the mode and flag
// combinations the public mempool recognizes, so callers describe intent rather than
// bit patterns.

// SelfVerifyFrame builds a VERIFY frame that approves both execution and payment for
// the sender. It is the single-frame validation prefix used by self-relayed
// transactions.
func SelfVerifyFrame(limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeVerify,
		Flags:  ApproveExecutionAndPayment,
		Target: nil,
		Limits: limits,
		Value:  new(uint256.Int),
	}
}

// OnlyVerifyFrame builds a VERIFY frame that approves execution but not payment,
// leaving payment to a following pay frame.
func OnlyVerifyFrame(limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeVerify,
		Flags:  ApproveExecution,
		Target: nil,
		Limits: limits,
		Value:  new(uint256.Int),
	}
}

// PayFrame builds a VERIFY frame in which a paymaster approves payment.
func PayFrame(paymaster common.Address, data []byte, limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeVerify,
		Flags:  ApprovePayment,
		Target: &paymaster,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// ExpiryFrame builds a VERIFY frame calling the expiry verifier predeploy, which
// reverts once the deadline has passed. It may only be the first frame, and nodes drop
// the transaction from the mempool once the deadline is in the past.
func ExpiryFrame(deadline uint64, executionGas uint64) *Frame {
	data := make([]byte, ExpiryDataLength)
	binary.BigEndian.PutUint64(data, deadline)

	target := ExpiryVerifier

	return &Frame{
		Mode:   FrameModeVerify,
		Flags:  ApproveNone,
		Target: &target,
		Limits: FrameLimits{Execution: executionGas},
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// RecentRootVerifyFrame builds an EIP-8272 recent root verifier frame: a VERIFY frame
// calling the recent root contract with the packed references, which reverts unless
// every one is a root its source committed within the usable window.
//
// In a public-mempool transaction it sits directly after the optional expiry frame and
// before everything else, and its execution budget counts toward the MaxVerifyGas cap.
func RecentRootVerifyFrame(references []*RecentRootReference, executionGas uint64) *Frame {
	target := RecentRootAddress

	return &Frame{
		Mode:   FrameModeVerify,
		Flags:  ApproveNone,
		Target: &target,
		Limits: FrameLimits{Execution: executionGas},
		Value:  new(uint256.Int),
		Data:   RecentRootVerifyData(references),
	}
}

// RecentRootVerifyGas returns an execution budget for a recent root verifier frame
// checking count references.
//
// It is priced from the EIP's bytecode: the cold target access at frame entry, a short
// prologue, then per tuple a cold SLOAD, two keccaks and a CALLDATACOPY (2396 gas when
// the slot is cold). The budget counts toward MaxVerifyGas, so the headroom is small;
// sixteen tuples fit under 44k.
func RecentRootVerifyGas(count int) uint64 {
	const (
		entryGas    = 3_000 + 107 + 12 + 281
		perTupleGas = 2_396 + 104
	)

	return entryGas + uint64(count)*perTupleGas
}

// UserOpFrame builds a SENDER frame: the user operation, executed with tx.sender as
// the caller. A nil target resolves to the sender itself.
func UserOpFrame(target *common.Address, value *uint256.Int, data []byte, limits FrameLimits) *Frame {
	if value == nil {
		value = new(uint256.Int)
	}

	return &Frame{
		Mode:   FrameModeSender,
		Flags:  ApproveNone,
		Target: copyAddressPtr(target),
		Limits: limits,
		Value:  value,
		Data:   data,
	}
}

// DeployFrame builds a DEFAULT frame that deploys the sender's account code, typically
// by calling a deterministic factory. It must be the first frame.
func DeployFrame(factory common.Address, data []byte, limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeDefault,
		Flags:  ApproveNone,
		Target: &factory,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// AssertFrame builds an EIP-7906 ASSERT frame.
//
// Not to be confused with PostOpFrame: that is a DEFAULT frame a paymaster uses to
// settle up, this is a STATICCALL-semantics assertion that may not APPROVE and whose
// failure reverts the whole execution body. ASSERT frames must be a trailing suffix of
// the frame list and may not take part in an atomic batch.
func AssertFrame(target common.Address, data []byte, limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeAssert,
		Flags:  ApproveNone,
		Target: &target,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// PostOpFrame builds a DEFAULT frame that runs after the user operations, used by
// paymasters for settlement.
func PostOpFrame(target common.Address, data []byte, limits FrameLimits) *Frame {
	return &Frame{
		Mode:   FrameModeDefault,
		Flags:  ApproveNone,
		Target: &target,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// WithAtomicBatch marks the frame as batched with the frames that follow it. All
// frames in a batch succeed or all of them revert.
func (f *Frame) WithAtomicBatch() *Frame {
	f.Flags |= AtomicBatchFlag

	return f
}

// SetDelegateFrame builds a SENDER frame targeting tx.sender with EIP-8141's
// default-code set-delegate calldata: SetDelegateSelector (0xca5eb5e1) || delegate
// (20 bytes, 24 bytes total). An account without code executes this to write an
// EIP-7851 ECDSA-disabled delegation indicator (0xef0101 || delegate).
func SetDelegateFrame(delegate common.Address, limits FrameLimits) *Frame {
	data := make([]byte, 0, SetDelegateDataLength)
	data = append(data, SetDelegateSelector[:]...)
	data = append(data, delegate.Bytes()...)

	return &Frame{
		Mode:   FrameModeSender,
		Flags:  ApproveNone,
		Target: nil,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// SetKeyFrame builds a SENDER frame targeting tx.sender with EIP-8141's default-code
// set-key calldata (EIPs#12975): SetKeySelector (0x327ef592) || verifier (20 bytes) ||
// key (32..64 bytes). An account on the default code executes this to store a verifier
// and key at KeySlot and transition to 0xef0101 || DefaultAccount.
func SetKeyFrame(verifier common.Address, key []byte, limits FrameLimits) *Frame {
	data := make([]byte, 0, len(SetKeySelector)+common.AddressLength+len(key))
	data = append(data, SetKeySelector[:]...)
	data = append(data, verifier.Bytes()...)
	data = append(data, key...)

	return &Frame{
		Mode:   FrameModeSender,
		Flags:  ApproveNone,
		Target: nil,
		Limits: limits,
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// DefaultCodeVerifyLimits returns a validation frame budget sized for an account with
// no deployed code.
//
// Under EIP-8141 PROOF frames the default code draws only warm account access (plus
// storage reads for a keyed account), while EIP-8151 cold ecRecover costs 5,900 gas;
// 25,000 covers all of them with headroom while staying well within MaxVerifyGas. State
// gas is only needed when the sender account does not exist yet, in which case APPROVE
// charges for creating it.
func DefaultCodeVerifyLimits(senderExists bool) FrameLimits {
	limits := FrameLimits{Execution: 25_000}

	if !senderExists {
		limits.State = StateBytesPerNewAccount * CostPerStateByte
	}

	return limits
}

// NewFrameTx assembles a base EIP-8141 frame transaction from its parts, filling in
// the zero values the encoder requires.
//
// It builds the base EIP-8141 transaction (with reserved empty nonce_keys), which
// round-trips identically through DecodeTx. Use NewFrameTxWithExtensions (or
// WithNonceKeys) for a chain running EIP-8250 keyed nonces.
func NewFrameTx(chainID *uint256.Int, sender common.Address, nonce uint64, fees FrameFees, frames []*Frame) *FrameTx {
	return NewFrameTxWithExtensions(0, chainID, sender, nonce, fees, frames)
}

// NewFrameTxWithExtensions assembles a frame transaction with the chosen protocol extensions.
func NewFrameTxWithExtensions(extensions FrameExtensions, chainID *uint256.Int, sender common.Address, nonce uint64, fees FrameFees, frames []*Frame) *FrameTx {
	if fees.GasTipCap == nil {
		fees.GasTipCap = new(uint256.Int)
	}

	if fees.GasFeeCap == nil {
		fees.GasFeeCap = new(uint256.Int)
	}

	if fees.BlobFeeCap == nil {
		fees.BlobFeeCap = new(uint256.Int)
	}

	if chainID == nil {
		chainID = new(uint256.Int)
	}

	for _, frame := range frames {
		if frame.Value == nil {
			frame.Value = new(uint256.Int)
		}
	}

	tx := &FrameTx{
		ChainID:    chainID,
		NonceSeq:   nonce,
		Sender:     sender,
		Frames:     frames,
		Fees:       fees,
		Extensions: extensions,
	}

	return tx.WithLegacyNonce()
}
