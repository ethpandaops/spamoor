package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// EIP-8141 frame transaction constants.
const (
	FrameTxType = 0x06

	FrameTxIntrinsicCost = 12000
	FrameTxPerFrameCost  = 475
	MaxFrames            = 64
	ExpiryDataLength     = 8

	// Public mempool limits.
	MaxVerifyGas      = 100_000
	MaxVerifyStateGas = 500_000

	// EIP-8250 keyed nonces.
	MaxNonceKeys = 16

	// EIP-8272 recent root verifier frames: each tuple in the frame's data is
	// source_id || uint64 slot || root, and a frame carries at most this many.
	MaxRecentRootReferences = 16
	RecentRootTupleBytes    = 72
)

// Constants defined by the EIPs frame transactions build on.
const (
	TxMaxGasLimit            = 16_777_216 // EIP-7825
	TxValueCost              = 6_000      // EIP-2780
	CostPerStateByte         = 1_530      // EIP-8037
	StateBytesPerNewAccount  = 120        // EIP-8037
	StateBytesPerStorageSet  = 64         // EIP-8037
	StandardTokenCost        = 4          // EIP-7976
	TotalCostFloorPerToken   = 16         // EIP-7976
	GasPerBlob               = 131_072    // EIP-4844
	VersionedHashVersionKZG  = 0x01       // EIP-4844
	FrameBlobSidecarVersion1 = 1          // EIP-7594 wrapper version
)

// Protocol-defined addresses.
var (
	// EntryPoint is the caller of DEFAULT and VERIFY mode frames.
	EntryPoint = common.HexToAddress("0x00000000000000000000000000000000000000aa")

	// ExpiryVerifier is the built-in deadline verifier predeploy.
	ExpiryVerifier = common.HexToAddress("0x81413f0cF12e9b6a49B1D0439E081c577D57FfFf")

	// NonceManager stores the non-zero keyed nonce sequences of EIP-8250.
	NonceManager = common.HexToAddress("0x8250968C12e01A19d6F667b9B2F3b3A4d0e51cB7")

	// RecentRootAddress stores the recent roots of EIP-8272.
	RecentRootAddress = common.HexToAddress("0x8272D9679689Ea2f307140CdF9002D27dC00Ffff")
)

// FrameMode is a frame's execution context.
type FrameMode uint8

// Frame modes.
const (
	FrameModeDefault FrameMode = 0 // caller is ENTRY_POINT
	FrameModeVerify  FrameMode = 1 // STATICCALL semantics, must not revert
	FrameModeSender  FrameMode = 2 // caller is tx.sender, may carry value

	// FrameModeAssert is EIP-7906's ASSERT mode: STATICCALL semantics with no
	// APPROVE exception, restricted to a trailing suffix of the frame list. Its
	// failure reverts the whole execution body rather than one atomic batch.
	FrameModeAssert FrameMode = 3
)

// FrameExtensions records which envelope extensions a frame transaction uses.
//
// EIP-8250 amends EIP-8141's payload, so a chain may run either shape. The set has to
// travel with the transaction: it decides the wire layout, and it distinguishes a
// chain without keyed nonces from one whose transaction happened to use key zero.
//
// EIP-8272 is not an envelope extension: it verifies recent roots through a canonical
// VERIFY frame, so a chain running it changes nothing about the payload layout.
type FrameExtensions uint8

// Envelope extensions.
const (
	// FrameExtKeyedNonces is EIP-8250: nonce becomes nonce_keys, nonce_seq.
	FrameExtKeyedNonces FrameExtensions = 1 << iota
)

// FrameExtAll enables every envelope extension, the shape current devnets run.
const FrameExtAll = FrameExtKeyedNonces

// LegacyNonceKeyZero selects the EIP-8250 revision before 2026-10-16, in which the
// account nonce was selected by nonce_keys [0] rather than by an empty key set, key
// zero could not be combined with other keys and there was no single-use form. The
// devnet clients still implement it; set it to false once they ship the current text.
// It only applies to transactions with LegacyFees: the fee budget revision came after.
var LegacyNonceKeyZero = true

// LegacyFrameFees makes the builders produce transactions with LegacyFees, the shape
// bogota-devnet-1 runs. Decoded transactions carry whichever shape they were encoded in.
var LegacyFrameFees = false

// Has reports whether every extension in want is present.
func (e FrameExtensions) Has(want FrameExtensions) bool { return e&want == want }

// String names the active extensions.
func (e FrameExtensions) String() string {
	switch e {
	case 0:
		return "8141"
	case FrameExtKeyedNonces:
		return "8141+8250"
	default:
		return fmt.Sprintf("8141+unknown(0x%02x)", uint8(e))
	}
}

// Frame flags. Bits 0-1 are the approval scope, bit 2 marks an atomic batch.
const (
	ApproveNone                = 0x0
	ApprovePayment             = 0x1
	ApproveExecution           = 0x2
	ApproveExecutionAndPayment = 0x3
	ApproveScopeMask           = 0x3
	AtomicBatchFlag            = 0x4
	FrameFlagsMask             = 0x7
)

// FrameSigScheme identifies how a signature entry's raw bytes are interpreted.
type FrameSigScheme uint8

// Signature schemes and their verification costs.
const (
	SigSchemeArbitrary FrameSigScheme = 0x0
	SigSchemeSecp256k1 FrameSigScheme = 0x1
	SigSchemeP256      FrameSigScheme = 0x2

	sigGasArbitrary = 100
	sigGasSecp256k1 = 2800
	sigGasP256      = 6700

	secp256k1SignatureLength = 65  // v || r || s
	p256SignatureLength      = 128 // r || s || qx || qy
)

var (
	// ErrInvalidFrameTx is the base error for static frame transaction validation.
	ErrInvalidFrameTx = errors.New("invalid frame transaction")

	// ErrMempoolPolicy is returned when a transaction is well-formed but would not
	// propagate through the public mempool.
	ErrMempoolPolicy = errors.New("frame transaction violates public mempool policy")
)

func init() {
	RegisterTxType(FrameTxType, func() TxData { return &FrameTx{} })
}

// FrameLimits is a frame's two-dimensional gas budget.
type FrameLimits struct {
	Execution uint64
	State     uint64
}

// Frame is a single call in a frame transaction.
type Frame struct {
	Mode   FrameMode
	Flags  uint8
	Target *common.Address `rlp:"nil"` // nil resolves to tx.sender
	Limits FrameLimits
	Value  *uint256.Int
	Data   []byte
}

// FrameSignature is one entry of a frame transaction's signature list.
type FrameSignature struct {
	Scheme    FrameSigScheme
	Signer    []byte // 20-byte address, or empty for tx.sender
	Msg       []byte // empty for the canonical signature hash, or a 32-byte digest
	Signature []byte
}

// FrameFees holds a frame transaction's fee parameters.
//
// The wire carries fees = [max_fee, max_priority_fee_per_gas] (EIPs#12414), or the
// per-gas caps [max_priority_fee_per_gas, max_fee_per_gas, max_fee_per_blob_gas] under
// LegacyFees. A builder may leave MaxFee nil and set the per-gas caps instead: signing
// then fills in the budget they buy (see DeriveMaxFee).
type FrameFees struct {
	GasTipCap  *uint256.Int
	GasFeeCap  *uint256.Int
	BlobFeeCap *uint256.Int
	MaxFee     *uint256.Int `rlp:"-"`
}

