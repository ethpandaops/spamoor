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

// proofVectors are PROOF-frame transactions aligned to EIP-8141@4ac9c0fd
// (EIPs#12848, EIPs#12852, floor-over-frames 4ac9c0fd; hegota-devnet-0), with
// the signature hash, transaction hash, intrinsic cost and floor confirmed against the
// spec functions. The sender's key is 0x1111.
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
		rlp:       "0x06f8fe01c0809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f8d5f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e26560000000000000000000000000000000000000000000000000000000000000000012879a275b3250e85d44ae9ae3d05cd43c57cd66b234bbbf42aabde0d95176f1941eed06356ce7dfc99ba062fbe1fba526472055ac10111f3267aa70279e1e9d2ce010380c8830186a083061a808080e30280940000000000000000000000000000000000001234c782c35083061a8080820102cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0xd3e4e5eabb0a2dab76dd4ed10adc04c80853b509f7fdfa57af0dbd3d6791bb0b",
		hash:      "0xfbd06dfc90ac48c47ba19da5fe3638e66b801fa85be4c8d3372347f5d87eec82",
		intrinsic: 14993,
		floor:     25632,
	},
	{
		name:      "p256_explicit_and_secp_sighash",
		rlp:       "0x06f901de01c0809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f901b4f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e26560000000000000000000000000000000000000000000000000000000000000000009de6c6a3508073e585cee29dc355638e62a1a9865c69e0457b3b931d7c0ff329721550124f00857442060ab1c157217be7b259ec70a7a2811d7cab5aae38562ff8df03809400000000000000000000000000000000000081a2c4821b588080b8c0000000000000000000000000a73f4844aa04f08e6b016fb629647911b9f017a8000000000000000000000000000000000000000000000000000000000000abcdbc7019d067e40290fa41c4f28cab84e33939ee7dd30b8aad4bd053e47d1c6cad297ac07c4e8885f7f0cbbb7c8bcc418cb89afd204814254fd83046334263d32d777a504460ae6b04448a2a2b0dbc949030e5b26ca7e0e47dc88ee8c20c8a45a446b2ab44cbb2a804912e9ba935c415e0d747e0e6219456c3095637e3743e3079ce010380c8830186a083061a808080e10280940000000000000000000000000000000000001234c782520883061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0xdd2e366742955586cc4f7c96f27157599b11bc564e1dcf07966dd7eb54a16c7d",
		hash:      "0xaa9c2be58d65c24efc13309c6663e29573e64769f451e99af8a9827446174e43",
		intrinsic: 18004,
		floor:     39904,
	},
	{
		name:      "contract_verifier",
		rlp:       "0x06f9016101c0809462d283fe6939c01fc88f02c6d2c9a547cc3e2656f90137f8a003809400000000000000000000000000000000000081a1c4820c1c8080b88100000000000000000000000062d283fe6939c01fc88f02c6d2c9a547cc3e265600000000000000000000000000000000000000000000000000000000000000000024bb20083161e650a80de5cbfdd6d66fd13386453e662d85fdb94f51c3d7adbd3e929b8e74f700d93aa3d823d2de6e19012ef8ef51df830e03c12a82fc31c842f862038094000000000000000000000000000000000000c0dec4829c408080b8430000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000abcd001122ce010380c8830186a083061a808080e18080940000000000000000000000000000000000001234c782753083061a808080cd87038d7ea4c68000843b9aca00c0",
		sigHash:   "0x3fa9da904c8eec9737b2f097e6191a285db2b7769cb10e10e54d2505078e54c6",
		hash:      "0xd3d025a3e34eed0abe06454ddf47610b99efe4cdba766e7e091315f1c2144d7f",
		intrinsic: 15776,
		floor:     31904,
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
	v := proofVectors[1] // secp256k1 over the signature hash, then an explicit-msg P256 proof

	t.Run("p256 proof byte", func(t *testing.T) {
		_, inner := decodeProofVector(t, v.rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		if err := inner.VerifyProofs(); err == nil {
			t.Fatal("tampered P256 proof verified")
		}
	})

	t.Run("explicit proof keeps the signature hash but changes tx hash", func(t *testing.T) {
		_, inner := decodeProofVector(t, v.rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		sigHash, _ := inner.SigHash()
		if sigHash.Hex() != v.sigHash {
			t.Fatal("signature hash commits to proof bytes")
		}

		if NewTx(inner).Hash().Hex() == v.hash {
			t.Fatal("transaction hash ignores the proof")
		}
	})

	t.Run("contract verifier proof keeps the signature hash", func(t *testing.T) {
		_, inner := decodeProofVector(t, proofVectors[2].rlp)
		inner.Frames[1].Data[ProofClaimLength] ^= 1

		sigHash, _ := inner.SigHash()
		if sigHash.Hex() != proofVectors[2].sigHash {
			t.Fatal("signature hash commits to proof bytes")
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
		"proof after another frame":    func(tx *FrameTx) { tx.Frames[0], tx.Frames[1] = tx.Frames[1], tx.Frames[0] },
		"approval flag":                func(tx *FrameTx) { tx.Frames[0].Flags = ApprovePayment },
		"removed commit flag (0x8)":    func(tx *FrameTx) { tx.Frames[0].Flags = 0x8 },
		"flag 0x8 with explicit msg":   func(tx *FrameTx) { tx.Frames[0].Data[63] = 1; tx.Frames[0].Flags = 0x8 },
		"reserved flag (0x10)":         func(tx *FrameTx) { tx.Frames[0].Flags = 0x10 },
		"state budget":                 func(tx *FrameTx) { tx.Frames[0].Limits.State = 1 },
		"short claim":                  func(tx *FrameTx) { tx.Frames[0].Data = tx.Frames[0].Data[:63] },
		"zero key":                     func(tx *FrameTx) { copy(tx.Frames[0].Data[:32], make([]byte, 32)) },
		"non-empty nonce keys in 8141": func(tx *FrameTx) { tx.NonceKeys = []*uint256.Int{uint256.NewInt(1)} },
		"max nonce in 8141":            func(tx *FrameTx) { tx.NonceSeq = MaxNonceSeq },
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
	frame, err := ProtocolProofFrame(P256Verifier, common.Hash{1}, common.Hash{})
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

	pk := key.PublicKey()
	wantKeyHash := crypto.Keccak256Hash(pk[:])

	claimed, _, proof, _ := frame.ProofClaim()
	if claimed != wantKeyHash || len(proof) != LeanSphincsProofLength || len(frame.Data) != ProofClaimLength+LeanSphincsProofLength {
		t.Fatalf("claim key %x with a %d byte proof (%d total data)", claimed, len(proof), len(frame.Data))
	}

	if !bytes.Equal(proof[:LeanSphincsPublicKeyLength], pk[:]) {
		t.Fatal("proof prefix does not carry the 36-byte leanSPHINCS public key")
	}

	if got := frame.Limits.Execution; got != ProtocolVerifierEntryGas+LeanSphincsVerifierGas {
		t.Fatalf("budget %d", got)
	}

	// Tampering with the embedded public key must fail the key-hash check.
	frame.Data[ProofClaimLength] ^= 0x01
	if err := tx.VerifyProofs(); err == nil {
		t.Fatal("VerifyProofs accepts a leanSPHINCS proof whose public key hash does not match the claim key")
	}
	frame.Data[ProofClaimLength] ^= 0x01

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
	frame, err := ProtocolProofFrame(Secp256k1Verifier, common.BytesToHash(sender.Bytes()), common.Hash{2})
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
// from ethereum/EIPs@d44d2fd4 (EIPs#12848 and EIPs#12852; hegota-devnet-0).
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
			rlp:     "0x06f85b01c007941111111111111111111111111111111111111111f2cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0xafa279cff409f933fc1c7551c08bf7ec5f7cc35124f6d8ac62ccb7aa8578aa8d",
			hash:    "0x4a9d8f6d79d68cce3718e08df2317e39e5422098d54fbd4faa4fa37102d415a0",
			keyed:   false,
		},
		{
			name:    "8141_empty-proof",
			rlp:     "0x06f8bd01c007941111111111111111111111111111111111111111f893f85f0380942222222222222222222222222222222222222222c4821f408080b84000000000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000000cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0x4204634a76c3462cbf6e5f52c6dc7136f0ee942c0df47a21d669eb4827a1bca4",
			hash:    "0x0a120eec750116dcba2c8c001d20ea388199c761339319ae48f17847923ed974",
			keyed:   false,
		},
		{
			name:    "8141_mixed",
			rlp:     "0x06f9014301c007941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x0359a55e5b1a9adf3d23ce51ddbcb28730d019f2baf784adc420c0f634871cd6",
			hash:    "0x917901eaab808f576364c038681fc7b3ce5e222611c6e93ba8156b2dafb89095",
			keyed:   false,
		},
		{
			name:    "8141_replace-sighash-proof",
			rlp:     "0x06f9014301c007941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000002f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x0359a55e5b1a9adf3d23ce51ddbcb28730d019f2baf784adc420c0f634871cd6",
			hash:    "0x827665a287b0f8b41bd0627f4900f6fa63d77fecc6b450773d9208221001aef6",
			keyed:   false,
		},
		{
			name:    "8141_replace-explicit-proof",
			rlp:     "0x06f9014301c007941111111111111111111111111111111111111111f8f8f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030001cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x0359a55e5b1a9adf3d23ce51ddbcb28730d019f2baf784adc420c0f634871cd6",
			hash:    "0xf757c8496517b98f9f179b953c0294f0ac24655095317a5c5c7a7728eb9372f0",
			keyed:   false,
		},
		{
			name:    "8250_legacy-domain-no-proofs",
			rlp:     "0x06f85b01c007941111111111111111111111111111111111111111f2cf010380c58301388080808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0xafa279cff409f933fc1c7551c08bf7ec5f7cc35124f6d8ac62ccb7aa8578aa8d",
			hash:    "0x4a9d8f6d79d68cce3718e08df2317e39e5422098d54fbd4faa4fa37102d415a0",
			keyed:   false,
		},
		{
			name:    "8250_single-key-empty-proof",
			rlp:     "0x06f8c101c18080941111111111111111111111111111111111111111f896f85f0380942222222222222222222222222222222222222222c4821f408080b84000000000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000000d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00c0",
			sigHash: "0xe7b84d0a615813ac5d4ca299b29082184f81ff739c44d4116268c90804ec3072",
			hash:    "0x93a8ede615cb8a257722c3a3e6ce51e587c196d579e41c47c266acfa1b81a568",
			keyed:   true,
		},
		{
			name:    "8250_mixed",
			rlp:     "0x06f9016901e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xdba43a21662fc237308f610926276f6a313618d62f8e91771ab378c99a56f71f",
			hash:    "0xf6a5cd806474ccd1d4f5fb6566b46ea31b680efec35d79fe40dff3c300c22a04",
			keyed:   true,
		},
		{
			name:    "8250_different-keys",
			rlp:     "0x06f9016801e27fa0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xaa6822d1adedc822aa8c5fb1706453a7dd4a00adfe124a7a99fc26e334432f5f",
			hash:    "0xcc140066d19204972879f30803018de3db9a32bf3f8ac9797b387924d5ad51f4",
			keyed:   true,
		},
		{
			name:    "8250_single-use",
			rlp:     "0x06f9017101e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff88ffffffffffffffff941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0x5b95b059b4ecd19c25a7b518d8710c4dbe97ed6f37edd481c1f5d0e310385d03",
			hash:    "0x3d75c49844df70b137336dabceb1d8f327f9eebf5bc541e199f12d0d3746e660",
			keyed:   true,
		},
		{
			name:    "8250_replace-sighash-proof",
			rlp:     "0x06f9016901e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000002f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030002d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xdba43a21662fc237308f610926276f6a313618d62f8e91771ab378c99a56f71f",
			hash:    "0xdbc447e141e8c01afffb5ecf40e229b7ef5fb189dfc6d7ae863ac8a1b5a61c85",
			keyed:   true,
		},
		{
			name:    "8250_replace-explicit-proof",
			rlp:     "0x06f9016901e38180a0ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff80941111111111111111111111111111111111111111f8fbf8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000100000000000000000000000000000000000000000000000000000000000000000001f8610380942222222222222222222222222222222222222222c4821f408080b842000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000030001d2010380c88301388083030d40808412345678e10280943333333333333333333333333333333333333333c48275308080830080ffce880de0b6b3a7640000843b9aca00e1a0010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014",
			sigHash: "0xdba43a21662fc237308f610926276f6a313618d62f8e91771ab378c99a56f71f",
			hash:    "0x13aa1923fbce19ef8df470182b204bee8a14bdb0b4b9e14a42f44f18f269282d",
			keyed:   true,
		},
	}

	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			tx, inner := decodeProofVector(t, v.rlp)

			if inner.HasKeyedNonces() != v.keyed {
				t.Fatalf("revision: HasKeyedNonces=%v, want %v", inner.HasKeyedNonces(), v.keyed)
			}

			if err := inner.ValidatePayload(); err != nil {
				t.Errorf("ValidatePayload: %v", err)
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
