package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

// EIP-8141 PROOF frames, as of EIP-8141@d44d2fd4 (hegota-devnet-0).
//
// A proof frame asserts the claim (verifier, key, msg): its target is the verifier and
// its data is key (32 bytes) || msg (32 bytes) || proof. A zero msg stands for the
// canonical signature hash. Proof frames lead the frame list and carry zero flags.
const (
	ProofClaimLength = 64

	Secp256k1ProofLength       = 65                                                      // v || r || s, v the recovery id 0 or 1
	P256ProofLength            = 128                                                     // r || s || qx || qy
	LeanSphincsPublicKeyLength = leansphincs.PublicKeySize                               // 36 bytes: PK.seed || PK.root
	LeanSphincsSignatureLength = leansphincs.SignatureSize                               // 5646 bytes: leanSPHINCS signature
	LeanSphincsProofLength     = LeanSphincsPublicKeyLength + LeanSphincsSignatureLength // 5682 bytes: pk || signature

	Secp256k1VerifierGas   = 3_000
	P256VerifierGas        = 6_900
	LeanSphincsVerifierGas = 21_200

	// ProtocolVerifierEntryGas is a proof frame's warm access charge for a protocol
	// verifier, which its execution budget has to cover on top of the verifier's cost.
	ProtocolVerifierEntryGas = 100
)

// Protocol verifier addresses. They are provisional devnet assignments.
var (
	Secp256k1Verifier   = common.HexToAddress("0x81a1")
	P256Verifier        = common.HexToAddress("0x81a2")
	LeanSphincsVerifier = common.HexToAddress("0x81a3")
)

// ProtocolVerifierName names a protocol verifier, and reports false for any other
// address.
func ProtocolVerifierName(addr common.Address) (string, bool) {
	switch addr {
	case Secp256k1Verifier:
		return "SECP256K1", true
	case P256Verifier:
		return "P256", true
	case LeanSphincsVerifier:
		return "LEANSPHINCS", true
	}

	return "", false
}

// protocolVerifierCost returns a protocol verifier's gas and proof length.
func protocolVerifierCost(addr common.Address) (gas uint64, proofLength int, ok bool) {
	switch addr {
	case Secp256k1Verifier:
		return Secp256k1VerifierGas, Secp256k1ProofLength, true
	case P256Verifier:
		return P256VerifierGas, P256ProofLength, true
	case LeanSphincsVerifier:
		return LeanSphincsVerifierGas, LeanSphincsProofLength, true
	}

	return 0, 0, false
}