// frameFeeBudget is the wire form of FrameFees outside LegacyFees.
type frameFeeBudget struct {
	MaxFee    *uint256.Int
	GasTipCap *uint256.Int
}

// FrameTx is an EIP-8141 frame transaction, with the envelope extension of EIP-8250
// (keyed nonces).
//
// Its sender is an explicit field rather than something recovered from a signature,
// and its signature list is validated by the protocol before any frame executes.
//
// EIP-8250 replaces EIP-8141's single nonce with NonceKeys and NonceSeq. An empty
// NonceKeys selects the sender's ordinary account nonce, which is what a transaction
// that does not use independent nonce domains carries; every key, including zero, is an
// independent sequence in NONCE_MANAGER. A NonceSeq of MaxNonceSeq with a non-empty
// key set is the single-use form. Under LegacyNonceKeyZero the account nonce is [0].
type FrameTx struct {
	ChainID    *uint256.Int
	NonceKeys  []*uint256.Int
	NonceSeq   uint64
	Sender     common.Address
	Frames     []*Frame
	Signatures []*FrameSignature
	Fees       FrameFees
	BlobHashes []common.Hash

	// Extensions selects the envelope shape. It is not itself encoded.
	Extensions FrameExtensions `rlp:"-"`

	// LegacyFees selects the EIP-8141 revision before EIPs#12414 and #12502, which
	// bogota-devnet-1 runs: per-gas fee caps, signatures with empty msg elided to empty
	// bytes and priced by content, and LegacyNonceKeyZero. Like Extensions it decides
	// the wire layout and is read off a decoded payload.
	LegacyFees bool `rlp:"-"`

	// ProofFrames selects the EIP-8141 revision of EIPs#12714, which bogota-devnet-3
	// runs: the payload drops the signature list, and PROOF frames lead the frame list
	// instead. It changes the signature hash and the transaction hash, and like
	// Extensions it is read off a decoded payload.
	ProofFrames bool `rlp:"-"`

	// Sidecar is wire-only data, excluded from the canonical encoding and the hash.
	Sidecar *BlobSidecar `rlp:"-"`
}

var (
	_ TxData             = (*FrameTx)(nil)
	_ ExplicitSenderTx   = (*FrameTx)(nil)
	_ NetworkEncodedTx   = (*FrameTx)(nil)
	_ BlobTxData         = (*FrameTx)(nil)
	_ StateGasTxData     = (*FrameTx)(nil)
	_ IndependentNonceTx = (*FrameTx)(nil)
	_ IdentifiedTx       = (*FrameTx)(nil)
)

// frameTxWithSidecar is the EIP-7594 wrapper used for blob-carrying frame
// transactions on the wire. The body is carried raw because its field layout depends
// on which envelope extensions are active.
type frameTxWithSidecar struct {
	Tx          rlp.RawValue
	Version     byte
	Blobs       []kzg4844.Blob
	Commitments []kzg4844.Commitment
	Proofs      []kzg4844.Proof
}

// The two envelope shapes, as decoded. EIP-8141 defines the base; EIP-8250 replaces
// nonce with nonce_keys and nonce_seq. Fees stay raw until their revision is known.

type frameEnvelope struct {
	ChainID    *uint256.Int
	Nonce      uint64
	Sender     common.Address
	Frames     []*Frame
	Signatures []*FrameSignature
	Fees       rlp.RawValue
	BlobHashes []common.Hash
}

type frameEnvelopeKeyed struct {
	ChainID    *uint256.Int
	NonceKeys  []*uint256.Int
	NonceSeq   uint64
	Sender     common.Address
	Frames     []*Frame
	Signatures []*FrameSignature
	Fees       rlp.RawValue
	BlobHashes []common.Hash
}

// The ProofFrames shapes: the same envelopes without the signature list.

type frameEnvelopeProof struct {
	ChainID    *uint256.Int
	Nonce      uint64
	Sender     common.Address
	Frames     []*Frame
	Fees       rlp.RawValue
	BlobHashes []common.Hash
}

type frameEnvelopeProofKeyed struct {
	ChainID    *uint256.Int
	NonceKeys  []*uint256.Int
	NonceSeq   uint64
	Sender     common.Address
	Frames     []*Frame
	Fees       rlp.RawValue
	BlobHashes []common.Hash
}

// envelope returns the transaction in the layout its extensions and fee revision select.
func (tx *FrameTx) envelope() []any {
	return tx.envelopeWith(tx.Signatures, tx.Frames)
}

// envelopeWith returns the envelope with the signature list and the frame list
// replaced, which is how the signature hash elides signature and proof bytes.
func (tx *FrameTx) envelopeWith(signatures any, frames any) []any {
	fields := []any{tx.ChainID}

	if tx.Extensions.Has(FrameExtKeyedNonces) {
		fields = append(fields, tx.NonceKeys, tx.NonceSeq)
	} else {
		fields = append(fields, tx.NonceSeq)
	}

	var fees any = &frameFeeBudget{MaxFee: tx.Fees.MaxFee, GasTipCap: tx.Fees.GasTipCap}
	if tx.LegacyFees {
		fees = &tx.Fees
	}

	if tx.ProofFrames {
		return append(fields, tx.Sender, frames, fees, tx.BlobHashes)
	}

	return append(fields, tx.Sender, frames, signatures, fees, tx.BlobHashes)
}

// decodeEnvelope parses the payload in whichever shape it is encoded and records the
// extensions it found.
func (tx *FrameTx) decodeEnvelope(b []byte) error {
	extensions, proofFrames, err := detectFrameExtensions(b)
	if err != nil {
		return err
	}

	var fees rlp.RawValue

	switch {
	case proofFrames && extensions == FrameExtKeyedNonces:
		var env frameEnvelopeProofKeyed
		if err := rlp.DecodeBytes(b, &env); err != nil {
			return err
		}

		tx.ChainID, tx.NonceKeys, tx.NonceSeq = env.ChainID, env.NonceKeys, env.NonceSeq
		tx.Sender, tx.Frames, tx.Signatures = env.Sender, env.Frames, nil
		fees, tx.BlobHashes = env.Fees, env.BlobHashes

	case proofFrames:
		var env frameEnvelopeProof
		if err := rlp.DecodeBytes(b, &env); err != nil {
			return err
		}

		tx.ChainID, tx.NonceKeys, tx.NonceSeq = env.ChainID, nil, env.Nonce
		tx.Sender, tx.Frames, tx.Signatures = env.Sender, env.Frames, nil
		fees, tx.BlobHashes = env.Fees, env.BlobHashes

	case extensions == FrameExtKeyedNonces:
		var env frameEnvelopeKeyed
		if err := rlp.DecodeBytes(b, &env); err != nil {
			return err
		}

		tx.ChainID, tx.NonceKeys, tx.NonceSeq = env.ChainID, env.NonceKeys, env.NonceSeq
		tx.Sender, tx.Frames, tx.Signatures = env.Sender, env.Frames, env.Signatures
		fees, tx.BlobHashes = env.Fees, env.BlobHashes

	default:
		var env frameEnvelope
		if err := rlp.DecodeBytes(b, &env); err != nil {
			return err
		}

		tx.ChainID, tx.NonceKeys, tx.NonceSeq = env.ChainID, nil, env.Nonce
		tx.Sender, tx.Frames, tx.Signatures = env.Sender, env.Frames, env.Signatures
		fees, tx.BlobHashes = env.Fees, env.BlobHashes
	}

	tx.Extensions = extensions
	tx.ProofFrames = proofFrames

	return tx.decodeFees(fees)
}

