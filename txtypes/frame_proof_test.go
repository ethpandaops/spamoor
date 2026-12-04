package txtypes

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// proofVectors are PROOF-frame transactions built and signed by the execution-specs
// test framework (execution-specs#4123 updated to EIPs#12714@c7dc1a4), with the
// signature hash, transaction hash and intrinsic cost the bogota spec functions
// compute for them. The sender's key is 0x1111.
var proofVectors = []struct {
	name      string
	rlp       string
	sigHash   string
	hash      string
	intrinsic uint64
	floor     uint64
}{
	{
		name:      "secp256k1_sighash",
		rlp:       "0x06f8fd01809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f8d5f8a004809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e265600000000000000000000000000000000000000000000000000000000000000000047456f00f02fc1e6721160f4fe773f459bb568daf39581e5a817e0e1204e273b0bde7aaeecb4339c5e865ae6e4b4e2c6714847bfa4ca8bd0e5d2bde0af228fc9ce010380c8830186a083061a808080e30280940000000000000000000000000000000000001234c782c35083061a8080820102cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0xd1fcf2b6573192dbc070abb972908204be8f3ada6f3d9f43743b3d480d4a138b",
		hash:      "0x5e3bab9f36b853d3f4929cd2d2d1bb6f4db8e2fd1a9012143e061cbed1d5fc9c",
		intrinsic: 14993,
		floor:     21809,
	},
	{
		name:      "p256_explicit_committed_and_secp_sighash",
		rlp:       "0x06f901dd01809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f901b4f8a004809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e2656000000000000000000000000000000000000000000000000000000000000000000eab8aa54ff852eae9ff9e403b294975497fb5bd562f2428db69ef8720b84a7e20174680f729f095a2cf2923045c0d4aca3aae1d80f84bb23edd1fb0b4dace495f8df04089400000000000000000000000000000000000081a2c4821b588080b8c0000000000000000000000000a73f4844aa04f08e6b016fb629647911b9f017a8000000000000000000000000000000000000000000000000000000000000abcdbc7019d067e40290fa41c4f28cab84e33939ee7dd30b8aad4bd053e47d1c6cad297ac07c4e8885f7f0cbbb7c8bcc418cb89afd204814254fd83046334263d32d777a504460ae6b04448a2a2b0dbc949030e5b26ca7e0e47dc88ee8c20c8a45a446b2ab44cbb2a804912e9ba935c415e0d747e0e6219456c3095637e3743e3079ce010380c8830186a083061a808080e10280940000000000000000000000000000000000001234c782520883061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0xce848b61af4469b52acb44545f5cff55edad6880440d4474d8a02d6c5e631fb3",
		hash:      "0x84aa5331ba25a0a1ca7fc0c07c02e8bd482d194685d38bfb796095b9ff22b827",
		intrinsic: 18004,
		floor:     34444,
	},
	{
		name:      "contract_verifier",
		rlp:       "0x06f9016001809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f90137f8a004809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e2656000000000000000000000000000000000000000000000000000000000000000001974e4eee75dd0f9ca5201ff486e90587dddac75a0b3203020e51fa9640094207651651fd69cb63912c8c108d90c2e21f757c7b2f3f52914673018cbb5abfb3c0f862048094000000000000000000000000000000000000c0dec4829c408080b8430000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000abcd001122ce010380c8830186a083061a808080e18080940000000000000000000000000000000000001234c782753083061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0x3b253a33261626df7df954473af2a063793e7eb2a9a3c4b1982e1df189685791",
		hash:      "0x14241bcbf940442251f8f45f6d10013663f9dbfc2a59f3068e71cc9ccc72d556",
		intrinsic: 15776,
		floor:     26444,
	},
}

const proofVectorSenderKey = "0000000000000000000000000000000000000000000000000000000000001111"

func decodeProofVector(t *testing.T, raw string) (*Transaction, *FrameTx) {
	t.Helper()

	tx := new(Transaction)
	if err := tx.UnmarshalBinary(hexutil.MustDecode(raw)); err != nil {
		t.Fatalf("decode: %v", err)
	}

	inner, ok := tx.inner.(*FrameTx)
	if !ok {
		t.Fatalf("decoded %T, want *FrameTx", tx.inner)
	}

	return tx, inner
}