// ProofFrame builds a proof frame claiming (verifier, key, msg) with the given proof. A
// zero msg claims the canonical signature hash.
func ProofFrame(verifier common.Address, key, msg common.Hash, proof []byte, executionGas uint64) *Frame {
	data := make([]byte, 0, ProofClaimLength+len(proof))
	data = append(append(append(data, key[:]...), msg[:]...), proof...)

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
// costs. Sign it with SignProof, SignProofP256, SignProofLeanSphincs or SignProofWith.
func ProtocolProofFrame(verifier common.Address, key, msg common.Hash) (*Frame, error) {
	gas, proofLength, ok := protocolVerifierCost(verifier)
	if !ok {
		return nil, fmt.Errorf("%s is not a protocol verifier", verifier)
	}

	return ProofFrame(verifier, key, msg, make([]byte, proofLength), ProtocolVerifierEntryGas+gas), nil
}

// Secp256k1ProofFrame builds the unsigned proof frame of signer's secp256k1 signature
// over the canonical signature hash, which a VERIFY frame running the default code
// tests for.
func Secp256k1ProofFrame(signer common.Address) *Frame {
	frame, _ := ProtocolProofFrame(Secp256k1Verifier, common.BytesToHash(signer.Bytes()), common.Hash{})

	return frame
}

// LeanSphincsProofFrame builds the unsigned proof frame of a leanSPHINCS signature over
// the canonical signature hash under publicKeyHash (keccak256(pk)), which an account
// tests for with HASCLAIM. Its data is key[32] || msg[32] || pk[36] || sig[5646]
// (5,746 bytes total). Sign it with SignProofLeanSphincs.
func LeanSphincsProofFrame(publicKeyHash common.Hash) *Frame {
	frame, _ := ProtocolProofFrame(LeanSphincsVerifier, publicKeyHash, common.Hash{})

	return frame
}

// IsProof reports whether the frame is a proof frame.
func (f *Frame) IsProof() bool { return f.Mode == FrameModeProof }

// ProofClaim splits a proof frame's data into key, msg and proof as written: a zero msg
// is not resolved. It reports false for any other frame or a data too short to hold a
// claim.
func (f *Frame) ProofClaim() (key, msg common.Hash, proof []byte, ok bool) {
	if !f.IsProof() || len(f.Data) < ProofClaimLength {
		return common.Hash{}, common.Hash{}, nil, false
	}

	return common.BytesToHash(f.Data[:32]), common.BytesToHash(f.Data[32:64]), f.Data[ProofClaimLength:], true
}

// ProofCount returns the number of leading proof frames.
func (tx *FrameTx) ProofCount() int {
	count := 0
	for count < len(tx.Frames) && tx.Frames[count].IsProof() {
		count++
	}

	return count
}

// elidedFrames returns the frames as the canonical signature hash includes them: each
// proof frame's data becomes [claim, len(proof)]. The other fields keep the encoding of
// Frame.
func (tx *FrameTx) elidedFrames() []any {
	frames := make([]any, len(tx.Frames))

	for i, frame := range tx.Frames {
		if !frame.IsProof() || len(frame.Data) < ProofClaimLength {
			frames[i] = frame

			continue
		}

		claim, proof := frame.Data[:ProofClaimLength], frame.Data[ProofClaimLength:]
		data := []any{claim, uint64(len(proof))}

		var target any = []byte{}
		if frame.Target != nil {
			target = *frame.Target
		}

		value := frame.Value
		if value == nil {
			value = new(uint256.Int)
		}

		frames[i] = []any{frame.Mode, frame.Flags, target, frame.Limits, value, data}
	}

	return frames
}

// IdentityHash returns the identifying hash of a frame transaction,
// keccak256(0x06 || rlp([sig_hash, witness_hash])), where witness_hash is keccak256 of
// the concatenated keccak256 digests of every proof frame's proof, in frame order.
func (tx *FrameTx) IdentityHash() (common.Hash, bool) {
	sigHash, err := tx.SigHash()
	if err != nil {
		return common.Hash{}, false
	}

	var digests []byte

	for _, frame := range tx.Frames {
		if frame.IsProof() {
			proof := []byte{}
			if len(frame.Data) > ProofClaimLength {
				proof = frame.Data[ProofClaimLength:]
			}

			digests = append(digests, crypto.Keccak256(proof)...)
		}
	}

	return prefixedRlpHash(FrameTxType, []any{sigHash, crypto.Keccak256Hash(digests)}), true
}

// frameDataCost prices a frame's data in the intrinsic cost. A proof is elided from the
// signature hash, so it is priced as if all non-zero.
func (tx *FrameTx) frameDataCost(frame *Frame) uint64 {
	if frame.IsProof() && len(frame.Data) >= ProofClaimLength {
		return StandardTokenCost * (weightedTokens(frame.Data[:ProofClaimLength]) + floorTokens(frame.Data[ProofClaimLength:]))
	}

	return calldataCost(frame.Data)
}

// validateProofFrames checks the static rules for PROOF frames: leading placement,
// flags, state budget, and claim shape.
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
			return fmt.Errorf("%w: proof frame %d data holds no claim", ErrInvalidFrameTx, i)
		}

		if key == (common.Hash{}) {
			return fmt.Errorf("%w: proof frame %d has a zero key", ErrInvalidFrameTx, i)
		}
	}

	return nil
}