// decodeFees parses the fee list, telling the two revisions apart by its length.
func (tx *FrameTx) decodeFees(b []byte) error {
	content, _, err := rlp.SplitList(b)
	if err != nil {
		return err
	}

	count, err := rlp.CountValues(content)
	if err != nil {
		return err
	}

	switch count {
	case 2:
		var fees frameFeeBudget
		if err := rlp.DecodeBytes(b, &fees); err != nil {
			return err
		}

		tx.Fees = FrameFees{MaxFee: fees.MaxFee, GasTipCap: fees.GasTipCap}
		tx.LegacyFees = false

	case 3:
		tx.Fees = FrameFees{}
		if err := rlp.DecodeBytes(b, &tx.Fees); err != nil {
			return err
		}

		tx.LegacyFees = true

	default:
		return fmt.Errorf("%w: fee list has %d fields, expected 2 or 3", ErrInvalidFrameTx, count)
	}

	return nil
}

// detectFrameExtensions reads the envelope shape off the payload, and whether it is the
// ProofFrames revision.
//
// The field count tells the shapes apart, and the second element confirms it: EIP-8250's
// nonce_keys is an RLP list where EIP-8141's nonce is an integer. The ProofFrames
// revision has one field fewer, so seven fields are either a keyed ProofFrames envelope
// or an unkeyed one with a signature list, told apart by the second element.
func detectFrameExtensions(b []byte) (FrameExtensions, bool, error) {
	content, _, err := rlp.SplitList(b)
	if err != nil {
		return 0, false, err
	}

	count := 0
	secondKind := rlp.Byte
	rest := content

	for len(rest) > 0 {
		kind, _, next, err := rlp.Split(rest)
		if err != nil {
			return 0, false, err
		}

		if count == 1 {
			secondKind = kind
		}

		count++
		rest = next
	}

	switch count {
	case 6:
		return 0, true, nil
	case 7:
		if secondKind == rlp.List {
			return FrameExtKeyedNonces, true, nil
		}

		return 0, false, nil
	case 8:
		if secondKind != rlp.List {
			return 0, false, fmt.Errorf("%w: eight-field envelope whose second element is not a nonce key list", ErrInvalidFrameTx)
		}

		return FrameExtKeyedNonces, false, nil
	default:
		return 0, false, fmt.Errorf("%w: envelope has %d fields, expected 6, 7 or 8", ErrInvalidFrameTx, count)
	}
}

// ResolvedTarget returns the frame's target, resolving a nil target to sender.
func (f *Frame) ResolvedTarget(sender common.Address) common.Address {
	if f.Target == nil {
		return sender
	}

	return *f.Target
}

// ApprovalScope returns the approval scope bits of the frame's flags.
func (f *Frame) ApprovalScope() uint8 {
	return f.Flags & ApproveScopeMask
}

// IsAtomicBatch reports whether the frame is batched with the frames that follow.
func (f *Frame) IsAtomicBatch() bool {
	return f.Flags&AtomicBatchFlag != 0
}

// IsExpiryVerifier reports whether the frame is an expiry verifier frame. Any VERIFY
// frame targeting EXPIRY_VERIFIER is one, whatever its flags; the flags are then
// constrained by the frame's own validity rules.
func (f *Frame) IsExpiryVerifier() bool {
	return f.Mode == FrameModeVerify && f.Target != nil && *f.Target == ExpiryVerifier
}

// ExpiryDeadline returns the deadline encoded in an expiry verifier frame's data.
func (f *Frame) ExpiryDeadline() (uint64, bool) {
	if !f.IsExpiryVerifier() || len(f.Data) != ExpiryDataLength {
		return 0, false
	}

	return binary.BigEndian.Uint64(f.Data), true
}

// ExpiryDeadline returns the deadline of the transaction's expiry verifier frame, if it
// carries one. It satisfies ExpiringTx: a transaction past this deadline is refused by the
// expiry verifier, so it can never be included again.
func (tx *FrameTx) ExpiryDeadline() (uint64, bool) {
	for _, frame := range tx.Frames {
		if deadline, ok := frame.ExpiryDeadline(); ok {
			return deadline, true
		}
	}

	return 0, false
}

// IsRecentRootVerifier reports whether the frame is an EIP-8272 recent root verifier
// frame: a VERIFY frame targeting RECENT_ROOT_ADDRESS with zero flags, value and state
// budget, whose data is one to MaxRecentRootReferences whole tuples.
//
// A VERIFY frame at that target which misses one of the conditions is still a valid
// frame; it merely is not the canonical one, so the public mempool does not treat it
// as a protocol verifier.
func (f *Frame) IsRecentRootVerifier() bool {
	if f.Mode != FrameModeVerify || f.Target == nil || *f.Target != RecentRootAddress {
		return false
	}

	if f.Flags != 0 || f.Limits.State != 0 || (f.Value != nil && !f.Value.IsZero()) {
		return false
	}

	return len(f.Data) >= RecentRootTupleBytes &&
		len(f.Data) <= MaxRecentRootReferences*RecentRootTupleBytes &&
		len(f.Data)%RecentRootTupleBytes == 0
}

// Copy returns a deep copy of the frame.
func (f *Frame) Copy() *Frame {
	cpy := &Frame{
		Mode:   f.Mode,
		Flags:  f.Flags,
		Target: copyAddressPtr(f.Target),
		Limits: f.Limits,
		Value:  new(uint256.Int),
		Data:   common.CopyBytes(f.Data),
	}

	setU256(cpy.Value, f.Value)

	return cpy
}

// Copy returns a deep copy of the signature entry.
func (s *FrameSignature) Copy() *FrameSignature {
	return &FrameSignature{
		Scheme:    s.Scheme,
		Signer:    common.CopyBytes(s.Signer),
		Msg:       common.CopyBytes(s.Msg),
		Signature: common.CopyBytes(s.Signature),
	}
}

// ResolvedSigner returns the entry's signer, resolving an empty signer to sender.
// It reports false for ARBITRARY entries, which have no protocol-assigned signer.
func (s *FrameSignature) ResolvedSigner(sender common.Address) (common.Address, bool) {
	if s.Scheme == SigSchemeArbitrary {
		return common.Address{}, false
	}

	if len(s.Signer) == 0 {
		return sender, true
	}

	return common.BytesToAddress(s.Signer), true
}

// VerificationGas returns the entry's protocol signature verification cost.
func (s *FrameSignature) VerificationGas() (uint64, error) {
	switch s.Scheme {
	case SigSchemeArbitrary:
		return sigGasArbitrary, nil
	case SigSchemeSecp256k1:
		return sigGasSecp256k1, nil
	case SigSchemeP256:
		return sigGasP256, nil
	default:
		return 0, fmt.Errorf("%w: unknown signature scheme 0x%x", ErrInvalidFrameTx, s.Scheme)
	}
}

// TxType returns the EIP-2718 type byte.
func (tx *FrameTx) TxType() byte { return FrameTxType }

