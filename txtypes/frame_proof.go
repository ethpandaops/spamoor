package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

// EIP-8141 PROOF frames for hegota-devnet-1 (EIPs@d2bd6d42 + #12932, #12972-#12975).
//
// A proof frame asserts the claim (verifier, key, msg): its target is the verifier and
// its data is k (1 byte) || m (1 byte) || key (k bytes) || msg (m bytes) || proof, with
// 32 <= k <= 64 and 32 <= m <= 64 and non-zero key. A zero msg of length 32 or 40 stands
// for the canonical SHAKE256 signature hash of the same length. Proof frames lead the
// frame list and carry zero flags.
const (
	MinProofFieldLength = 32
	MaxProofFieldLength = 64
	MinProofClaimLength = 2 + MinProofFieldLength + MinProofFieldLength // 66 bytes
	MaxProofClaimLength = 2 + MaxProofFieldLength + MaxProofFieldLength // 130 bytes

	Secp256k1KeyLength   = 32
	Secp256k1MsgLength   = 32
	Secp256k1ClaimLength = 2 + Secp256k1KeyLength + Secp256k1MsgLength // 66 bytes
	Secp256k1ProofLength = 65                                          // v || r || s, v the recovery id 0 or 1

	LeanSphincsPublicKeyLength = leansphincs.PublicKeySize                                 // 40 bytes: PK.seed || PK.root
	LeanSphincsMessageLength   = leansphincs.MessageSize                                   // 40 bytes: unpadded wide sig hash
	LeanSphincsClaimLength     = 2 + LeanSphincsPublicKeyLength + LeanSphincsMessageLength // 82 bytes
	LeanSphincsSignatureLength = leansphincs.SignatureSize                                 // 6772 bytes: leanSPHINCS signature
	LeanSphincsProofLength     = LeanSphincsSignatureLength                                // 6772 bytes: signature (pk sits in claim)

	Secp256k1VerifierGas   = 3_000
	LeanSphincsVerifierGas = 23_500 // EIPs#12932

	// ProtocolVerifierEntryGas is a proof frame's warm access charge for a protocol
	// verifier, which its execution budget has to cover on top of the verifier's cost.
	ProtocolVerifierEntryGas = 100
)

// Protocol verifier addresses. They are provisional devnet assignments.
var (
	Secp256k1Verifier   = common.HexToAddress("0x81a1")
	LeanSphincsVerifier = common.HexToAddress("0x81a3")
)

// ProtocolVerifierName names a protocol verifier, and reports false for any other
// address.
func ProtocolVerifierName(addr common.Address) (string, bool) {
	switch addr {
	case Secp256k1Verifier:
		return "SECP256K1", true
	case LeanSphincsVerifier:
		return "LEANSPHINCS", true
	}

	return "", false
}

// protocolVerifierSpec returns a protocol verifier's gas and expected (key, msg, proof) lengths.
func protocolVerifierSpec(addr common.Address) (gas uint64, keyLen, msgLen, proofLen int, ok bool) {
	switch addr {
	case Secp256k1Verifier:
		return Secp256k1VerifierGas, Secp256k1KeyLength, Secp256k1MsgLength, Secp256k1ProofLength, true
	case LeanSphincsVerifier:
		return LeanSphincsVerifierGas, LeanSphincsPublicKeyLength, LeanSphincsMessageLength, LeanSphincsProofLength, true
	}

	return 0, 0, 0, 0, false
}

// ProofClaimLength returns the byte length of the encoded claim prefix (2 + k + m) in a
// PROOF frame's data if k and m lie in [32, 64] and data is long enough to hold them.
// It does not check whether key is non-zero; validateProofFrames checks that separately.
func ProofClaimLength(data []byte) (int, bool) {
	if len(data) < 2 {
		return 0, false
	}

	k, m := int(data[0]), int(data[1])
	if k < MinProofFieldLength || k > MaxProofFieldLength || m < MinProofFieldLength || m > MaxProofFieldLength {
		return 0, false
	}

	end := 2 + k + m
	if len(data) < end {
		return 0, false
	}

	return end, true
}

// isAllZero reports whether every byte in b is zero.
func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}

	return true
}

