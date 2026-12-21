package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// EIP-8141 frame transaction constants.
const (
	FrameTxType = 0x06

	FrameTxIntrinsicCost     = 9000 // EIPs#12966
	FrameTxPerFrameCost      = 475
	SignatureFloorGasPerByte = 48 // EIPs#12973: protocol-verifier signature floor
	MaxFrames                = 64
	ExpiryDataLength         = 8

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
	TxMaxGasLimit            = 16_777_216                 // EIP-7825
	TxValueCost              = 6_000                      // EIP-2780
	CostPerStateByte         = 1_530                      // EIP-8037
	StateBytesPerNewAccount  = 120                        // EIP-8037
	StateBytesPerStorageSet  = 64                         // EIP-8037
	StandardTokenCost        = 4                          // EIP-7976
	TotalCostFloorPerToken   = 16                         // EIP-7976
	FloorGasPerByte          = TotalCostFloorPerToken * 4 // 64, EIP-7976 / EIP-8141@4ac9c0fd
	SetDelegateDataLength    = 24                         // selector (4) || delegate (20), EIP-8141 / EIP-7851
	SetKeyMinDataLength      = 56                         // selector (4) || verifier (20) || key (32..64), EIPs#12975
	SetKeyMaxDataLength      = 88                         // selector (4) || verifier (20) || key (32..64), EIPs#12975
	SetSelfDelegateAccessGas = 100                        // WARM_ACCESS, EIP-7851
	SetSelfDelegateWriteGas  = 9_000                      // ACCOUNT_WRITE, EIP-7851
	StateBytesPerAuthBase    = 23                         // delegation indicator state bytes, EIP-8037
	GasPerBlob               = 131_072                    // EIP-4844
	VersionedHashVersionKZG  = 0x01                       // EIP-4844
	FrameBlobSidecarVersion1 = 1                          // EIP-7594 wrapper version
)

// Protocol-defined addresses.
var (
	// EntryPoint is the caller of DEFAULT and VERIFY mode frames.
	EntryPoint = common.HexToAddress("0x00000000000000000000000000000000000000aa")

	// ExpiryVerifier is the built-in deadline verifier predeploy.
	ExpiryVerifier = common.HexToAddress("0x81413f0cF12e9b6a49B1D0439E081c577D57FfFf")

	// NonceManager stores the keyed nonce sequences of EIP-8250.
	NonceManager = common.HexToAddress("0x8250968C12e01A19d6F667b9B2F3b3A4d0e51cB7")

	// RecentRootAddress stores the recent roots of EIP-8272.
	RecentRootAddress = common.HexToAddress("0x8272D9679689Ea2f307140CdF9002D27dC00Ffff")

	// SetDelegateSelector is the 4-byte prefix triggering EIP-8141's default-code
	// set-delegate operation (EIP-7851, EIPs#12853).
	SetDelegateSelector = [4]byte{0xca, 0x5e, 0xb5, 0xe1}

	// DefaultAccount is the reserved address standing for EIP-8141's native default code
	// (EIPs#12975, provisional devnet assignment).
	DefaultAccount = common.HexToAddress("0x8141")

	// SetKeySelector is keccak256("setKey(address,bytes)")[:4], triggering EIP-8141's
	// default-code set-key operation (EIPs#12975).
	SetKeySelector = [4]byte{0x32, 0x7e, 0xf5, 0x92}

	// KeySlot is the ERC-7201 storage location of the eip8141.key namespace where a
	// keyed default account stores verifier || len(key) || key (EIPs#12975).
	KeySlot = common.HexToHash("0x4cf110af0614b7abfdf5bfd60516d2af6541bc1d8bea938b4179b8d8c495c500")
)

// FrameMode is a frame's execution context.
type FrameMode uint8