// CopyTx returns a deep copy with all fields initialized. The sidecar is shared, as
// for blob transactions.
func (tx *FrameTx) CopyTx() TxData {
	cpy := &FrameTx{
		NonceSeq:    tx.NonceSeq,
		Sender:      tx.Sender,
		NonceKeys:   make([]*uint256.Int, len(tx.NonceKeys)),
		Frames:      make([]*Frame, len(tx.Frames)),
		Signatures:  make([]*FrameSignature, len(tx.Signatures)),
		BlobHashes:  make([]common.Hash, len(tx.BlobHashes)),
		Extensions:  tx.Extensions,
		LegacyFees:  tx.LegacyFees,
		ProofFrames: tx.ProofFrames,
		Sidecar:     tx.Sidecar,
		ChainID:     new(uint256.Int),
		Fees: FrameFees{
			GasTipCap:  new(uint256.Int),
			GasFeeCap:  new(uint256.Int),
			BlobFeeCap: new(uint256.Int),
		},
	}

	if tx.Fees.MaxFee != nil {
		cpy.Fees.MaxFee = new(uint256.Int).Set(tx.Fees.MaxFee)
	}

	for i, key := range tx.NonceKeys {
		cpy.NonceKeys[i] = new(uint256.Int)
		setU256(cpy.NonceKeys[i], key)
	}

	for i, frame := range tx.Frames {
		cpy.Frames[i] = frame.Copy()
	}

	for i, sig := range tx.Signatures {
		cpy.Signatures[i] = sig.Copy()
	}

	copy(cpy.BlobHashes, tx.BlobHashes)
	setU256(cpy.ChainID, tx.ChainID)
	setU256(cpy.Fees.GasTipCap, tx.Fees.GasTipCap)
	setU256(cpy.Fees.GasFeeCap, tx.Fees.GasFeeCap)
	setU256(cpy.Fees.BlobFeeCap, tx.Fees.BlobFeeCap)

	return cpy
}

// GetChainID returns the destination chain id.
func (tx *FrameTx) GetChainID() *big.Int { return u256ToBig(tx.ChainID) }

// GetNonce returns the nonce sequence number. For the legacy key set this is the
// sender's account nonce, which is what the engine tracks.
func (tx *FrameTx) GetNonce() uint64 { return tx.NonceSeq }

// HasKeyedNonces reports whether the transaction uses EIP-8250's keyed nonce fields
// at all, as opposed to EIP-8141's scalar nonce.
func (tx *FrameTx) HasKeyedNonces() bool {
	return tx.Extensions.Has(FrameExtKeyedNonces)
}

// UsesLegacyNonceKeyZero reports whether the transaction follows the EIP-8250 revision
// that selects the account nonce with [0]. Only LegacyFees transactions can.
func (tx *FrameTx) UsesLegacyNonceKeyZero() bool {
	return tx.LegacyFees && LegacyNonceKeyZero
}

// UsesLegacyNonce reports whether NonceSeq is the sender's ordinary account nonce:
// either the transaction predates keyed nonces, or its key set is empty ([0] under
// LegacyNonceKeyZero).
func (tx *FrameTx) UsesLegacyNonce() bool {
	if !tx.HasKeyedNonces() {
		return true
	}

	if tx.UsesLegacyNonceKeyZero() {
		return len(tx.NonceKeys) == 1 && tx.NonceKeys[0] != nil && tx.NonceKeys[0].IsZero()
	}

	return len(tx.NonceKeys) == 0
}

// UsesSingleUseNonce reports whether the transaction is in EIP-8250's single-use form:
// a non-empty key set with NonceSeq at MaxNonceSeq, which approval exhausts for good.
// The key-zero revision has no such form.
func (tx *FrameTx) UsesSingleUseNonce() bool {
	if !tx.HasKeyedNonces() || tx.UsesLegacyNonceKeyZero() {
		return false
	}

	return len(tx.NonceKeys) > 0 && tx.NonceSeq == MaxNonceSeq
}

// UsesAccountNonce reports whether NonceSeq addresses the sender's account nonce, which
// implements IndependentNonceTx for the engine's nonce tracking.
func (tx *FrameTx) UsesAccountNonce() bool { return tx.UsesLegacyNonce() }

// GetGas returns the maximum gas the transaction can consume, which is the budget the
// payer is charged against.
func (tx *FrameTx) GetGas() uint64 { return tx.MaxGas() }

// GetGasPrice returns the fee cap.
func (tx *FrameTx) GetGasPrice() *big.Int { return tx.GetGasFeeCap() }

// GetGasFeeCap returns the maximum fee per gas. A max_fee budget has no per-gas cap; it
// reports the budget spread over MaxGas, rounded up so that GetGas times it covers
// max_fee.
func (tx *FrameTx) GetGasFeeCap() *big.Int {
	if tx.LegacyFees {
		return u256ToBig(tx.Fees.GasFeeCap)
	}

	maxGas := new(big.Int).SetUint64(tx.MaxGas())
	if maxGas.Sign() == 0 {
		return u256ToBig(tx.Fees.MaxFee)
	}

	perGas := new(big.Int).Add(u256ToBig(tx.Fees.MaxFee), maxGas)
	perGas.Sub(perGas, big.NewInt(1))

	return perGas.Div(perGas, maxGas)
}

// GetMaxFee returns the max_fee budget, or nil for a LegacyFees transaction.
func (tx *FrameTx) GetMaxFee() *big.Int {
	if tx.LegacyFees {
		return nil
	}

	return u256ToBig(tx.Fees.MaxFee)
}

// GetGasTipCap returns the maximum priority fee per gas.
func (tx *FrameTx) GetGasTipCap() *big.Int { return u256ToBig(tx.Fees.GasTipCap) }

// GetTo returns the resolved target of the first SENDER frame, or nil when the
// transaction has none. A frame transaction has no single recipient; this is the
// closest equivalent for engine-level accounting and logging.
func (tx *FrameTx) GetTo() *common.Address {
	for _, frame := range tx.Frames {
		if frame.Mode == FrameModeSender {
			target := frame.ResolvedTarget(tx.Sender)

			return &target
		}
	}

	return nil
}

// GetValue returns the sum of all frame values.
func (tx *FrameTx) GetValue() *big.Int {
	total := new(big.Int)

	for _, frame := range tx.Frames {
		if frame.Value != nil {
			total.Add(total, frame.Value.ToBig())
		}
	}

	return total
}

// GetData returns the calldata of the first SENDER frame, or nil.
func (tx *FrameTx) GetData() []byte {
	for _, frame := range tx.Frames {
		if frame.Mode == FrameModeSender {
			return frame.Data
		}
	}

	return nil
}

// GetSender returns the transaction's declared sender.
func (tx *FrameTx) GetSender() common.Address { return tx.Sender }

// GetBlobHashes returns the blob versioned hashes.
func (tx *FrameTx) GetBlobHashes() []common.Hash { return tx.BlobHashes }

// GetBlobGasFeeCap returns the maximum fee per blob gas. A max_fee budget pays blob gas
// from the same budget and reports zero.
func (tx *FrameTx) GetBlobGasFeeCap() *big.Int {
	if !tx.LegacyFees {
		return new(big.Int)
	}

	return u256ToBig(tx.Fees.BlobFeeCap)
}

// GetBlobSidecar returns the attached sidecar, or nil.
func (tx *FrameTx) GetBlobSidecar() *BlobSidecar { return tx.Sidecar }

// SetBlobSidecar attaches a sidecar.
func (tx *FrameTx) SetBlobSidecar(sidecar *BlobSidecar) { tx.Sidecar = sidecar }