// isSigHashPlaceholder reports whether msg is a zero sentinel standing for the canonical
// signature hash of length 32 or 40. Every other message, including all-zero messages of
// other lengths, is literal.
func isSigHashPlaceholder(msg []byte) bool {
	return (len(msg) == 32 || len(msg) == 40) && isAllZero(msg)
}

// ResolveProofClaim resolves the claim prefix of a PROOF frame's data against sigHash40,
// matching EIP-8141's resolve_claim(data, sig_hash_40). It returns false if the claim is
// malformed or its key is all zero bytes.
func ResolveProofClaim(data []byte, sigHash40 [40]byte) ([]byte, bool) {
	end, ok := ProofClaimLength(data)
	if !ok {
		return nil, false
	}

	k := int(data[0])
	key := data[2 : 2+k]
	if isAllZero(key) {
		return nil, false
	}

	resolved := make([]byte, end)
	copy(resolved, data[:end])

	msg := resolved[2+k : end]
	if isSigHashPlaceholder(msg) {
		copy(msg, sigHash40[:len(msg)])
	}

	return resolved, true
}

// ProofFrame builds a proof frame claiming (verifier, key, msg) with the given proof,
// encoding data as len(key) || len(msg) || key || msg || proof. A zero msg of length 32
// or 40 claims the canonical signature hash of that length.
func ProofFrame(verifier common.Address, key, msg, proof []byte, executionGas uint64) *Frame {
	data := make([]byte, 0, 2+len(key)+len(msg)+len(proof))
	data = append(data, byte(len(key)), byte(len(msg)))
	data = append(data, key...)
	data = append(data, msg...)
	data = append(data, proof...)

	return &Frame{
		Mode:   FrameModeProof,
		Flags:  ApproveNone,
		Target: &verifier,
		Limits: FrameLimits{Execution: executionGas},
		Value:  new(uint256.Int),
		Data:   data,
	}
}

// ProtocolProofFrame builds an unsigned proof frame for a protocol verifier: the proof
// is a zero placeholder of the verifier's proof length, which prices and hashes the
// same as the signature that replaces it, and the budget is exactly what the verifier
// costs. Sign it with SignProof, SignProofLeanSphincs or SignProofWith.
func ProtocolProofFrame(verifier common.Address, key, msg []byte) (*Frame, error) {
	gas, keyLen, msgLen, proofLen, ok := protocolVerifierSpec(verifier)
	if !ok {
		return nil, fmt.Errorf("%s is not a protocol verifier", verifier)
	}

	if len(key) != keyLen {
		return nil, fmt.Errorf("%s key is %d bytes, want %d", verifier, len(key), keyLen)
	}

	if len(msg) != msgLen {
		return nil, fmt.Errorf("%s msg is %d bytes, want %d", verifier, len(msg), msgLen)
	}

	return ProofFrame(verifier, key, msg, make([]byte, proofLen), ProtocolVerifierEntryGas+gas), nil
}

// Secp256k1ProofFrame builds the unsigned proof frame of signer's secp256k1 signature
// over the 32-byte canonical signature hash, which a VERIFY frame running the default
// code tests for.
func Secp256k1ProofFrame(signer common.Address) *Frame {
	var key [Secp256k1KeyLength]byte
	copy(key[12:], signer.Bytes())

	var zeroMsg [Secp256k1MsgLength]byte

	frame, _ := ProtocolProofFrame(Secp256k1Verifier, key[:], zeroMsg[:])

	return frame
}

// LeanSphincsProofFrame builds the unsigned proof frame of a 160-bit leanSPHINCS
// signature over the 40-byte canonical signature hash under the 40-byte publicKey
// (PK.seed || PK.root). Its data is 0x28 || 0x28 || pk[40] || zeros[40] || sig[6772]
// (6,854 bytes total). Sign it with SignProofLeanSphincs.
func LeanSphincsProofFrame(publicKey [leansphincs.PublicKeySize]byte) *Frame {
	var zeroMsg [LeanSphincsMessageLength]byte

	frame, _ := ProtocolProofFrame(LeanSphincsVerifier, publicKey[:], zeroMsg[:])

	return frame
}

