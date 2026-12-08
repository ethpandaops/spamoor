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

	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

// proofVectors are PROOF-frame transactions aligned to EIPs#12714@75fa26cc
// (execution-specs#4125, FrameModeProof = 3), with the signature hash,
// transaction hash and intrinsic cost confirmed against the Bogota spec
// functions. The sender's key is 0x1111.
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
		rlp:       "0x06f8fd01809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f8d5f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e2656000000000000000000000000000000000000000000000000000000000000000000fbb24de809c1918c73e0e6b2b8b55d4086d989af1216ddaf838778897eface23497480318ad8fa52963ffb7510e5f10bfe6457ea356d5a2677ae918557ae82c4ce010380c8830186a083061a808080e30280940000000000000000000000000000000000001234c782c35083061a8080820102cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0x9f8314f80517e238d5e151d819a96d1c35560c394e1a01b1e6c4ac4d164a5f07",
		hash:      "0x26f0e53ed4e25d08cb9b9f45c289346778f1498e350b0e0e9bd2a314894f4ffd",
		intrinsic: 14993,
		floor:     21809,
	},
	{
		name:      "p256_explicit_committed_and_secp_sighash",
		rlp:       "0x06f901dd01809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f901b4f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e26560000000000000000000000000000000000000000000000000000000000000000005356e18c652742f9b3af64ccdf84581932d17dd9cd7ce29733dc807814c3c420758be4a288b947f15f719cce93096014a24a3f4433d823ab0eca29f36938f40cf8df03089400000000000000000000000000000000000081a2c4821b588080b8c0000000000000000000000000a73f4844aa04f08e6b016fb629647911b9f017a8000000000000000000000000000000000000000000000000000000000000abcdbc7019d067e40290fa41c4f28cab84e33939ee7dd30b8aad4bd053e47d1c6cad297ac07c4e8885f7f0cbbb7c8bcc418cb89afd204814254fd83046334263d32d777a504460ae6b04448a2a2b0dbc949030e5b26ca7e0e47dc88ee8c20c8a45a446b2ab44cbb2a804912e9ba935c415e0d747e0e6219456c3095637e3743e3079ce010380c8830186a083061a808080e10280940000000000000000000000000000000000001234c782520883061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0x04347050d7635de125c674b7ebe8c157588df5676a6a7ea45298969f1e53d46f",
		hash:      "0xb2981c3bb1ba0b35e5b69651dfd20a01429856e5c34b1c16f7a4b4c41b525930",
		intrinsic: 18004,
		floor:     34444,
	},
	{
		name:      "contract_verifier",
		rlp:       "0x06f9016001809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f90137f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e26560000000000000000000000000000000000000000000000000000000000000000008437aab57acbef7b4a874703884ca79e7be3ee12e3364a35ec5d5dfb409fc84a2967696c93ae8242009b86b1059918ca5dfdd7c5a452aa649505c571c302808ff862038094000000000000000000000000000000000000c0dec4829c408080b8430000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000abcd001122ce010380c8830186a083061a808080e18080940000000000000000000000000000000000001234c782753083061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0xf990630a91d3bf9165e2dd48bd99a1a5c125bfacef45f31969c5f1ffea836543",
		hash:      "0x769d446559612d86e831723e420ac9a0fc2d4ff1ecf0ce501f1bc781d89dfe1d",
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

			if inner.Extensions != 0 {
				t.Fatalf("revision: Extensions=%v", inner.Extensions)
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
			ChainID: uint256.NewInt(1), Sender: sender,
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

// TestProofFramesKeyedRoundTrip checks the keyed-nonce 7-field envelope round-trips
// and preserves Extensions and transaction hash.
func TestProofFramesKeyedRoundTrip(t *testing.T) {
	key, _ := crypto.HexToECDSA(proofVectorSenderKey)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	tx := &FrameTx{
		ChainID: uint256.NewInt(7), NonceKeys: []*uint256.Int{uint256.NewInt(5)}, NonceSeq: 3,
		Sender: sender, Extensions: FrameExtKeyedNonces,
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
	if got.Extensions != FrameExtKeyedNonces {
		t.Fatalf("revision: Extensions=%v", got.Extensions)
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
		ChainID: uint256.NewInt(1), Sender: sender,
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
func TestSignProofLeanSphincs(t *testing.T) {
	key, err := leansphincs.NewKey(bytes.Repeat([]byte{7}, leansphincs.SeedSize))
	if err != nil {
		t.Fatal(err)
	}

	frame := LeanSphincsProofFrame(common.Hash{1})
	tx := &FrameTx{
		ChainID: uint256.NewInt(1), Sender: common.HexToAddress("0x1000"),
		Fees:   FrameFees{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
		Frames: []*Frame{frame, SelfVerifyFrame(FrameLimits{Execution: 20_000})},
	}

	if err := tx.SignProofLeanSphincs(0, key); err != nil {
		t.Fatal(err)
	}

	if err := tx.ValidatePayload(); err != nil {
		t.Fatal(err)
	}

	if err := tx.VerifyProofs(); err != nil {
		t.Fatal(err)
	}

	claimed, _, proof, _ := frame.ProofClaim()
	if claimed != common.Hash(key.PublicKey()) || len(proof) != LeanSphincsSignatureLength {
		t.Fatalf("claim key %x with a %d byte proof", claimed, len(proof))
	}

	if got := frame.Limits.Execution; got != ProtocolVerifierEntryGas+LeanSphincsVerifierGas {
		t.Fatalf("budget %d", got)
	}

	// A signature over other content must not pass as this transaction's.
	tx.NonceSeq++

	if err := tx.VerifyProofs(); err == nil {
		t.Fatal("VerifyProofs accepts a leanSPHINCS proof over a different signature hash")
	}
}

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
		ChainID: uint256.NewInt(1), Sender: sender,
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

// TestOfficialHashVectors checks EIP-8141 and EIP-8250 transaction-hash-vectors.json
// from EIPs#12714@75fa26cc (mode 3 PROOF frames, keyed and unkeyed).
func TestOfficialHashVectors(t *testing.T) {
	vectors := []struct {
		name    string
		rlp     string
		sigHash string
		hash    string
		keyed   bool
	}{
		{
			name:    "8141_no-proofs",
			rlp:     "0x06f85a0107941111111111111111111111111111111111111111f2cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0x01deae2e835f1688e21c7c8d483ea3fa4fe3a70ad48d0b7be411f67c9bf73638",
			hash:    "0x95e3d2945cd2bbb4f38ab1b4fa3b57ea086d6796230274d287d96f0645f17951",
			keyed:   false,
		},
		{
			name:    "8141_mixed",
			rlp:     "0x06f901420107941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x89d98dc3c67b8643d7fc74846c4f2fdd0a42c57044594ad073d3a08149bbf7f9",
			hash:    "0x9673071551a2607f64911ff61b496c935be3e1f10ab331faa10fd5ed9bfa3a2b",
			keyed:   false,
		},
		{
			name:    "8141_replace-uncommitted",
			rlp:     "0x06f901420107941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000002f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x89d98dc3c67b8643d7fc74846c4f2fdd0a42c57044594ad073d3a08149bbf7f9",
			hash:    "0x560f42a7ea7fd37a463226afacda79a4884bb11d96e4b593129129b903aff551",
			keyed:   false,
		},
		{
			name:    "8141_replace-committed",
			rlp:     "0x06f901420107941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030001cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x7bcb7cd7fe307e18ddb895c06fb062f6455a756b017f0cb561422297889f79f7",
			hash:    "0x724224a0e8e758193d65eed39825f6c71d809fe89c4a370c1aa2f50a20dc5599",
			keyed:   false,
		},
		{
			name:    "8250_legacy-domain-no-proofs",
			rlp:     "0x06f85b01c007941111111111111111111111111111111111111111f2cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0xafa279cff409f933fc1c7551c08bf7ec5f7cc35124f6d8ac62ccb7aa8578aa8d",
			hash:    "0x4a9d8f6d79d68cce3718e08df2317e39e5422098d54fbd4faa4fa37102d415a0",
			keyed:   true,
		},
		{
			name:    "8250_mixed",
			rlp:     "0x06f9016901e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xd48ef7b3f3422020bebc450d5be1d502d64b51cece9a60d1e8e3b35741b92a10",
			hash:    "0xb3a14f3d9732521eb4cf7471baa3253154b404b7b8fcb053a80bcf54aab339e5",
			keyed:   true,
		},
		{
			name:    "8250_single-use",
			rlp:     "0x06f9017101e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff88ffffffffffffffff941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xd3aa8e1b7190ffd358c2abc23e7c6dfff6b0b52a00f675757fdc5caa52e2ae30",
			hash:    "0xfe2a9fd39e26c6797ee8c26564628f11f27cc64e63aa5fefea791b283f9cb208",
			keyed:   true,
		},
		{
			name:    "8250_replace-committed",
			rlp:     "0x06f9016901e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610308942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030001d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x9d307b03eb9dd06358d46cf8fdfb9dd3bb3f97f70b87c722f8cb3677ad7c1a30",
			hash:    "0x2b4ab7bd6e8363cc689fc1c30bc4ed7fa104bd14423d6a07c1de6d8cf1b34801",
			keyed:   true,
		},
	}

	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			tx, inner := decodeProofVector(t, v.rlp)

			if inner.HasKeyedNonces() != v.keyed {
				t.Fatalf("revision: HasKeyedNonces=%v, want %v", inner.HasKeyedNonces(), v.keyed)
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
		})
	}
}

// TestJSONLegacySignaturesFallsBackToUnknown checks that a legacy JSON frame
// transaction carrying a signatures field is not decoded as a current FrameTx and
// instead falls back to UnknownTx.
func TestJSONLegacySignaturesFallsBackToUnknown(t *testing.T) {
	raw := []byte(`{
		"type": "0x6",
		"hash": "0x1111111111111111111111111111111111111111111111111111111111111111",
		"from": "0x1111111111111111111111111111111111111111",
		"sender": "0x1111111111111111111111111111111111111111",
		"chainId": "0x1",
		"nonce": "0x0",
		"maxFee": "0x1000",
		"maxPriorityFeePerGas": "0x1",
		"frames": [{"mode":"0x1","flags":"0x3","gasLimit":"0x1388","stateLimit":"0x0","value":"0x0","data":"0x"}],
		"signatures": [{"scheme":"0x1","msg":"0x","signature":"0x01"}]
	}`)

	tx, err := UnmarshalJSONTx(raw)
	if err != nil {
		t.Fatalf("UnmarshalJSONTx: %v", err)
	}

	if _, ok := tx.inner.(*UnknownTx); !ok {
		t.Fatalf("decoded as %T, want *UnknownTx", tx.inner)
	}
}