// GetStateGas returns the sum of the declared frame state gas budgets, which is the
// transaction's reservation against the EIP-8037 block state gas dimension.
func (tx *FrameTx) GetStateGas() uint64 {
	total := uint64(0)

	for _, frame := range tx.Frames {
		total = saturatingAdd(total, frame.Limits.State)
	}

	return total
}

// EncodePayload writes the canonical payload, without the blob sidecar, in the shape
// the transaction's extensions select.
func (tx *FrameTx) EncodePayload(w *bytes.Buffer) error {
	return rlp.Encode(w, tx.envelope())
}

// EncodeNetworkPayload writes the payload including the blob sidecar, using the
// EIP-7594 wrapper. Frame transactions have no unversioned wrapper form.
func (tx *FrameTx) EncodeNetworkPayload(w *bytes.Buffer) error {
	if tx.Sidecar == nil {
		return rlp.Encode(w, tx.envelope())
	}

	body, err := rlp.EncodeToBytes(tx.envelope())
	if err != nil {
		return err
	}

	return rlp.Encode(w, &frameTxWithSidecar{
		Tx:          body,
		Version:     FrameBlobSidecarVersion1,
		Blobs:       tx.Sidecar.Blobs,
		Commitments: tx.Sidecar.Commitments,
		Proofs:      tx.Sidecar.Proofs,
	})
}

// DecodePayload parses either the canonical payload or the EIP-7594 wrapper. The two
// are told apart by whether the first element is itself a list, as for blob
// transactions.
func (tx *FrameTx) DecodePayload(b []byte) error {
	firstElem, _, err := rlp.SplitList(b)
	if err != nil {
		return err
	}

	firstElemKind, _, _, err := rlp.Split(firstElem)
	if err != nil {
		return err
	}

	if firstElemKind != rlp.List {
		return tx.decodeEnvelope(b)
	}

	var payload frameTxWithSidecar
	if err := rlp.DecodeBytes(b, &payload); err != nil {
		return err
	}

	if len(payload.Tx) == 0 {
		return errors.New("frame transaction wrapper without transaction")
	}

	if payload.Version != FrameBlobSidecarVersion1 {
		return fmt.Errorf("unsupported blob sidecar version %d", payload.Version)
	}

	if err := tx.decodeEnvelope(payload.Tx); err != nil {
		return err
	}

	tx.Sidecar = &BlobSidecar{
		Version:     payload.Version,
		Blobs:       payload.Blobs,
		Commitments: payload.Commitments,
		Proofs:      payload.Proofs,
	}

	return nil
}

// SigHash returns the canonical signature hash.
//
// Signature entries that sign the canonical digest have their own raw bytes replaced by
// their length (EIPs#12502), or by empty bytes under LegacyFees; entries carrying an
// explicit digest keep theirs. An unsigned SECP256K1 or P256 entry counts at the length
// its signature will have, and an unset max_fee as the budget signing will derive.
func (tx *FrameTx) SigHash() (common.Hash, error) {
	hashed := tx

	if !tx.LegacyFees && tx.Fees.MaxFee == nil {
		maxFee, err := tx.budgetFromCaps()
		if err != nil {
			return common.Hash{}, err
		}

		derived := *tx
		derived.Fees.MaxFee = maxFee
		hashed = &derived
	}

	if tx.ProofFrames {
		return prefixedRlpHash(FrameTxType, hashed.envelopeWith(nil, hashed.elidedFrames())), nil
	}

	signatures := make([]any, len(tx.Signatures))

	for i, sig := range tx.Signatures {
		switch {
		case len(sig.Msg) != 0:
			signatures[i] = sig
		case tx.LegacyFees:
			signatures[i] = &FrameSignature{Scheme: sig.Scheme, Signer: sig.Signer, Msg: sig.Msg}
		default:
			signatures[i] = []any{sig.Scheme, sig.Signer, sig.Msg, uint64(sig.SignatureLength())}
		}
	}

	return prefixedRlpHash(FrameTxType, hashed.envelopeWith(signatures, hashed.Frames)), nil
}

// SignatureLength returns the length of the entry's signature bytes, or the length a
// protocol-validated scheme produces while the entry is still unsigned.
func (s *FrameSignature) SignatureLength() int {
	if len(s.Signature) != 0 {
		return len(s.Signature)
	}

	switch s.Scheme {
	case SigSchemeSecp256k1:
		return secp256k1SignatureLength
	case SigSchemeP256:
		return p256SignatureLength
	default:
		return 0
	}
}

// DeriveMaxFee sets an unset max_fee to the budget the per-gas caps buy: MaxGas at
// GasFeeCap plus the blob gas at BlobFeeCap, with unsigned entries counted at their
// full length. Signing calls it, since max_fee is part of the signature hash.
func (tx *FrameTx) DeriveMaxFee() error {
	if tx.LegacyFees || tx.Fees.MaxFee != nil {
		return nil
	}

	maxFee, err := tx.budgetFromCaps()
	if err != nil {
		return err
	}

	tx.Fees.MaxFee = maxFee

	return nil
}

// budgetFromCaps returns the max_fee DeriveMaxFee sets.
func (tx *FrameTx) budgetFromCaps() (*uint256.Int, error) {
	bound := &FrameTx{
		NonceKeys: tx.NonceKeys, NonceSeq: tx.NonceSeq, Sender: tx.Sender, Frames: tx.Frames,
		Signatures: make([]*FrameSignature, len(tx.Signatures)), Extensions: tx.Extensions,
		ProofFrames: tx.ProofFrames,
	}

	for i, sig := range tx.Signatures {
		bound.Signatures[i] = sig
		if len(sig.Signature) == 0 {
			bound.Signatures[i] = &FrameSignature{
				Scheme: sig.Scheme, Signer: sig.Signer, Msg: sig.Msg,
				Signature: bytes.Repeat([]byte{0xff}, sig.SignatureLength()),
			}
		}
	}

	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(bound.MaxGas()), u256ToBig(tx.Fees.GasFeeCap))
	maxFee.Add(maxFee, tx.blobGasCost(u256ToBig(tx.Fees.BlobFeeCap)))

	converted, overflow := uint256.FromBig(maxFee)
	if overflow {
		return nil, fmt.Errorf("%w: max fee overflows 256 bits", ErrInvalidFrameTx)
	}

	return converted, nil
}

// SignPayload signs every unsigned SECP256K1 entry that the key is the signer for.
//
// An entry qualifies when it carries no signature yet and its signer is either empty
// (resolving to the sender) or the key's own address. Entries for other parties, such
// as a paymaster's, are signed with SignEntry.
func (tx *FrameTx) SignPayload(chainID *big.Int, key *ecdsa.PrivateKey) error {
	if chainID != nil && chainID.Sign() != 0 {
		converted, overflow := uint256.FromBig(chainID)
		if overflow {
			return errors.New("chain id overflows 256 bits")
		}

		tx.ChainID = converted
	}

	if tx.ProofFrames {
		return tx.signProofFrames(key)
	}

	address := crypto.PubkeyToAddress(key.PublicKey)
	signed := 0

	// Explicit-msg entries first: the canonical hash commits their raw bytes.
	for _, explicit := range []bool{true, false} {
		for i, sig := range tx.Signatures {
			if (len(sig.Msg) != 0) != explicit || sig.Scheme != SigSchemeSecp256k1 || len(sig.Signature) != 0 {
				continue
			}

			if len(sig.Signer) != 0 && common.BytesToAddress(sig.Signer) != address {
				continue
			}

			if err := tx.SignEntry(i, key); err != nil {
				return err
			}

			signed++
		}
	}

	if signed == 0 {
		return errors.New("frame transaction has no secp256k1 entry for this key")
	}

	return nil
}