// IsProof reports whether the frame is a proof frame.
func (f *Frame) IsProof() bool { return f.Mode == FrameModeProof }

// ProofClaim splits a proof frame's data into key, msg and proof as written: a zero msg
// is not resolved. It reports false for any other frame or data whose length prefix is
// invalid or truncated.
func (f *Frame) ProofClaim() (key, msg, proof []byte, ok bool) {
	if !f.IsProof() {
		return nil, nil, nil, false
	}

	end, ok := ProofClaimLength(f.Data)
	if !ok {
		return nil, nil, nil, false
	}

	k := int(f.Data[0])

	return f.Data[2 : 2+k], f.Data[2+k : end], f.Data[end:], true
}

// ProofCount returns the number of leading proof frames.
func (tx *FrameTx) ProofCount() int {
	count := 0
	for count < len(tx.Frames) && tx.Frames[count].IsProof() {
		count++
	}

	return count
}

// elidedFrames returns the frames as the canonical signature hash includes them
// (EIPs#12882): each PROOF frame without ElidedFlag sets ElidedFlag (0x40) and replaces
// its data with claim || uint32be(len(proof)), keeping data an RLP byte string. A proof
// frame that already has ElidedFlag set is hashed unchanged.
func (tx *FrameTx) elidedFrames() []*Frame {
	frames := make([]*Frame, len(tx.Frames))

	for i, frame := range tx.Frames {
		if !frame.IsProof() || frame.Flags&ElidedFlag != 0 {
			frames[i] = frame

			continue
		}

		end, ok := ProofClaimLength(frame.Data)
		if !ok {
			frames[i] = frame

			continue
		}

		proofLen := len(frame.Data) - end
		elidedData := make([]byte, end+4)
		copy(elidedData, frame.Data[:end])
		binary.BigEndian.PutUint32(elidedData[end:], uint32(proofLen))

		elided := *frame
		elided.Flags |= ElidedFlag
		elided.Data = elidedData
		frames[i] = &elided
	}

	return frames
}

// IdentityHash returns the user-facing transaction hash of a frame transaction: its
// 32-byte canonical signature hash (EIPs#12974).
func (tx *FrameTx) IdentityHash() (common.Hash, bool) {
	sigHash, err := tx.SigHash()
	if err != nil {
		return common.Hash{}, false
	}

	return sigHash, true
}

// frameDataCost prices a frame's data in the intrinsic cost. A proof is elided from the
// signature hash, so it is priced as if all non-zero.
func (tx *FrameTx) frameDataCost(frame *Frame) uint64 {
	if frame.IsProof() {
		if end, ok := ProofClaimLength(frame.Data); ok {
			return StandardTokenCost * (weightedTokens(frame.Data[:end]) + floorTokens(frame.Data[end:]))
		}
	}

	return calldataCost(frame.Data)
}

// protocolProofBytes returns the number of proof bytes in a PROOF frame targeting a
// protocol verifier (SECP256K1_VERIFIER or LEANSPHINCS_VERIFIER), which EIPs#12973
// prices at SignatureFloorGasPerByte (48) instead of FloorGasPerByte (64).
func protocolProofBytes(frame *Frame) uint64 {
	if !frame.IsProof() || frame.Target == nil {
		return 0
	}

	if *frame.Target != Secp256k1Verifier && *frame.Target != LeanSphincsVerifier {
		return 0
	}

	end, ok := ProofClaimLength(frame.Data)
	if !ok {
		return 0
	}

	return uint64(len(frame.Data) - end)
}

// validateProofFrames checks the static rules for PROOF frames: leading placement,
// flags, state budget, and variable-length claim shape.
func (tx *FrameTx) validateProofFrames() error {
	for i, frame := range tx.Frames {
		if !frame.IsProof() {
			continue
		}

		if i > 0 && !tx.Frames[i-1].IsProof() {
			return fmt.Errorf("%w: proof frame %d does not lead the frame list", ErrInvalidFrameTx, i)
		}

		if frame.Flags != 0 {
			return fmt.Errorf("%w: proof frame %d sets flags 0x%02x", ErrInvalidFrameTx, i, frame.Flags)
		}

		if frame.Limits.State != 0 {
			return fmt.Errorf("%w: proof frame %d budgets state gas", ErrInvalidFrameTx, i)
		}

		key, _, _, ok := frame.ProofClaim()
		if !ok {
			return fmt.Errorf("%w: proof frame %d data holds no valid claim", ErrInvalidFrameTx, i)
		}

		if isAllZero(key) {
			return fmt.Errorf("%w: proof frame %d has a zero key", ErrInvalidFrameTx, i)
		}
	}

	return nil
}