// Frame modes.
const (
	FrameModeDefault FrameMode = 0 // caller is ENTRY_POINT
	FrameModeVerify  FrameMode = 1 // STATICCALL semantics, must not revert
	FrameModeSender  FrameMode = 2 // caller is tx.sender, may carry value
	FrameModeProof   FrameMode = 3 // leading proof frame (EIP-8141)

	// FrameModeAssert is EIP-7906's ASSERT mode: STATICCALL semantics with no
	// APPROVE exception, restricted to a trailing suffix of the frame list. Its
	// failure reverts the whole execution body rather than one atomic batch.
	FrameModeAssert FrameMode = 4

	// FrameModeDepVerify is EIP-8288's dependency verification mode: the frame runs no
	// code and its data declares dependencies the block's recursive STARK must prove.
	FrameModeDepVerify FrameMode = 5
)

// FrameExtensions records which protocol extensions a frame transaction uses.
//
// EIP-8141 reserves nonce_keys as an empty list in the 7-field payload, so EIP-8250
// shares the same wire layout and signature hash. FrameExtKeyedNonces controls whether
// EIP-8250's keyed nonce rules (non-empty nonce_keys, single-use MaxNonceSeq) and
// keyed-nonce gas accounting apply.
//
// EIP-8272 is not a payload extension: it verifies recent roots through a canonical
// VERIFY frame, so a chain running it changes nothing about the payload layout.
type FrameExtensions uint8

// Protocol extensions.
const (
	// FrameExtKeyedNonces enables EIP-8250 keyed nonces and their gas pricing.
	FrameExtKeyedNonces FrameExtensions = 1 << iota
)

// FrameExtAll enables every frame protocol extension.
const FrameExtAll = FrameExtKeyedNonces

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