// proofDigest returns the message a proof frame's proof signs: its explicit msg, or the
// canonical signature hash for a zero msg.
func (tx *FrameTx) proofDigest(index int) (common.Hash, error) {
	if index < 0 || index >= len(tx.Frames) {
		return common.Hash{}, fmt.Errorf("frame index %d out of range", index)
	}

	_, msg, _, ok := tx.Frames[index].ProofClaim()
	if !ok {
		return common.Hash{}, fmt.Errorf("frame %d is not a proof frame with a claim", index)
	}

	// Signing fills in the budget the caps buy, whichever message the proof signs.
	if err := tx.DeriveMaxFee(); err != nil {
		return common.Hash{}, err
	}

	if msg != (common.Hash{}) {
		return msg, nil
	}

	return tx.SigHash()
}

// proofSigned reports whether a proof frame's proof is filled in: an unsigned one is
// the all-zero placeholder.
func proofSigned(frame *Frame) bool {
	_, _, proof, ok := frame.ProofClaim()

	return ok && len(proof) > 0 && !bytes.Equal(proof, make([]byte, len(proof)))
}

// SignProofWith fills in the proof of the proof frame at index with sign's signature of
// the frame's message. It is the hook for schemes this package does not sign itself,
// such as a contract verifier's: sign must return a proof of the placeholder's length.
func (tx *FrameTx) SignProofWith(index int, sign func(msg common.Hash) ([]byte, error)) error {
	digest, err := tx.proofDigest(index)
	if err != nil {
		return err
	}

	proof, err := sign(digest)
	if err != nil {
		return err
	}

	frame := tx.Frames[index]
	if want := len(frame.Data) - ProofClaimLength; len(proof) != want {
		return fmt.Errorf("proof frame %d: proof is %d bytes, the signature hash committed to %d", index, len(proof), want)
	}

	frame.Data = append(frame.Data[:ProofClaimLength:ProofClaimLength], proof...)

	return nil
}

// SignProof signs the secp256k1 proof frame at index with key, as v || r || s with v
// the recovery id.
func (tx *FrameTx) SignProof(index int, key *ecdsa.PrivateKey) error {
	return tx.SignProofWith(index, func(msg common.Hash) ([]byte, error) {
		raw, err := crypto.Sign(msg[:], key)
		if err != nil {
			return nil, err
		}

		return append([]byte{raw[64]}, raw[:64]...), nil
	})
}

// SignProofP256 signs the P256 proof frame at index with key, as r || s || qx || qy
// with a low s. It first sets the frame's key to the public key's address, which the
// signature hash covers.
func (tx *FrameTx) SignProofP256(index int, key *ecdsa.PrivateKey) error {
	if key.Curve != elliptic.P256() {
		return errors.New("key is not on the P-256 curve")
	}

	if index < 0 || index >= len(tx.Frames) || !tx.Frames[index].IsProof() || len(tx.Frames[index].Data) < ProofClaimLength {
		return fmt.Errorf("frame %d is not a proof frame with a claim", index)
	}

	signer := common.BytesToHash(P256Signer(key.X, key.Y).Bytes())
	copy(tx.Frames[index].Data[:32], signer[:])

	return tx.SignProofWith(index, func(msg common.Hash) ([]byte, error) {
		r, s, err := ecdsa.Sign(rand.Reader, key, msg[:])
		if err != nil {
			return nil, err
		}

		order := elliptic.P256().Params().N
		if s.Cmp(new(big.Int).Rsh(order, 1)) > 0 {
			s = new(big.Int).Sub(order, s)
		}

		raw := make([]byte, P256ProofLength)
		r.FillBytes(raw[0:32])
		s.FillBytes(raw[32:64])
		key.X.FillBytes(raw[64:96])
		key.Y.FillBytes(raw[96:128])

		return raw, nil
	})
}