// SignEntry signs a single signature entry with key.
//
// The digest is the entry's explicit msg when it carries one, and the canonical
// signature hash otherwise. Because the canonical hash covers every entry's metadata,
// entries must be fully populated before any of them is signed.
func (tx *FrameTx) SignEntry(index int, key *ecdsa.PrivateKey) error {
	if index < 0 || index >= len(tx.Signatures) {
		return fmt.Errorf("signature index %d out of range", index)
	}

	sig := tx.Signatures[index]

	digest, err := tx.entryDigest(sig)
	if err != nil {
		return err
	}

	switch sig.Scheme {
	case SigSchemeSecp256k1:
		raw, err := crypto.Sign(digest[:], key)
		if err != nil {
			return fmt.Errorf("failed signing frame signature entry: %w", err)
		}

		// The entry encoding is v || r || s, not go-ethereum's r || s || v.
		sig.Signature = append([]byte{raw[64]}, raw[:64]...)

	case SigSchemeP256:
		return errors.New("use SignEntryP256 for P256 entries")

	default:
		return fmt.Errorf("%w: scheme 0x%x is not protocol-signed", ErrInvalidFrameTx, sig.Scheme)
	}

	return nil
}

// SignEntryP256 signs a signature entry with a NIST P-256 key, filling in both the
// signature and the derived signer address.
func (tx *FrameTx) SignEntryP256(index int, key *ecdsa.PrivateKey) error {
	if index < 0 || index >= len(tx.Signatures) {
		return fmt.Errorf("signature index %d out of range", index)
	}

	sig := tx.Signatures[index]
	if sig.Scheme != SigSchemeP256 {
		return fmt.Errorf("signature entry %d is not a P256 entry", index)
	}

	if key.Curve != elliptic.P256() {
		return errors.New("key is not on the P-256 curve")
	}

	// The signer is part of the canonical signature hash, so it has to be in place
	// before the digest is computed: filling it in afterwards would leave the entry
	// signed over a hash the transaction no longer has.
	sig.Signer = P256Signer(key.X, key.Y).Bytes()

	digest, err := tx.entryDigest(sig)
	if err != nil {
		return err
	}

	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return fmt.Errorf("failed signing P256 entry: %w", err)
	}

	// Low-s normalization, as required for secp256r1 entries.
	order := elliptic.P256().Params().N
	if s.Cmp(new(big.Int).Rsh(order, 1)) > 0 {
		s = new(big.Int).Sub(order, s)
	}

	raw := make([]byte, 128)
	r.FillBytes(raw[0:32])
	s.FillBytes(raw[32:64])
	key.X.FillBytes(raw[64:96])
	key.Y.FillBytes(raw[96:128])

	sig.Signature = raw

	return nil
}

// P256Signer returns the address a P256 public key resolves to.
func P256Signer(qx, qy *big.Int) common.Address {
	buf := make([]byte, 64)
	qx.FillBytes(buf[:32])
	qy.FillBytes(buf[32:])

	return common.BytesToAddress(crypto.Keccak256(buf)[12:])
}

// entryDigest returns the digest a signature entry authorizes.
func (tx *FrameTx) entryDigest(sig *FrameSignature) (common.Hash, error) {
	if err := tx.DeriveMaxFee(); err != nil {
		return common.Hash{}, err
	}

	switch len(sig.Msg) {
	case 0:
		// The canonical hash commits the raw bytes of explicit-msg entries, so one that
		// is still unsigned would leave this signature over a hash the transaction loses.
		for i, other := range tx.Signatures {
			if len(other.Msg) != 0 && len(other.Signature) == 0 && other.Scheme != SigSchemeArbitrary {
				return common.Hash{}, fmt.Errorf("signature %d carries an explicit msg and is unsigned; sign it before any canonical-hash entry", i)
			}
		}

		return tx.SigHash()
	case 32:
		return common.BytesToHash(sig.Msg), nil
	default:
		return common.Hash{}, fmt.Errorf("%w: signature msg must be empty or 32 bytes", ErrInvalidFrameTx)
	}
}

// SignatureVerificationGas returns the total protocol signature verification cost.
func (tx *FrameTx) SignatureVerificationGas() (uint64, error) {
	total := uint64(0)

	for _, sig := range tx.Signatures {
		gas, err := sig.VerificationGas()
		if err != nil {
			return 0, err
		}

		total = saturatingAdd(total, gas)
	}

	return total, nil
}

// IntrinsicGas returns the transaction's intrinsic cost, which is derivable from the
// transaction fields alone and charged entirely in the execution dimension.
func (tx *FrameTx) IntrinsicGas() uint64 {
	sigGas, err := tx.SignatureVerificationGas()
	if err != nil {
		sigGas = 0
	}

	gas := saturatingAdd(uint64(FrameTxIntrinsicCost)+sigGas, saturatingMul(uint64(len(tx.Frames)), FrameTxPerFrameCost))

	for _, frame := range tx.Frames {
		gas = saturatingAdd(gas, tx.frameDataCost(frame))
		gas = saturatingAdd(gas, tx.valueCost(frame))
	}

	for _, sig := range tx.Signatures {
		gas = saturatingAdd(gas, calldataCost(sig.Signer)+calldataCost(sig.Msg)+tx.signatureBytesCost(sig))
	}

	gas = saturatingAdd(gas, calldataCost(tx.extensionCalldata()))

	return saturatingAdd(gas, tx.keyedNonceAccessCost())
}

// signatureBytesCost prices an entry's signature bytes. Bytes the signature hash elides
// are committed by length only, so they are priced as if all non-zero (EIPs#12502).
func (tx *FrameTx) signatureBytesCost(sig *FrameSignature) uint64 {
	if len(sig.Msg) == 0 && !tx.LegacyFees {
		return StandardTokenCost * floorTokens(sig.Signature)
	}

	return calldataCost(sig.Signature)
}

// keyedNonceAccessCost returns EIP-8250's keyed_nonce_access_cost, charged in both the
// intrinsic cost and the calldata floor: KeyedNonceAccessCost per selected key. The
// account nonce, selected by the legacy key set, pays nothing.
func (tx *FrameTx) keyedNonceAccessCost() uint64 {
	if tx.UsesLegacyNonce() {
		return 0
	}

	return saturatingMul(uint64(len(tx.NonceKeys)), KeyedNonceAccessCost)
}

// extensionCalldata returns the encoding the envelope extension prices as transaction
// data: EIP-8250's nonce fields, rlp(nonce_keys) || rlp(nonce_seq). The single-use
// sequence is exempt (EIPs#12534).
func (tx *FrameTx) extensionCalldata() []byte {
	if !tx.Extensions.Has(FrameExtKeyedNonces) {
		return nil
	}

	var buf bytes.Buffer

	if err := rlp.Encode(&buf, tx.NonceKeys); err != nil {
		return nil
	}

	if tx.UsesSingleUseNonce() {
		return buf.Bytes()
	}

	if err := rlp.Encode(&buf, tx.NonceSeq); err != nil {
		return nil
	}

	return buf.Bytes()
}