// proofMessage returns the resolved message bytes a proof frame's proof signs: its
// literal msg, or the 32-byte / 40-byte canonical signature hash when msg is 32 or 40
// zero bytes.
func (tx *FrameTx) proofMessage(index int) ([]byte, error) {
	if index < 0 || index >= len(tx.Frames) {
		return nil, fmt.Errorf("frame index %d out of range", index)
	}

	_, msg, _, ok := tx.Frames[index].ProofClaim()
	if !ok {
		return nil, fmt.Errorf("frame %d is not a proof frame with a claim", index)
	}

	// Signing fills in the budget the caps buy, whichever message the proof signs.
	if err := tx.DeriveMaxFee(); err != nil {
		return nil, err
	}

	if isSigHashPlaceholder(msg) {
		wide, err := tx.SigHash40()
		if err != nil {
			return nil, err
		}

		return common.CopyBytes(wide[:len(msg)]), nil
	}

	return common.CopyBytes(msg), nil
}

// proofSigned reports whether a proof frame's proof is filled in: an unsigned one is
// the all-zero placeholder.
func proofSigned(frame *Frame) bool {
	_, _, proof, ok := frame.ProofClaim()

	return ok && len(proof) > 0 && !isAllZero(proof)
}

// SignProofWith fills in the proof of the proof frame at index with sign's signature of
// the frame's resolved message (32 or 40 bytes for signature-hash claims, or the literal
// msg length otherwise). sign must return a proof of the placeholder's length.
func (tx *FrameTx) SignProofWith(index int, sign func(msg []byte) ([]byte, error)) error {
	msg, err := tx.proofMessage(index)
	if err != nil {
		return err
	}

	proof, err := sign(msg)
	if err != nil {
		return err
	}

	frame := tx.Frames[index]
	claimEnd, _ := ProofClaimLength(frame.Data)

	if want := len(frame.Data) - claimEnd; len(proof) != want {
		return fmt.Errorf("proof frame %d: proof is %d bytes, the signature hash committed to %d", index, len(proof), want)
	}

	frame.Data = append(frame.Data[:claimEnd:claimEnd], proof...)

	return nil
}

// SignProof signs the secp256k1 proof frame at index with key, as v || r || s with v
// the recovery id.
func (tx *FrameTx) SignProof(index int, key *ecdsa.PrivateKey) error {
	return tx.SignProofWith(index, func(msg []byte) ([]byte, error) {
		if len(msg) != Secp256k1MsgLength {
			return nil, fmt.Errorf("secp256k1 message is %d bytes, want %d", len(msg), Secp256k1MsgLength)
		}

		raw, err := crypto.Sign(msg, key)
		if err != nil {
			return nil, err
		}

		return append([]byte{raw[64]}, raw[:64]...), nil
	})
}

// SignProofLeanSphincs signs the 160-bit leanSPHINCS proof frame at index with key. It
// first sets the frame's 40-byte claim key to PK.seed || PK.root (which the signature
// hash covers), signs the unpadded 40-byte resolved message, and writes the 6,772-byte
// signature as the proof bytes.
func (tx *FrameTx) SignProofLeanSphincs(index int, key *leansphincs.Key) error {
	if index < 0 || index >= len(tx.Frames) || !tx.Frames[index].IsProof() {
		return fmt.Errorf("frame %d is not a proof frame", index)
	}

	frame := tx.Frames[index]
	if len(frame.Data) < LeanSphincsClaimLength ||
		frame.Data[0] != LeanSphincsPublicKeyLength ||
		frame.Data[1] != LeanSphincsMessageLength {
		return fmt.Errorf("frame %d does not have a %d/%d-byte leanSPHINCS claim",
			index, LeanSphincsPublicKeyLength, LeanSphincsMessageLength)
	}

	publicKey := key.PublicKey()
	copy(frame.Data[2:2+LeanSphincsPublicKeyLength], publicKey[:])

	return tx.SignProofWith(index, func(msg []byte) ([]byte, error) {
		return key.Sign(msg)
	})
}