func TestProofVectors(t *testing.T) {
	for _, v := range proofVectors {
		t.Run(v.name, func(t *testing.T) {
			tx, inner := decodeProofVector(t, v.rlp)

			if !inner.ProofFrames || inner.Extensions != 0 {
				t.Fatalf("revision: ProofFrames=%v Extensions=%v", inner.ProofFrames, inner.Extensions)
			}

			encoded, err := tx.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}

			if hexutil.Encode(encoded) != v.rlp {
				t.Fatalf("re-encoding differs")
			}

			sigHash, err := inner.SigHash()
			if err != nil {
				t.Fatal(err)
			}

			if sigHash.Hex() != v.sigHash {
				t.Errorf("signature hash %s, want %s", sigHash.Hex(), v.sigHash)
			}

			if tx.Hash().Hex() != v.hash {
				t.Errorf("hash %s, want %s", tx.Hash().Hex(), v.hash)
			}

			if got := inner.IntrinsicGas(); got != v.intrinsic {
				t.Errorf("intrinsic gas %d, want %d", got, v.intrinsic)
			}

			if got := inner.CalldataFloorGas(); got != v.floor {
				t.Errorf("calldata floor %d, want %d", got, v.floor)
			}

			if err := inner.ValidatePayload(); err != nil {
				t.Errorf("ValidatePayload: %v", err)
			}

			if err := inner.VerifyProofs(); err != nil {
				t.Errorf("VerifyProofs: %v", err)
			}
		})
	}
}

// TestProofVectorResign blanks the sender's secp256k1 proof over the signature hash and
// signs it again: deterministic ECDSA has to reproduce the framework's bytes.
func TestProofVectorResign(t *testing.T) {
	key, err := crypto.HexToECDSA(proofVectorSenderKey)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range proofVectors {
		t.Run(v.name, func(t *testing.T) {
			_, inner := decodeProofVector(t, v.rlp)

			// Frame 0 is the sender's proof over the signature hash in every vector.
			proof := inner.Frames[0].Data[ProofClaimLength:]
			for i := range proof {
				proof[i] = 0
			}

			if err := inner.SignPayload(nil, key); err != nil {
				t.Fatal(err)
			}

			encoded, err := NewTx(inner).MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}

			if hexutil.Encode(encoded) != v.rlp {
				t.Fatalf("re-signed transaction differs from the vector")
			}
		})
	}
}