// CalldataFloorGas returns the EIP-7976 floor cost of the transaction's data.
func (tx *FrameTx) CalldataFloorGas() uint64 {
	sigGas, err := tx.SignatureVerificationGas()
	if err != nil {
		sigGas = 0
	}

	tokens := uint64(0)

	for _, frame := range tx.Frames {
		tokens = saturatingAdd(tokens, floorTokens(frame.Data))
	}

	for _, sig := range tx.Signatures {
		tokens = saturatingAdd(tokens, floorTokens(sig.Signer)+floorTokens(sig.Msg)+floorTokens(sig.Signature))
	}

	// The envelope extension prices its own encoding alongside the other transaction
	// data: weighted tokens in the intrinsic cost, flat floor tokens here.
	tokens = saturatingAdd(tokens, floorTokens(tx.extensionCalldata()))

	gas := saturatingAdd(uint64(FrameTxIntrinsicCost)+sigGas, saturatingMul(uint64(len(tx.Frames)), FrameTxPerFrameCost))
	gas = saturatingAdd(gas, tx.keyedNonceAccessCost())

	for _, frame := range tx.Frames {
		gas = saturatingAdd(gas, tx.valueCost(frame))
	}

	return saturatingAdd(gas, saturatingMul(TotalCostFloorPerToken, tokens))
}

// ExecutionGas returns the intrinsic cost plus the declared frame execution budgets,
// which is the transaction's reservation against the block execution gas dimension.
func (tx *FrameTx) ExecutionGas() uint64 {
	gas := tx.IntrinsicGas()

	for _, frame := range tx.Frames {
		gas = saturatingAdd(gas, frame.Limits.Execution)
	}

	if floor := tx.CalldataFloorGas(); floor > gas {
		return floor
	}

	return gas
}

// MaxGas returns the maximum gas the transaction can consume across both dimensions.
func (tx *FrameTx) MaxGas() uint64 {
	standard := tx.IntrinsicGas()
	stateGas := tx.GetStateGas()

	for _, frame := range tx.Frames {
		standard = saturatingAdd(standard, frame.Limits.Execution)
	}

	standard = saturatingAdd(standard, stateGas)

	if floor := saturatingAdd(tx.CalldataFloorGas(), stateGas); floor > standard {
		return floor
	}

	return standard
}

// MaxCost returns the amount the payer is charged up front when payment is approved at
// the given base fees. Under a max_fee budget that is the worst-case base fee charge
// plus the largest tip the budget leaves room for; a transaction whose max_fee is below
// that charge is invalid at these base fees and reports nil. Under LegacyFees it is
// MaxGas at the fee cap plus the blob fee, and baseFee is unused.
func (tx *FrameTx) MaxCost(baseFee, blobBaseFee *big.Int) *big.Int {
	maxGas := new(big.Int).SetUint64(tx.MaxGas())

	if tx.LegacyFees {
		cost := new(big.Int).Mul(maxGas, u256ToBig(tx.Fees.GasFeeCap))

		return cost.Add(cost, tx.blobGasCost(blobBaseFee))
	}

	required := new(big.Int).Mul(maxGas, bigOrZero(baseFee))
	required.Add(required, tx.blobGasCost(blobBaseFee))

	headroom := new(big.Int).Sub(u256ToBig(tx.Fees.MaxFee), required)
	if headroom.Sign() < 0 {
		return nil
	}

	tip := new(big.Int).Mul(maxGas, u256ToBig(tx.Fees.GasTipCap))
	if tip.Cmp(headroom) > 0 {
		tip = headroom
	}

	return required.Add(required, tip)
}

// saturatingAdd returns a+b, or math.MaxUint64 when the sum does not fit, so that a
// wrapped gas total can never pass a cap.
func saturatingAdd(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return math.MaxUint64
	}

	return sum
}

// saturatingMul returns a*b, or math.MaxUint64 when the product does not fit.
func saturatingMul(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}

	return lo
}

// valueCost returns the static charge for a value-bearing frame.
func (tx *FrameTx) valueCost(frame *Frame) uint64 {
	if frame.Value == nil || frame.Value.IsZero() {
		return 0
	}

	if frame.Target == nil || *frame.Target == tx.Sender {
		return 0
	}

	return TxValueCost
}

// calldataCost returns the EIP-7976 weighted token cost of a byte string.
func calldataCost(data []byte) uint64 {
	return StandardTokenCost * weightedTokens(data)
}

// weightedTokens returns the EIP-7976 weighted token count of a byte string.
func weightedTokens(data []byte) uint64 {
	tokens := uint64(0)

	for _, b := range data {
		if b == 0 {
			tokens++
		} else {
			tokens += 4
		}
	}

	return tokens
}

// floorTokens returns the EIP-7976 floor token count of a byte string, which prices
// every byte alike.
func floorTokens(data []byte) uint64 {
	return uint64(len(data)) * StandardTokenCost
}

// jsonFrame is a frame as reported by JSON-RPC. EIP-8141 does not specify a JSON
// encoding, so every field is read in each spelling and each number format clients use:
// a quantity string or a bare JSON number, which nethermind writes for a frame's mode and
// flags where the others quote them.
type jsonFrame struct {
	Mode   *flexUint64     `json:"mode"`
	Flags  *flexUint64     `json:"flags"`
	To     *common.Address `json:"to"`
	Target *common.Address `json:"target"`
	Value  *hexutil.Big    `json:"value"`
	Data   *hexutil.Bytes  `json:"data"`

	// The execution gas limit follows whichever name the client gives the dimension:
	// gasLimit for reth and ethrex, executionGasLimit for nethermind, matching the
	// executionGasUsed it reports on a receipt; executionGas for some ethrex builds.
	GasLimit          *flexUint64 `json:"gasLimit"`
	ExecutionGasLimit *flexUint64 `json:"executionGasLimit"`
	ExecutionGas      *flexUint64 `json:"executionGas"`

	// ethrex has shipped both spellings of the state gas limit. Reading only one of
	// them decodes every frame from the other build with a state limit of zero and
	// nothing says so, which changes the transaction's hash on re-encoding.
	StateLimit    *flexUint64 `json:"stateLimit"`
	StateGasLimit *flexUint64 `json:"stateGasLimit"`
	StateGas      *flexUint64 `json:"stateGas"`
}

// executionLimit returns whichever spelling the client used.
func (f *jsonFrame) executionLimit() uint64 {
	switch {
	case f.GasLimit != nil:
		return uint64(*f.GasLimit)
	case f.ExecutionGasLimit != nil:
		return uint64(*f.ExecutionGasLimit)
	}

	return flexValue(f.ExecutionGas)
}

// stateLimit returns whichever spelling the client used.
func (f *jsonFrame) stateLimit() uint64 {
	if f.StateLimit != nil {
		return uint64(*f.StateLimit)
	}

	if f.StateGasLimit != nil {
		return uint64(*f.StateGasLimit)
	}

	return flexValue(f.StateGas)
}

// jsonFrameSignature is a signature entry as reported by JSON-RPC.
type jsonFrameSignature struct {
	Scheme    *flexUint64    `json:"scheme"`
	Signer    *hexutil.Bytes `json:"signer"`
	Msg       *hexutil.Bytes `json:"msg"`
	Signature *hexutil.Bytes `json:"signature"`
}

// jsonFrameTx holds the frame-specific fields of a JSON-RPC transaction object.
type jsonFrameTx struct {
	Sender     *common.Address       `json:"sender"`
	MaxFee     *hexutil.Big          `json:"maxFee"`
	NonceKeys  []*hexutil.Big        `json:"nonceKeys"`
	NonceSeq   *flexUint64           `json:"nonceSeq"`
	Frames     []*jsonFrame          `json:"frames"`
	Signatures []*jsonFrameSignature `json:"signatures"`
}