// signProofFrames signs every unsigned secp256k1 proof frame whose key is key's address.
func (tx *FrameTx) signProofFrames(key *ecdsa.PrivateKey) error {
	var signer [Secp256k1KeyLength]byte
	copy(signer[12:], crypto.PubkeyToAddress(key.PublicKey).Bytes())

	signed := 0

	for i, frame := range tx.Frames {
		frameKey, _, _, ok := frame.ProofClaim()
		if !ok || frame.Target == nil || *frame.Target != Secp256k1Verifier ||
			!bytes.Equal(frameKey, signer[:]) || proofSigned(frame) {
			continue
		}

		if err := tx.SignProof(i, key); err != nil {
			return err
		}

		signed++
	}

	if signed == 0 {
		return errors.New("frame transaction has no unsigned secp256k1 proof frame for this key")
	}

	return nil
}

// VerifyProofs checks the claim of every proof frame whose verifier is a protocol
// verifier, as a client evaluates them natively. Contract verifiers are not checked.
func (tx *FrameTx) VerifyProofs() error {
	sigHash40, err := tx.SigHash40()
	if err != nil {
		return err
	}

	for i, frame := range tx.Frames {
		key, rawMsg, proof, ok := frame.ProofClaim()
		if !ok || frame.Target == nil {
			continue
		}

		msg := rawMsg
		if isSigHashPlaceholder(rawMsg) {
			msg = sigHash40[:len(rawMsg)]
		}

		switch *frame.Target {
		case Secp256k1Verifier:
			err = verifySecp256k1Proof(key, msg, proof)
		case LeanSphincsVerifier:
			err = verifyLeanSphincsProof(key, msg, proof)
		default:
			continue
		}

		if err != nil {
			return fmt.Errorf("%w: proof frame %d: %v", ErrInvalidFrameTx, i, err)
		}
	}

	return nil
}

func verifySecp256k1Proof(key, msg, proof []byte) error {
	if len(key) != Secp256k1KeyLength || len(msg) != Secp256k1MsgLength {
		return fmt.Errorf("secp256k1 claim has key=%d msg=%d bytes, want 32/32", len(key), len(msg))
	}

	if len(proof) != Secp256k1ProofLength {
		return fmt.Errorf("secp256k1 proof is %d bytes", len(proof))
	}

	r, s := new(big.Int).SetBytes(proof[1:33]), new(big.Int).SetBytes(proof[33:65])
	if proof[0] > 1 {
		return errors.New("recovery id above 1")
	}

	if err := validateCurveValues(0, r, s, crypto.S256().Params().N); err != nil {
		return err
	}

	pub, err := crypto.SigToPub(msg, append(append([]byte{}, proof[1:]...), proof[0]))
	if err != nil {
		return err
	}

	var wantKey [Secp256k1KeyLength]byte
	copy(wantKey[12:], crypto.PubkeyToAddress(*pub).Bytes())

	if !bytes.Equal(wantKey[:], key) {
		return errors.New("signer does not match the key")
	}

	return nil
}

func verifyLeanSphincsProof(key, msg, proof []byte) error {
	if len(key) != LeanSphincsPublicKeyLength || len(msg) != LeanSphincsMessageLength {
		return fmt.Errorf("leanSPHINCS claim has key=%d msg=%d bytes, want %d/%d",
			len(key), len(msg), LeanSphincsPublicKeyLength, LeanSphincsMessageLength)
	}

	if len(proof) != LeanSphincsProofLength {
		return fmt.Errorf("leanSPHINCS proof is %d bytes, want %d", len(proof), LeanSphincsProofLength)
	}

	if !leansphincs.Verify(key, msg, proof) {
		return errors.New("leanSPHINCS signature does not verify under the claimed key")
	}

	return nil
}