// SignProofLeanSphincs signs the leanSPHINCS proof frame at index with key. It first sets
// the frame's claim key to keccak256(pk), which the signature hash covers, signs
// msg || 0x00000000 (36 bytes), and writes pk[36] || sig[5646] as the proof bytes.
func (tx *FrameTx) SignProofLeanSphincs(index int, key *leansphincs.Key) error {
	if index < 0 || index >= len(tx.Frames) || !tx.Frames[index].IsProof() || len(tx.Frames[index].Data) < ProofClaimLength {
		return fmt.Errorf("frame %d is not a proof frame with a claim", index)
	}

	publicKey := key.PublicKey()
	keyHash := crypto.Keccak256Hash(publicKey[:])
	copy(tx.Frames[index].Data[:32], keyHash[:])

	return tx.SignProofWith(index, func(msg common.Hash) ([]byte, error) {
		var padded [leansphincs.MessageSize]byte
		copy(padded[:32], msg[:])

		sig, err := key.Sign(padded[:])
		if err != nil {
			return nil, err
		}

		proof := make([]byte, 0, LeanSphincsProofLength)
		proof = append(proof, publicKey[:]...)
		proof = append(proof, sig...)

		return proof, nil
	})
}

// signProofFrames signs every unsigned secp256k1 proof frame whose key is key's address.
func (tx *FrameTx) signProofFrames(key *ecdsa.PrivateKey) error {
	signer := common.BytesToHash(crypto.PubkeyToAddress(key.PublicKey).Bytes())
	signed := 0

	for i, frame := range tx.Frames {
		frameKey, _, _, ok := frame.ProofClaim()
		if !ok || frame.Target == nil || *frame.Target != Secp256k1Verifier || frameKey != signer || proofSigned(frame) {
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
	sigHash, err := tx.SigHash()
	if err != nil {
		return err
	}

	for i, frame := range tx.Frames {
		key, msg, proof, ok := frame.ProofClaim()
		if !ok || frame.Target == nil {
			continue
		}

		if msg == (common.Hash{}) {
			msg = sigHash
		}

		switch *frame.Target {
		case Secp256k1Verifier:
			err = verifySecp256k1Proof(key, msg, proof)
		case P256Verifier:
			err = verifyP256Proof(key, msg, proof)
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

func verifySecp256k1Proof(key, msg common.Hash, proof []byte) error {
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

	pub, err := crypto.SigToPub(msg[:], append(append([]byte{}, proof[1:]...), proof[0]))
	if err != nil {
		return err
	}

	if common.BytesToHash(crypto.PubkeyToAddress(*pub).Bytes()) != key {
		return errors.New("signer does not match the key")
	}

	return nil
}

func verifyP256Proof(key, msg common.Hash, proof []byte) error {
	if len(proof) != P256ProofLength {
		return fmt.Errorf("P256 proof is %d bytes", len(proof))
	}

	r, s := new(big.Int).SetBytes(proof[0:32]), new(big.Int).SetBytes(proof[32:64])
	if err := validateCurveValues(0, r, s, elliptic.P256().Params().N); err != nil {
		return err
	}

	qx, qy := new(big.Int).SetBytes(proof[64:96]), new(big.Int).SetBytes(proof[96:128])
	if common.BytesToHash(P256Signer(qx, qy).Bytes()) != key {
		return errors.New("public key does not match the key")
	}

	// Parsing the uncompressed point 0x04 || qx || qy performs the on-curve check.
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{0x04}, proof[64:128]...))
	if err != nil {
		return fmt.Errorf("invalid P256 public key: %w", err)
	}

	if !ecdsa.Verify(pub, msg[:], r, s) {
		return errors.New("invalid P256 signature")
	}

	return nil
}

func verifyLeanSphincsProof(key, msg common.Hash, proof []byte) error {
	if len(proof) != LeanSphincsProofLength {
		return fmt.Errorf("leanSPHINCS proof is %d bytes", len(proof))
	}

	pk := proof[:LeanSphincsPublicKeyLength]
	sig := proof[LeanSphincsPublicKeyLength:]

	if crypto.Keccak256Hash(pk) != key {
		return errors.New("leanSPHINCS public key does not match the claimed key hash")
	}

	var padded [leansphincs.MessageSize]byte
	copy(padded[:32], msg[:])

	if !leansphincs.Verify(pk, padded[:], sig) {
		return errors.New("leanSPHINCS signature does not verify under the claimed key")
	}

	return nil
}