// DecodeJSONTx populates a frame transaction from a JSON-RPC transaction object.
//
// Blob sidecars are not part of the JSON-RPC representation.
func (tx *FrameTx) DecodeJSONTx(fields *JSONTxFields) error {
	var dec jsonFrameTx
	if err := json.Unmarshal(fields.Raw, &dec); err != nil {
		return err
	}

	if len(dec.Frames) == 0 {
		return errors.New("frame transaction object carries no frames")
	}

	// The envelope shape is inferred from which fields the node reported, so that
	// re-encoding reproduces the transaction the chain actually carried.
	tx.Extensions = 0
	if hasJSONField(fields.Raw, "nonceKeys") {
		tx.Extensions |= FrameExtKeyedNonces
	}

	// The ProofFrames revision has no signature list; a PROOF frame implies it too.
	tx.ProofFrames = !hasJSONField(fields.Raw, "signatures")
	for _, frame := range dec.Frames {
		if FrameMode(flexValue(frame.Mode)) == FrameModeProof {
			tx.ProofFrames = true
		}
	}

	tx.ChainID = jsonU256(fields.ChainID)

	// Clients report the EIP-8250 sequence as "nonce"; "nonceSeq" is what EncodeJSONTx
	// writes, so accept both.
	tx.NonceSeq = jsonUint64(fields.Nonce)
	if dec.NonceSeq != nil {
		tx.NonceSeq = uint64(*dec.NonceSeq)
	}

	// A max_fee budget is reported as "maxFee" in place of the per-gas caps. A node that
	// reports neither leaves the layout, and with it the hash, undecidable.
	switch {
	case dec.MaxFee != nil:
		tx.LegacyFees = false
		tx.Fees = FrameFees{
			MaxFee:    jsonU256(dec.MaxFee),
			GasTipCap: jsonU256(fields.MaxPriorityFeePerGas),
		}
	case fields.MaxFeePerGas != nil:
		tx.LegacyFees = true
		tx.Fees = FrameFees{
			GasTipCap:  jsonU256(fields.MaxPriorityFeePerGas),
			GasFeeCap:  jsonU256(fields.MaxFeePerGas),
			BlobFeeCap: jsonU256(fields.MaxFeePerBlobGas),
		}
	default:
		return errors.New("frame transaction object carries neither maxFee nor maxFeePerGas")
	}
	tx.BlobHashes = fields.BlobVersionedHashes

	// The sender is an explicit field; fall back to the generic "from" when a client
	// reports only that.
	switch {
	case dec.Sender != nil:
		tx.Sender = *dec.Sender
	case fields.From != nil:
		tx.Sender = *fields.From
	default:
		return errors.New("frame transaction object carries no sender")
	}

	if tx.HasKeyedNonces() {
		// An empty list stays empty: it is the legacy form, and a decoded transaction
		// must re-encode to the hash the chain carried.
		tx.NonceKeys = make([]*uint256.Int, 0, len(dec.NonceKeys))
		for _, key := range dec.NonceKeys {
			tx.NonceKeys = append(tx.NonceKeys, jsonU256(key))
		}
	} else {
		tx.NonceKeys = nil
		tx.NonceSeq = jsonUint64(fields.Nonce)
	}

	tx.Frames = make([]*Frame, 0, len(dec.Frames))

	for _, frame := range dec.Frames {
		target := frame.Target
		if target == nil {
			target = frame.To
		}

		tx.Frames = append(tx.Frames, &Frame{
			Mode:   FrameMode(flexValue(frame.Mode)),
			Flags:  uint8(flexValue(frame.Flags)),
			Target: copyAddressPtr(target),
			Limits: FrameLimits{
				Execution: frame.executionLimit(),
				State:     frame.stateLimit(),
			},
			Value: jsonU256(frame.Value),
			Data:  jsonBytes(frame.Data),
		})
	}

	if tx.ProofFrames {
		tx.Signatures = nil

		return nil
	}

	tx.Signatures = make([]*FrameSignature, 0, len(dec.Signatures))

	for i, sig := range dec.Signatures {
		signer := jsonBytes(sig.Signer)
		if len(signer) != 0 && len(signer) != common.AddressLength {
			return fmt.Errorf("frame signature %d: signer must be empty or %d bytes, got %d",
				i, common.AddressLength, len(signer))
		}

		entry := &FrameSignature{
			Scheme:    FrameSigScheme(flexValue(sig.Scheme)),
			Signer:    signer,
			Msg:       jsonBytes(sig.Msg),
			Signature: jsonBytes(sig.Signature),
		}

		tx.Signatures = append(tx.Signatures, entry)
	}

	return nil
}

// EncodeJSONTx adds the frame transaction's fields, using the key names its decoder
// reads back. A frame transaction has no single recipient, so "to" is dropped.
func (tx *FrameTx) EncodeJSONTx(fields map[string]any) {
	delete(fields, "to")
	delete(fields, "nonce")

	fields["sender"] = tx.Sender
	fields["chainId"] = (*hexutil.Big)(tx.GetChainID())
	fields["maxPriorityFeePerGas"] = (*hexutil.Big)(tx.GetGasTipCap())
	fields["blobVersionedHashes"] = tx.BlobHashes

	if tx.LegacyFees {
		fields["maxFeePerGas"] = (*hexutil.Big)(tx.GetGasFeeCap())
		fields["maxFeePerBlobGas"] = (*hexutil.Big)(tx.GetBlobGasFeeCap())
	} else {
		fields["maxFee"] = (*hexutil.Big)(tx.GetMaxFee())
	}

	if tx.HasKeyedNonces() {
		nonceKeys := make([]*hexutil.Big, 0, len(tx.NonceKeys))
		for _, key := range tx.NonceKeys {
			nonceKeys = append(nonceKeys, (*hexutil.Big)(u256ToBig(key)))
		}

		fields["nonceKeys"] = nonceKeys
		fields["nonceSeq"] = hexutil.Uint64(tx.NonceSeq)
	} else {
		fields["nonce"] = hexutil.Uint64(tx.NonceSeq)
	}

	frames := make([]map[string]any, 0, len(tx.Frames))

	for _, frame := range tx.Frames {
		frames = append(frames, map[string]any{
			"mode":       hexutil.Uint64(frame.Mode),
			"flags":      hexutil.Uint64(frame.Flags),
			"to":         frame.Target,
			"gasLimit":   hexutil.Uint64(frame.Limits.Execution),
			"stateLimit": hexutil.Uint64(frame.Limits.State),
			"value":      (*hexutil.Big)(u256ToBig(frame.Value)),
			"data":       hexutil.Bytes(frame.Data),
		})
	}

	fields["frames"] = frames

	if tx.ProofFrames {
		return
	}

	signatures := make([]map[string]any, 0, len(tx.Signatures))

	for _, sig := range tx.Signatures {
		entry := map[string]any{
			"scheme":    hexutil.Uint64(sig.Scheme),
			"msg":       hexutil.Bytes(sig.Msg),
			"signature": hexutil.Bytes(sig.Signature),
			"signer":    nil,
		}

		if len(sig.Signer) == 20 {
			entry["signer"] = common.BytesToAddress(sig.Signer)
		}

		signatures = append(signatures, entry)
	}

	fields["signatures"] = signatures
}
