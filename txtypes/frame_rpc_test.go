package txtypes

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// TestFrameRPCClientSpellings checks that JSON-RPC responses using different client
// field spellings (gasLimit/executionGasLimit/executionGas, stateLimit/stateGasLimit/
// stateGas, to/target, numeric vs hex mode/flags, and nonce vs nonceSeq) decode to the
// same transaction and hash.
func TestFrameRPCClientSpellings(t *testing.T) {
	key, err := crypto.HexToECDSA(proofVectorSenderKey)
	if err != nil {
		t.Fatal(err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	orig := NewFrameTx(testChainID, sender, 70,
		FrameFees{GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(20e9)},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			UserOpFrame(&testTarget, uint256.NewInt(1e15), []byte{0x01, 0x02}, FrameLimits{Execution: 30_000, State: 1_000}),
		})

	if err := orig.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatal(err)
	}

	wantHash := NewTx(orig).Hash()
	proofData := hexutil.Encode(orig.Frames[0].Data)
	maxFee := (*hexutil.Big)(orig.GetMaxFee())
	tipCap := (*hexutil.Big)(orig.GetGasTipCap())
	chainID := (*hexutil.Big)(orig.GetChainID())

	spellings := map[string]map[string]any{
		"reth": {
			"type":                 "0x6",
			"hash":                 wantHash,
			"chainId":              chainID,
			"sender":               sender,
			"from":                 sender,
			"nonceKeys":            []any{},
			"nonce":                "0x46",
			"maxFee":               maxFee,
			"maxPriorityFeePerGas": tipCap,
			"blobVersionedHashes":  []any{},
			"frames": []map[string]any{
				{"mode": "0x3", "flags": "0x0", "to": Secp256k1Verifier, "gasLimit": "0xc1c", "stateLimit": "0x0", "value": "0x0", "data": proofData},
				{"mode": "0x1", "flags": "0x3", "to": nil, "gasLimit": "0x1388", "stateLimit": "0x0", "value": "0x0", "data": "0x"},
				{"mode": "0x2", "flags": "0x0", "to": testTarget, "gasLimit": "0x7530", "stateLimit": "0x3e8", "value": "0x38d7ea4c68000", "data": "0x0102"},
			},
		},
		"nethermind": {
			"type":                 "0x6",
			"hash":                 wantHash,
			"chainId":              chainID,
			"from":                 sender,
			"nonceKeys":            []any{},
			"nonce":                "0x46",
			"maxFee":               maxFee,
			"maxPriorityFeePerGas": tipCap,
			"blobVersionedHashes":  []any{},
			"frames": []map[string]any{
				{"mode": 3, "flags": 0, "target": Secp256k1Verifier, "executionGasLimit": "0xc1c", "stateGasLimit": "0x0", "value": "0x0", "data": proofData},
				{"mode": 1, "flags": 3, "executionGasLimit": "0x1388", "stateGasLimit": "0x0", "value": "0x0", "data": "0x"},
				{"mode": 2, "flags": 0, "target": testTarget, "executionGasLimit": "0x7530", "stateGasLimit": "0x3e8", "value": "0x38d7ea4c68000", "data": "0x0102"},
			},
		},
		"ethrex": {
			"type":                 "0x6",
			"hash":                 wantHash,
			"chainId":              chainID,
			"sender":               sender,
			"from":                 sender,
			"nonceKeys":            []any{},
			"nonceSeq":             "0x46",
			"maxFee":               maxFee,
			"maxPriorityFeePerGas": tipCap,
			"blobVersionedHashes":  []any{},
			"frames": []map[string]any{
				{"mode": "0x3", "flags": "0x0", "to": Secp256k1Verifier, "executionGas": "0xc1c", "stateGas": "0x0", "value": "0x0", "data": proofData},
				{"mode": "0x1", "flags": "0x3", "to": nil, "executionGas": "0x1388", "stateGas": "0x0", "value": "0x0", "data": "0x"},
				{"mode": "0x2", "flags": "0x0", "to": testTarget, "executionGas": "0x7530", "stateGas": "0x3e8", "value": "0x38d7ea4c68000", "data": "0x0102"},
			},
		},
	}

	for client, obj := range spellings {
		t.Run(client, func(t *testing.T) {
			raw, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}

			tx, err := UnmarshalJSONTx(raw)
			if err != nil {
				t.Fatal(err)
			}

			frame, ok := tx.Inner().(*FrameTx)
			if !ok {
				t.Fatalf("decoded as %T", tx.Inner())
			}

			if tx.Nonce() != 70 {
				t.Errorf("nonce = %d, want 70", tx.Nonce())
			}

			if !tx.UsesAccountNonce() {
				t.Error("empty key set must track the account nonce")
			}

			if frame.Frames[1].Limits.Execution != 5_000 || frame.Frames[2].Limits.Execution != 30_000 || frame.Frames[2].Limits.State != 1_000 {
				t.Error("frame gas limits were lost")
			}

			if got := NewTx(frame).Hash(); got != wantHash {
				t.Errorf("reconstructed hash = %s, want %s", got, wantHash)
			}
		})
	}
}

func TestFrameRPCNonceSeqPrecedence(t *testing.T) {
	raw := []byte(`{
		"type": "0x6",
		"hash": "0x1111111111111111111111111111111111111111111111111111111111111111",
		"chainId": "0x1",
		"sender": "0x1111111111111111111111111111111111111111",
		"nonceKeys": [],
		"nonce": "0x46",
		"nonceSeq": "0x0",
		"maxFee": "0x1000",
		"maxPriorityFeePerGas": "0x1",
		"frames": [{"mode": "0x1", "flags": "0x3", "gasLimit": "0x1388", "stateLimit": "0x0", "value": "0x0", "data": "0x"}]
	}`)

	tx, err := UnmarshalJSONTx(raw)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := tx.Inner().(*FrameTx); !ok {
		t.Fatalf("frame decoded as %T", tx.Inner())
	}

	if tx.Nonce() != 0 {
		t.Fatalf("explicit sequence ignored: %d", tx.Nonce())
	}
}