// Frame flags. Bits 0-1 are the approval scope, bit 2 marks an atomic batch, and
// bit 6 marks an elided proof frame in the signature-hash preimage (EIPs#12882).
const (
	ApproveNone                = 0x0
	ApprovePayment             = 0x1
	ApproveExecution           = 0x2
	ApproveExecutionAndPayment = 0x3
	ApproveScopeMask           = 0x3
	AtomicBatchFlag            = 0x4
	ElidedFlag                 = 0x40
	FrameFlagsMask             = 0x7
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

// FrameFees holds a frame transaction's fee parameters.
//
// The wire carries fees = [max_fee, max_priority_fee_per_gas]. A builder may leave
// MaxFee nil and set GasFeeCap (and BlobFeeCap for blob transactions) instead: signing
// then fills in the budget they buy (see DeriveMaxFee).
type FrameFees struct {
	GasTipCap  *uint256.Int
	GasFeeCap  *uint256.Int
	BlobFeeCap *uint256.Int
	MaxFee     *uint256.Int `rlp:"-"`
}

// frameFeeBudget is the wire form of FrameFees.
type frameFeeBudget struct {
	MaxFee    *uint256.Int
	GasTipCap *uint256.Int
}

// FrameTx is an EIP-8141 frame transaction, with optional EIP-8250 keyed nonces.
//
// Its sender is an explicit field rather than something recovered from a signature,
// and leading PROOF frames carry signatures and cryptographic claims verified before
// validation frames execute.
//
// The 7-field payload always carries nonce_keys before nonce:
// [chain_id, nonce_keys, nonce, sender, frames, fees, blob_versioned_hashes].
// In base EIP-8141, nonce_keys is reserved and must be empty ([]), and nonce is the
// sender's account nonce. Under EIP-8250 (FrameExtKeyedNonces), non-empty nonce_keys
// select independent sequences in NONCE_MANAGER, and NonceSeq == MaxNonceSeq with a
// non-empty key set is the single-use form.
type FrameTx struct {
	ChainID    *uint256.Int
	NonceKeys  []*uint256.Int
	NonceSeq   uint64
	Sender     common.Address
	Frames     []*Frame
	Fees       FrameFees
	BlobHashes []common.Hash

	// Extensions selects active protocol extensions (see FrameExtensions). It is
	// chain-fork context and not encoded on the wire: generic DecodeTx and
	// UnmarshalJSONTx infer FrameExtKeyedNonces when NonceKeys is non-empty and leave
	// it 0 otherwise. Use DecodeFrameTxWithExtensions, WithExtensions, or the *For
	// methods when evaluating under a known chain fork.
	Extensions FrameExtensions `rlp:"-"`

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
// transactions on the wire. The canonical 7-field payload is carried raw so the
// wrapper can be decoded and checked before parsing the inner transaction.
type frameTxWithSidecar struct {
	Tx          rlp.RawValue
	Version     byte
	Blobs       []kzg4844.Blob
	Commitments []kzg4844.Commitment
	Proofs      []kzg4844.Proof
}

// frameEnvelope is the canonical 7-field EIP-8141 payload layout:
// [chain_id, nonce_keys, nonce, sender, frames, fees, blob_versioned_hashes].
type frameEnvelope struct {
	ChainID    *uint256.Int
	NonceKeys  []*uint256.Int
	NonceSeq   uint64
	Sender     common.Address
	Frames     []*Frame
	Fees       rlp.RawValue
	BlobHashes []common.Hash
}

// envelope returns the transaction payload fields in canonical RLP order.
func (tx *FrameTx) envelope() []any {
	return tx.envelopeWith(tx.Frames)
}

// envelopeWith returns the envelope with the frame list replaced, which is how the
// signature hash elides proof bytes.
func (tx *FrameTx) envelopeWith(frames any) []any {
	fees := &frameFeeBudget{MaxFee: tx.Fees.MaxFee, GasTipCap: tx.Fees.GasTipCap}

	return []any{tx.ChainID, tx.NonceKeys, tx.NonceSeq, tx.Sender, frames, fees, tx.BlobHashes}
}

// decodeEnvelope parses the 7-field EIP-8141 payload, inferring FrameExtKeyedNonces
// when nonce_keys is non-empty and leaving Extensions cleared otherwise.
func (tx *FrameTx) decodeEnvelope(b []byte) error {
	var env frameEnvelope
	if err := rlp.DecodeBytes(b, &env); err != nil {
		return err
	}

	tx.ChainID, tx.NonceKeys, tx.NonceSeq = env.ChainID, env.NonceKeys, env.NonceSeq
	tx.Sender, tx.Frames = env.Sender, env.Frames
	tx.BlobHashes = env.BlobHashes

	if len(env.NonceKeys) > 0 {
		tx.Extensions = FrameExtKeyedNonces
	} else {
		tx.Extensions = 0
	}

	return tx.decodeFees(env.Fees)
}

// decodeFees parses the 2-field fee budget list [max_fee, max_priority_fee_per_gas].
func (tx *FrameTx) decodeFees(b []byte) error {
	content, _, err := rlp.SplitList(b)
	if err != nil {
		return err
	}

	count, err := rlp.CountValues(content)
	if err != nil {
		return err
	}

	if count != 2 {
		return fmt.Errorf("%w: fee list has %d fields, expected 2", ErrInvalidFrameTx, count)
	}

	var fees frameFeeBudget
	if err := rlp.DecodeBytes(b, &fees); err != nil {
		return err
	}

	tx.Fees = FrameFees{MaxFee: fees.MaxFee, GasTipCap: fees.GasTipCap}

	return nil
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

// TxType returns the EIP-2718 type byte.
func (tx *FrameTx) TxType() byte { return FrameTxType }

// CopyTx returns a deep copy with all fields initialized. The sidecar is shared, as
// for blob transactions.
func (tx *FrameTx) CopyTx() TxData {
	cpy := &FrameTx{
		NonceSeq:   tx.NonceSeq,
		Sender:     tx.Sender,
		NonceKeys:  make([]*uint256.Int, len(tx.NonceKeys)),
		Frames:     make([]*Frame, len(tx.Frames)),
		BlobHashes: make([]common.Hash, len(tx.BlobHashes)),
		Extensions: tx.Extensions,
		Sidecar:    tx.Sidecar,
		ChainID:    new(uint256.Int),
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

// HasKeyedNonces reports whether EIP-8250 keyed nonces are enabled on the transaction,
// as opposed to base EIP-8141 where nonce_keys is reserved empty.
func (tx *FrameTx) HasKeyedNonces() bool {
	return tx.Extensions.Has(FrameExtKeyedNonces)
}

// WithExtensions binds the chain's active protocol extensions to the transaction and
// returns it. Use this after generic DecodeTx or UnmarshalJSONTx when evaluating gas
// or static validity under a specific fork's rules.
func (tx *FrameTx) WithExtensions(ext FrameExtensions) *FrameTx {
	tx.Extensions = ext

	return tx
}

// UsesLegacyNonce reports whether NonceSeq addresses the sender's ordinary account
// nonce, which is whenever NonceKeys is empty.
func (tx *FrameTx) UsesLegacyNonce() bool {
	return len(tx.NonceKeys) == 0
}

// UsesSingleUseNonce reports whether the transaction is in EIP-8250's single-use form:
// a non-empty key set with NonceSeq at MaxNonceSeq, which approval exhausts for good.
func (tx *FrameTx) UsesSingleUseNonce() bool {
	return tx.HasKeyedNonces() && len(tx.NonceKeys) > 0 && tx.NonceSeq == MaxNonceSeq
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
	maxGas := new(big.Int).SetUint64(tx.MaxGas())
	if maxGas.Sign() == 0 {
		return u256ToBig(tx.Fees.MaxFee)
	}

	perGas := new(big.Int).Add(u256ToBig(tx.Fees.MaxFee), maxGas)
	perGas.Sub(perGas, big.NewInt(1))

	return perGas.Div(perGas, maxGas)
}

// GetMaxFee returns the max_fee budget.
func (tx *FrameTx) GetMaxFee() *big.Int {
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

// GetBlobGasFeeCap returns zero: a max_fee budget pays blob gas from the same budget.
func (tx *FrameTx) GetBlobGasFeeCap() *big.Int {
	return new(big.Int)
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

// EncodePayload writes the canonical 7-field payload without the blob sidecar.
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

// DecodeFrameTxWithExtensions parses a canonical or network-encoded EIP-8141 frame
// transaction and binds ext explicitly (see FrameExtensions), keeping gas accounting
// and static validation consistent with the target chain fork.
func DecodeFrameTxWithExtensions(b []byte, ext FrameExtensions) (*Transaction, error) {
	if len(b) == 0 {
		return nil, errEmptyTypedTx
	}

	if b[0] != FrameTxType {
		return nil, fmt.Errorf("%w: expected type 0x%02x, got 0x%02x", ErrInvalidFrameTx, FrameTxType, b[0])
	}

	if len(b) <= 1 {
		return nil, errShortTypedTx
	}

	inner := &FrameTx{}
	if err := inner.DecodePayload(b[1:]); err != nil {
		return nil, err
	}

	inner.Extensions = ext

	tx := &Transaction{}
	tx.setDecoded(inner)

	return tx, nil
}

// SigHash40 returns the canonical 40-byte (320-bit) SHAKE256 signature hash:
// shake256(0x06 || rlp(elided_tx), 40).
//
// Each PROOF frame without ElidedFlag has ElidedFlag (0x40) set and its data replaced
// by claim || uint32be(len(proof)) (EIPs#12882). An unset max_fee is filled from the
// per-gas caps the same way signing will derive it.
func (tx *FrameTx) SigHash40() ([40]byte, error) {
	hashed := tx

	if tx.Fees.MaxFee == nil {
		maxFee, err := tx.budgetFromCaps()
		if err != nil {
			return [40]byte{}, err
		}

		derived := *tx
		derived.Fees.MaxFee = maxFee
		hashed = &derived
	}

	return prefixedRlpShake256(FrameTxType, hashed.envelopeWith(hashed.elidedFrames()))
}

// SigHash returns the canonical 32-byte signature hash, the first 32 bytes of SigHash40.
func (tx *FrameTx) SigHash() (common.Hash, error) {
	wide, err := tx.SigHash40()
	if err != nil {
		return common.Hash{}, err
	}

	return common.BytesToHash(wide[:32]), nil
}

// FullHash returns keccak256(0x06 || rlp(tx)), the full-payload hash covering all proofs
// used by the networking protocol (EIPs#12974).
func (tx *FrameTx) FullHash() common.Hash {
	return prefixedRlpHash(FrameTxType, tx.envelope())
}

// DeriveMaxFee sets an unset max_fee to the budget the per-gas caps buy: MaxGas at
// GasFeeCap plus the blob gas at BlobFeeCap. Signing calls it, since max_fee is part
// of the signature hash.
func (tx *FrameTx) DeriveMaxFee() error {
	if tx.Fees.MaxFee != nil {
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
	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(tx.MaxGas()), u256ToBig(tx.Fees.GasFeeCap))
	maxFee.Add(maxFee, tx.blobGasCost(u256ToBig(tx.Fees.BlobFeeCap)))

	converted, overflow := uint256.FromBig(maxFee)
	if overflow {
		return nil, fmt.Errorf("%w: max fee overflows 256 bits", ErrInvalidFrameTx)
	}

	return converted, nil
}

// SignPayload signs every unsigned secp256k1 PROOF frame whose key is key's address.
func (tx *FrameTx) SignPayload(chainID *big.Int, key *ecdsa.PrivateKey) error {
	if chainID != nil && chainID.Sign() != 0 {
		converted, overflow := uint256.FromBig(chainID)
		if overflow {
			return errors.New("chain id overflows 256 bits")
		}

		tx.ChainID = converted
	}

	return tx.signProofFrames(key)
}

// IntrinsicGas returns the transaction's intrinsic cost under tx.Extensions, which is
// derivable from the transaction fields alone and charged entirely in the execution
// dimension.
func (tx *FrameTx) IntrinsicGas() uint64 {
	return tx.IntrinsicGasFor(tx.Extensions)
}

// IntrinsicGasFor returns the transaction's intrinsic cost under the given protocol
// extensions. Use this when pricing a decoded transaction for a known chain fork
// without mutating tx.Extensions.
func (tx *FrameTx) IntrinsicGasFor(ext FrameExtensions) uint64 {
	gas := saturatingAdd(uint64(FrameTxIntrinsicCost), saturatingMul(uint64(len(tx.Frames)), FrameTxPerFrameCost))

	for _, frame := range tx.Frames {
		gas = saturatingAdd(gas, tx.frameDataCost(frame))
		gas = saturatingAdd(gas, tx.valueCost(frame))
	}

	gas = saturatingAdd(gas, calldataCost(tx.extensionCalldataFor(ext)))
	gas = saturatingAdd(gas, tx.DependencyProofGas())

	return saturatingAdd(gas, tx.keyedNonceAccessCostFor(ext))
}

// keyedNonceAccessCostFor returns EIP-8250's keyed_nonce_access_cost, charged in both
// the intrinsic cost and the calldata floor: KeyedNonceAccessCost per selected key.
// The account nonce (empty key set) and base EIP-8141 pay nothing.
func (tx *FrameTx) keyedNonceAccessCostFor(ext FrameExtensions) uint64 {
	if !ext.Has(FrameExtKeyedNonces) || len(tx.NonceKeys) == 0 {
		return 0
	}

	return saturatingMul(uint64(len(tx.NonceKeys)), KeyedNonceAccessCost)
}

// extensionCalldataFor returns the encoding EIP-8250 prices as transaction data:
// rlp(nonce_keys) || rlp(nonce_seq) (including when nonce_keys is empty). The keyed
// single-use sequence (len(nonce_keys) > 0 && nonce_seq == MaxNonceSeq) is exempt
// (EIPs#12534). Base EIP-8141 does not price nonce_keys or nonce as calldata.
func (tx *FrameTx) extensionCalldataFor(ext FrameExtensions) []byte {
	if !ext.Has(FrameExtKeyedNonces) {
		return nil
	}

	var buf bytes.Buffer

	if err := rlp.Encode(&buf, tx.NonceKeys); err != nil {
		return nil
	}

	if len(tx.NonceKeys) > 0 && tx.NonceSeq == MaxNonceSeq {
		return buf.Bytes()
	}

	if err := rlp.Encode(&buf, tx.NonceSeq); err != nil {
		return nil
	}

	return buf.Bytes()
}

// CalldataFloorGas returns the EIP-7976 floor cost of the transaction's data under
// tx.Extensions.
func (tx *FrameTx) CalldataFloorGas() uint64 {
	return tx.CalldataFloorGasFor(tx.Extensions)
}

// frameRLPLen returns the canonical RLP-encoded byte length of frame.
func frameRLPLen(frame *Frame) uint64 {
	f := *frame
	if f.Value == nil {
		f.Value = new(uint256.Int)
	}

	raw, err := rlp.EncodeToBytes(&f)
	if err != nil {
		return uint64(len(frame.Data))
	}

	return uint64(len(raw))
}

// CalldataFloorGasFor returns the EIP-7976 / EIP-8141 floor cost of the transaction
// under the given protocol extensions. Every RLP-encoded byte of every frame is priced
// at FloorGasPerByte (64), except the proof bytes of a PROOF frame targeting a protocol
// verifier (SECP256K1_VERIFIER or LEANSPHINCS_VERIFIER), which are priced at
// SignatureFloorGasPerByte (48, EIPs#12973). Per-frame and value-transfer charges belong
// only to the standard intrinsic side.
func (tx *FrameTx) CalldataFloorGasFor(ext FrameExtensions) uint64 {
	totalFrameBytes := uint64(0)
	signatureBytes := uint64(0)

	for _, frame := range tx.Frames {
		totalFrameBytes = saturatingAdd(totalFrameBytes, frameRLPLen(frame))
		signatureBytes = saturatingAdd(signatureBytes, protocolProofBytes(frame))
	}

	contentBytes := totalFrameBytes - signatureBytes

	gas := saturatingAdd(
		uint64(FrameTxIntrinsicCost),
		saturatingAdd(
			saturatingMul(FloorGasPerByte, contentBytes),
			saturatingMul(SignatureFloorGasPerByte, signatureBytes),
		),
	)
	gas = saturatingAdd(gas, tx.DependencyProofGas())

	if ext.Has(FrameExtKeyedNonces) {
		// EIP-8250 prices its nonce encoding alongside the other transaction data:
		// weighted tokens in the intrinsic cost, flat floor tokens here.
		gas = saturatingAdd(gas, tx.keyedNonceAccessCostFor(ext))
		gas = saturatingAdd(gas, saturatingMul(TotalCostFloorPerToken, floorTokens(tx.extensionCalldataFor(ext))))
	}

	return gas
}

// ExecutionGas returns the intrinsic cost plus the declared frame execution budgets
// under tx.Extensions, which is the transaction's reservation against the block
// execution gas dimension.
func (tx *FrameTx) ExecutionGas() uint64 {
	return tx.ExecutionGasFor(tx.Extensions)
}

// ExecutionGasFor returns the transaction's execution gas reservation under the given
// protocol extensions.
func (tx *FrameTx) ExecutionGasFor(ext FrameExtensions) uint64 {
	gas := tx.IntrinsicGasFor(ext)

	for _, frame := range tx.Frames {
		gas = saturatingAdd(gas, frame.Limits.Execution)
	}

	if floor := tx.CalldataFloorGasFor(ext); floor > gas {
		return floor
	}

	return gas
}

// MaxGas returns the maximum gas the transaction can consume across both dimensions
// under tx.Extensions.
func (tx *FrameTx) MaxGas() uint64 {
	return tx.MaxGasFor(tx.Extensions)
}

// MaxGasFor returns the maximum gas the transaction can consume across both dimensions
// under the given protocol extensions.
func (tx *FrameTx) MaxGasFor(ext FrameExtensions) uint64 {
	standard := tx.IntrinsicGasFor(ext)
	stateGas := tx.GetStateGas()

	for _, frame := range tx.Frames {
		standard = saturatingAdd(standard, frame.Limits.Execution)
	}

	standard = saturatingAdd(standard, stateGas)

	if floor := saturatingAdd(tx.CalldataFloorGasFor(ext), stateGas); floor > standard {
		return floor
	}

	return standard
}

// MaxCost returns the amount the payer is charged up front when payment is approved at
// the given base fees: the worst-case base fee charge plus the largest tip the budget
// leaves room for. A transaction whose max_fee is below that charge is invalid at these
// base fees and reports nil.
func (tx *FrameTx) MaxCost(baseFee, blobBaseFee *big.Int) *big.Int {
	maxGas := new(big.Int).SetUint64(tx.MaxGas())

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

// jsonFrameTx holds the frame-specific fields of a JSON-RPC transaction object.
type jsonFrameTx struct {
	Sender    *common.Address `json:"sender"`
	MaxFee    *hexutil.Big    `json:"maxFee"`
	NonceKeys []*hexutil.Big  `json:"nonceKeys"`
	NonceSeq  *flexUint64     `json:"nonceSeq"`
	Frames    []*jsonFrame    `json:"frames"`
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

	if hasJSONField(fields.Raw, "signatures") {
		return errors.New("frame transaction object carries unsupported legacy signatures field")
	}

	if dec.MaxFee == nil {
		return errors.New("frame transaction object carries no maxFee")
	}

	tx.ChainID = jsonU256(fields.ChainID)

	// Clients report the sequence as "nonce"; "nonceSeq" is also accepted.
	tx.NonceSeq = jsonUint64(fields.Nonce)
	if dec.NonceSeq != nil {
		tx.NonceSeq = uint64(*dec.NonceSeq)
	}

	tx.Fees = FrameFees{
		MaxFee:    jsonU256(dec.MaxFee),
		GasTipCap: jsonU256(fields.MaxPriorityFeePerGas),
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

	if len(dec.NonceKeys) > 0 {
		tx.Extensions = FrameExtKeyedNonces
		tx.NonceKeys = make([]*uint256.Int, 0, len(dec.NonceKeys))
		for _, key := range dec.NonceKeys {
			tx.NonceKeys = append(tx.NonceKeys, jsonU256(key))
		}
	} else {
		tx.Extensions = 0
		tx.NonceKeys = nil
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

	return nil
}

// EncodeJSONTx adds the frame transaction's fields, using the key names its decoder
// reads back. A frame transaction has no single recipient, so "to" is dropped.
func (tx *FrameTx) EncodeJSONTx(fields map[string]any) {
	delete(fields, "to")

	fields["sender"] = tx.Sender
	fields["chainId"] = (*hexutil.Big)(tx.GetChainID())
	fields["maxFee"] = (*hexutil.Big)(tx.GetMaxFee())
	fields["maxPriorityFeePerGas"] = (*hexutil.Big)(tx.GetGasTipCap())
	fields["blobVersionedHashes"] = tx.BlobHashes

	nonceKeys := make([]*hexutil.Big, 0, len(tx.NonceKeys))
	for _, key := range tx.NonceKeys {
		nonceKeys = append(nonceKeys, (*hexutil.Big)(u256ToBig(key)))
	}

	fields["nonceKeys"] = nonceKeys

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
}