func TestProofVectorTampering(t *testing.T) {
	v := proofVectors[1] // secp256k1 over the signature hash, then a committed P256 proof

	t.Run("p256 proof byte", func(t *testing.T) {
		_, inner := decodeProofVector(t, v.rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		if err := inner.VerifyProofs(); err == nil {
			t.Fatal("tampered P256 proof verified")
		}
	})

	t.Run("committed proof changes the signature hash", func(t *testing.T) {
		_, inner := decodeProofVector(t, v.rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		sigHash, _ := inner.SigHash()
		if sigHash.Hex() == v.sigHash {
			t.Fatal("signature hash ignores a committed proof")
		}

		if err := inner.VerifyProofs(); err == nil {
			t.Fatal("sender proof still verifies over a changed signature hash")
		}
	})

	t.Run("uncommitted proof keeps the signature hash", func(t *testing.T) {
		_, inner := decodeProofVector(t, proofVectors[2].rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		sigHash, _ := inner.SigHash()
		if sigHash.Hex() != proofVectors[2].sigHash {
			t.Fatal("signature hash commits to an uncommitted proof")
		}

		if NewTx(inner).Hash().Hex() == proofVectors[2].hash {
			t.Fatal("transaction hash ignores the proof")
		}
	})
}

func TestProofFrameStaticRules(t *testing.T) {
	sender := common.HexToAddress("0x1000")
	base := func() *FrameTx {
		return &FrameTx{
			ChainID: uint256.NewInt(1), Sender: sender, ProofFrames: true,
			Fees: FrameFees{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
			Frames: []*Frame{
				Secp256k1ProofFrame(sender),
				SelfVerifyFrame(FrameLimits{Execution: 20_000}),
				{Mode: FrameModeSender, Target: &sender, Limits: FrameLimits{Execution: 21_000}, Value: new(uint256.Int)},
			},
		}
	}

	if err := base().ValidatePayload(); err != nil {
		t.Fatalf("valid transaction rejected: %v", err)
	}

	if err := base().ValidateMempoolPrefix(); err != nil {
		t.Fatalf("proof frame not skipped in the validation prefix: %v", err)
	}

	cases := map[string]func(tx *FrameTx){
		"proof after another frame": func(tx *FrameTx) { tx.Frames[0], tx.Frames[1] = tx.Frames[1], tx.Frames[0] },
		"approval flag":             func(tx *FrameTx) { tx.Frames[0].Flags = ApprovePayment },
		"reserved flag":             func(tx *FrameTx) { tx.Frames[0].Flags = 0x10 },
		"state budget":              func(tx *FrameTx) { tx.Frames[0].Limits.State = 1 },
		"short claim":               func(tx *FrameTx) { tx.Frames[0].Data = tx.Frames[0].Data[:63] },
		"zero key":                  func(tx *FrameTx) { copy(tx.Frames[0].Data[:32], make([]byte, 32)) },
		"commit over sig hash":      func(tx *FrameTx) { tx.Frames[0].Flags = ProofCommitFlag },
		"signature list":            func(tx *FrameTx) { tx.Signatures = []*FrameSignature{{Scheme: SigSchemeSecp256k1}} },
		"older revision":            func(tx *FrameTx) { tx.ProofFrames = false },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			tx := base()
			mutate(tx)

			if err := tx.ValidatePayload(); !errors.Is(err, ErrInvalidFrameTx) {
				t.Fatalf("got %v, want ErrInvalidFrameTx", err)
			}
		})
	}
}

// TestProofFramesKeyedRoundTrip checks the keyed-nonce ProofFrames envelope, seven
// fields with nonce_keys a list, is told apart from the unkeyed signature-list one.
func TestProofFramesKeyedRoundTrip(t *testing.T) {
	key, _ := crypto.HexToECDSA(proofVectorSenderKey)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	tx := &FrameTx{
		ChainID: uint256.NewInt(7), NonceKeys: []*uint256.Int{uint256.NewInt(5)}, NonceSeq: 3,
		Sender: sender, Extensions: FrameExtKeyedNonces, ProofFrames: true,
		Fees: FrameFees{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
		Frames: []*Frame{
			Secp256k1ProofFrame(sender),
			SelfVerifyFrame(FrameLimits{Execution: 20_000}),
		},
	}

	if err := tx.SignPayload(nil, key); err != nil {
		t.Fatal(err)
	}

	encoded, err := NewTx(tx).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	decoded := new(Transaction)
	if err := decoded.UnmarshalBinary(encoded); err != nil {
		t.Fatal(err)
	}

	got := decoded.inner.(*FrameTx)
	if !got.ProofFrames || got.Extensions != FrameExtKeyedNonces {
		t.Fatalf("revision: ProofFrames=%v Extensions=%v", got.ProofFrames, got.Extensions)
	}

	again, _ := decoded.MarshalBinary()
	if !bytes.Equal(encoded, again) || decoded.Hash() != NewTx(tx).Hash() {
		t.Fatal("keyed ProofFrames transaction does not round-trip")
	}

	if err := got.VerifyProofs(); err != nil {
		t.Fatal(err)
	}
}

func TestSignProofP256(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	sender := common.HexToAddress("0x1000")
	frame, err := ProtocolProofFrame(P256Verifier, common.Hash{1}, common.Hash{}, false)
	if err != nil {
		t.Fatal(err)
	}

	tx := &FrameTx{
		ChainID: uint256.NewInt(1), Sender: sender, ProofFrames: true,
		Fees:   FrameFees{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
		Frames: []*Frame{frame, SelfVerifyFrame(FrameLimits{Execution: 20_000})},
	}

	if err := tx.SignProofP256(0, key); err != nil {
		t.Fatal(err)
	}

	if err := tx.VerifyProofs(); err != nil {
		t.Fatal(err)
	}

	if got := frame.Limits.Execution; got != ProtocolVerifierEntryGas+P256VerifierGas {
		t.Fatalf("budget %d", got)
	}
}

// Signing only an explicit-msg proof still fills in the max_fee the caps buy.
func TestSignProofExplicitMsgDerivesMaxFee(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	frame, err := ProtocolProofFrame(Secp256k1Verifier, common.BytesToHash(sender.Bytes()), common.Hash{2}, false)
	if err != nil {
		t.Fatal(err)
	}

	tx := &FrameTx{
		ChainID: uint256.NewInt(1), Sender: sender, ProofFrames: true,
		Fees:   FrameFees{GasFeeCap: uint256.NewInt(7), GasTipCap: uint256.NewInt(1)},
		Frames: []*Frame{frame, SelfVerifyFrame(FrameLimits{Execution: 20_000})},
	}

	if err := tx.SignProof(0, key); err != nil {
		t.Fatal(err)
	}

	want := new(uint256.Int).Mul(uint256.NewInt(tx.MaxGas()), uint256.NewInt(7))
	if tx.Fees.MaxFee == nil || !tx.Fees.MaxFee.Eq(want) {
		t.Fatalf("max_fee %v, want %v", tx.Fees.MaxFee, want)
	}
}
