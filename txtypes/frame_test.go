package txtypes

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

var (
	testChainID = uint256.NewInt(3151908)
	testTarget  = common.HexToAddress("0x1234567890123456789012345678901234567890")
)

// buildTransferTx builds the canonical self-relayed transfer: a leading secp256k1
// PROOF frame, a self_verify frame, and a value-bearing user operation.
func buildTransferTx(t *testing.T, sender common.Address) *FrameTx {
	t.Helper()

	return NewFrameTx(testChainID, sender, 7,
		FrameFees{
			GasTipCap: uint256.NewInt(1e9),
			GasFeeCap: uint256.NewInt(20e9),
		},
		[]*Frame{
			Secp256k1ProofFrame(sender),
			SelfVerifyFrame(DefaultCodeVerifyLimits(true)),
			UserOpFrame(&testTarget, uint256.NewInt(1e15), nil, FrameLimits{Execution: 30_000}),
		},
	)
}

// TestFrameTxRoundTrip checks that a signed frame transaction survives encoding.
func TestFrameTxRoundTrip(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	signed, err := SignTx(NewTx(buildTransferTx(t, sender)), testChainID.ToBig(), key)
	if err != nil {
		t.Fatalf("failed signing frame transaction: %v", err)
	}

	if signed.Type() != FrameTxType {
		t.Fatalf("wrong type: 0x%02x", signed.Type())
	}

	encoded, err := signed.MarshalNetwork()
	if err != nil {
		t.Fatalf("failed encoding: %v", err)
	}

	if encoded[0] != FrameTxType {
		t.Fatalf("wrong type byte: 0x%02x", encoded[0])
	}

	decoded, err := DecodeTx(encoded)
	if err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	if decoded.Hash() != signed.Hash() {
		t.Fatalf("hash changed across encoding: %s != %s", decoded.Hash(), signed.Hash())
	}

	// The sender is an explicit field, so it needs no recovery.
	from, err := decoded.From(testChainID.ToBig())
	if err != nil {
		t.Fatalf("failed reading sender: %v", err)
	}

	if from != sender {
		t.Fatalf("wrong sender: %s != %s", from, sender)
	}

	inner, ok := decoded.Inner().(*FrameTx)
	if !ok {
		t.Fatalf("decoded to %T", decoded.Inner())
	}

	if len(inner.Frames) != 3 {
		t.Fatalf("frame list length changed across encoding: got %d, want 3", len(inner.Frames))
	}

	if inner.Frames[1].Target != nil {
		t.Fatal("nil target did not survive encoding")
	}

	if inner.Frames[2].Target == nil || *inner.Frames[2].Target != testTarget {
		t.Fatal("user op target did not survive encoding")
	}

	if inner.Frames[2].Limits.Execution != 30_000 {
		t.Fatal("frame limits did not survive encoding")
	}

	if decoded.To() == nil || *decoded.To() != testTarget {
		t.Fatal("To should resolve to the first SENDER frame target")
	}

	if decoded.Value().Cmp(big.NewInt(1e15)) != 0 {
		t.Fatalf("Value should sum the frame values, got %s", decoded.Value())
	}
}

// TestFrameSigHashElision checks that proof frames elide their proof bytes from the
// canonical signature hash (both over the signature hash and over an explicit msg),
// while the transaction hash binds the proof digests.
func TestFrameSigHashElision(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	tx := buildTransferTx(t, sender)

	before := sigHash(t, tx)

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	_, _, proof, ok := tx.Frames[0].ProofClaim()
	if !ok || len(proof) != Secp256k1ProofLength {
		t.Fatalf("secp256k1 proof should be %d bytes, got %d (ok=%v)", Secp256k1ProofLength, len(proof), ok)
	}

	if after := sigHash(t, tx); after != before {
		t.Fatal("signing a proof frame changed the signature hash")
	}

	// An explicit-msg proof frame also elides its proof bytes from the signature hash:
	// replacing proof bytes of the same length keeps SigHash and tx.Hash() identical
	// (EIPs#12974) while changing FullHash.
	digest := common.HexToHash("0x1122334455667788112233445566778811223344556677881122334455667788")
	targetKey := common.BytesToHash(testTarget.Bytes())

	explicit, err := ProtocolProofFrame(Secp256k1Verifier, targetKey[:], digest[:])
	if err != nil {
		t.Fatal(err)
	}

	tx.Frames = append([]*Frame{tx.Frames[0], explicit}, tx.Frames[1:]...)

	withEmptySigHash := sigHash(t, tx)
	withEmptyTxHash := NewTx(tx).Hash()
	withEmptyFullHash := tx.FullHash()

	copy(tx.Frames[1].Data[Secp256k1ClaimLength:], bytes.Repeat([]byte{0xaa}, Secp256k1ProofLength))

	if withFilled := sigHash(t, tx); withFilled != withEmptySigHash {
		t.Fatal("replacing explicit-msg proof bytes changed the signature hash")
	}

	if NewTx(tx).Hash() != withEmptyTxHash {
		t.Fatal("replacing explicit-msg proof bytes changed the identifying transaction hash")
	}

	if tx.FullHash() == withEmptyFullHash {
		t.Fatal("replacing explicit-msg proof bytes did not change the full hash")
	}
}

// TestFrameSignatureRecovery checks that the secp256k1 proof encoding is v || r || s,
// which differs from go-ethereum's r || s || v.
func TestFrameSignatureRecovery(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	tx := buildTransferTx(t, sender)
	digest := sigHash(t, tx)

	if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
		t.Fatalf("failed signing: %v", err)
	}

	_, _, entry, ok := tx.Frames[0].ProofClaim()
	if !ok {
		t.Fatal("missing secp256k1 proof claim")
	}

	// Rearrange into go-ethereum's layout to recover with its primitives.
	gethSig := make([]byte, 65)
	copy(gethSig[:64], entry[1:])
	gethSig[64] = entry[0]

	pub, err := crypto.Ecrecover(digest[:], gethSig)
	if err != nil {
		t.Fatalf("failed recovering signature: %v", err)
	}

	var recovered common.Address

	copy(recovered[:], crypto.Keccak256(pub[1:])[12:])

	if recovered != sender {
		t.Fatalf("proof recovered to %s, want %s", recovered, sender)
	}
}

// TestFrameIntrinsicGas checks the intrinsic and floor gas formulas against values
// computed directly from the EIP's definitions.
func TestFrameIntrinsicGas(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")
	data := []byte{0x00, 0x01, 0x02, 0x00}
	proofFrame := Secp256k1ProofFrame(sender)
	copy(proofFrame.Data[Secp256k1ClaimLength:], bytes.Repeat([]byte{0x11}, Secp256k1ProofLength))

	contractVerifier := common.HexToAddress("0xc0de")
	contractKey := common.HexToHash("0x01")
	contractMsg := common.HexToHash("0x02")
	contractProof := []byte{0xaa, 0xbb, 0xcc}
	contractFrame := ProofFrame(contractVerifier, contractKey[:], contractMsg[:], contractProof, 40_000)

	tx := NewFrameTx(testChainID, sender, 0,
		FrameFees{GasFeeCap: uint256.NewInt(1e9)},
		[]*Frame{
			proofFrame,
			contractFrame,
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			UserOpFrame(&testTarget, uint256.NewInt(1), data, FrameLimits{Execution: 30_000, State: 1_000}),
		},
	)

	// 12000 base + 4*475 per frame.
	want := uint64(12_000 + 4*475)
	// Protocol proof frame data: weighted claim (66 bytes) + flat all-non-zero proof (65 bytes).
	want += StandardTokenCost * (weightedTokens(proofFrame.Data[:Secp256k1ClaimLength]) + floorTokens(proofFrame.Data[Secp256k1ClaimLength:]))
	// Contract proof frame data: weighted claim (66 bytes) + flat all-non-zero proof (3 bytes).
	want += StandardTokenCost * (weightedTokens(contractFrame.Data[:Secp256k1ClaimLength]) + floorTokens(contractFrame.Data[Secp256k1ClaimLength:]))
	// User op frame data: two zero bytes (1 token each) and two non-zero (4 tokens each).
	want += StandardTokenCost * (1 + 4 + 4 + 1)
	// The user op carries value to a foreign target.
	want += TxValueCost

	if got := tx.IntrinsicGas(); got != want {
		t.Fatalf("intrinsic gas = %d, want %d", got, want)
	}

	// EIPs#12973: floor prices protocol-verifier proof bytes at SignatureFloorGasPerByte (48)
	// and all remaining frame RLP bytes (including contract-verifier proofs) at FloorGasPerByte (64).
	totalFrameBytes := uint64(0)
	for _, f := range tx.Frames {
		raw, err := rlp.EncodeToBytes(f)
		if err != nil {
			t.Fatal(err)
		}
		totalFrameBytes += uint64(len(raw))
	}

	sigBytes := uint64(Secp256k1ProofLength)
	wantFloor := uint64(FrameTxIntrinsicCost) + FloorGasPerByte*(totalFrameBytes-sigBytes) + SignatureFloorGasPerByte*sigBytes

	if got := tx.CalldataFloorGas(); got != wantFloor {
		t.Fatalf("calldata floor gas = %d, want %d", got, wantFloor)
	}

	wantMax := want + proofFrame.Limits.Execution + contractFrame.Limits.Execution + 5_000 + 30_000 + 1_000
	if got := tx.MaxGas(); got != wantMax {
		t.Fatalf("max gas = %d, want %d", got, wantMax)
	}

	if got := tx.GetStateGas(); got != 1_000 {
		t.Fatalf("state gas = %d, want 1000", got)
	}

	// The per-gas cap buys a max_fee budget of MaxGas at that cap.
	if err := tx.DeriveMaxFee(); err != nil {
		t.Fatalf("failed deriving max fee: %v", err)
	}

	wantBudget := new(big.Int).Mul(big.NewInt(int64(wantMax)), big.NewInt(1e9))
	if got := tx.GetMaxFee(); got.Cmp(wantBudget) != 0 {
		t.Fatalf("max fee = %s, want %s", got, wantBudget)
	}

	// MaxCost is what APPROVE collects from the payer up front: with no tip, the
	// worst-case base fee charge.
	wantCost := new(big.Int).Mul(big.NewInt(int64(wantMax)), big.NewInt(4e8))
	if got := tx.MaxCost(big.NewInt(4e8), nil); got.Cmp(wantCost) != 0 {
		t.Fatalf("max cost = %s, want %s", got, wantCost)
	}
}

// TestFrameKeyedNonceAccessCost checks that each nonce key adds EIP-8250's
// KEYED_NONCE_ACCESS_COST to both the intrinsic cost and the calldata floor, and that
// the empty legacy key set adds nothing.
func TestFrameKeyedNonceAccessCost(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")
	newTx := func() *FrameTx {
		return NewFrameTxWithExtensions(FrameExtKeyedNonces, testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)},
			[]*Frame{
				Secp256k1ProofFrame(sender),
				SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			},
		)
	}

	legacy := newTx()
	keyed := newTx().WithNonceKeys([]*uint256.Int{uint256.NewInt(7), uint256.NewInt(9)}, 3)

	if got := legacy.keyedNonceAccessCostFor(legacy.Extensions); got != 0 {
		t.Fatalf("legacy key set access cost = %d, want 0", got)
	}

	if got := keyed.keyedNonceAccessCostFor(keyed.Extensions); got != 2*12_100 {
		t.Fatalf("two-key access cost = %d, want %d", got, 2*12_100)
	}

	// Only the nonce encoding and the access cost differ between the two.
	legacyExt, keyedExt := legacy.extensionCalldataFor(legacy.Extensions), keyed.extensionCalldataFor(keyed.Extensions)

	wantIntrinsic := legacy.IntrinsicGas() - calldataCost(legacyExt) + calldataCost(keyedExt) + 2*12_100
	if got := keyed.IntrinsicGas(); got != wantIntrinsic {
		t.Fatalf("intrinsic gas = %d, want %d", got, wantIntrinsic)
	}

	wantFloor := legacy.CalldataFloorGas() +
		TotalCostFloorPerToken*(weightedTokens(keyedExt)-weightedTokens(legacyExt)) + 2*12_100
	if got := keyed.CalldataFloorGas(); got != wantFloor {
		t.Fatalf("calldata floor gas = %d, want %d", got, wantFloor)
	}
}

// TestFrameValidatePayload checks the static validity rules.
func TestFrameValidatePayload(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	valid := func() *FrameTx {
		tx := buildTransferTx(t, sender)
		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	if err := valid().ValidatePayload(); err != nil {
		t.Fatalf("canonical transfer should be valid: %v", err)
	}

	if err := valid().VerifyProofs(); err != nil {
		t.Fatalf("canonical transfer proofs should verify: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(tx *FrameTx)
	}{
		{"no frames", func(tx *FrameTx) { tx.Frames = nil }},
		{"too many frames", func(tx *FrameTx) {
			tx.Frames = make([]*Frame, MaxFrames+1)
			for i := range tx.Frames {
				tx.Frames[i] = SelfVerifyFrame(FrameLimits{})
			}
		}},
		{"reserved flag bits", func(tx *FrameTx) { tx.Frames[2].Flags = 0x8 }},
		{"value outside SENDER mode", func(tx *FrameTx) { tx.Frames[1].Value = uint256.NewInt(1) }},
		{"unknown mode", func(tx *FrameTx) { tx.Frames[2].Mode = FrameModeDepVerify + 1 }},
		{"proof after non-proof", func(tx *FrameTx) { tx.Frames[0], tx.Frames[1] = tx.Frames[1], tx.Frames[0] }},
		{"proof short claim", func(tx *FrameTx) { tx.Frames[0].Data = tx.Frames[0].Data[:65] }},
		{"proof k below 32", func(tx *FrameTx) { tx.Frames[0].Data[0] = 31 }},
		{"proof m above 64", func(tx *FrameTx) { tx.Frames[0].Data[1] = 65 }},
		{"proof zero key", func(tx *FrameTx) { clear(tx.Frames[0].Data[2 : 2+Secp256k1KeyLength]) }},
		{"proof with removed commit flag", func(tx *FrameTx) { tx.Frames[0].Flags = 0x8 }},
		{"proof with explicit msg and removed commit flag", func(tx *FrameTx) {
			tx.Frames[0].Data[Secp256k1ClaimLength-1] = 1
			tx.Frames[0].Flags = 0x8
		}},
		{"bad blob hash version", func(tx *FrameTx) {
			tx.BlobHashes = []common.Hash{{0x02}}
		}},
		{"approve execution for foreign target", func(tx *FrameTx) { tx.Frames[1].Target = &testTarget }},
		{"batch flag on last frame", func(tx *FrameTx) { tx.Frames[2].Flags |= AtomicBatchFlag }},
		{"batch flag in VERIFY mode", func(tx *FrameTx) { tx.Frames[1].Flags |= AtomicBatchFlag }},
		{"execution gas over the cap", func(tx *FrameTx) {
			tx.Frames[2].Limits.Execution = TxMaxGasLimit
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx := valid()
			tc.mutate(tx)

			if err := tx.ValidatePayload(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

// TestFrameStaticCaps checks the 128-bit fee fields and the EIP-8037 total gas cap.
func TestFrameStaticCaps(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")
	tooWide := new(uint256.Int).Lsh(uint256.NewInt(1), 128)

	newTx := func(fees FrameFees, stateGas uint64) *FrameTx {
		return NewFrameTx(testChainID, sender, 0, fees, []*Frame{
			Secp256k1ProofFrame(sender),
			SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000, State: stateGas}),
		})
	}

	okFees := FrameFees{MaxFee: uint256.NewInt(1e18), GasTipCap: uint256.NewInt(1e9)}

	if err := newTx(okFees, TxMaxTotalGasLimit/2).ValidatePayload(); err != nil {
		t.Fatalf("payload should be valid: %v", err)
	}

	for name, tx := range map[string]*FrameTx{
		"max_fee over 128 bits":      newTx(FrameFees{MaxFee: tooWide, GasTipCap: uint256.NewInt(1e9)}, 0),
		"priority fee over 128 bits": newTx(FrameFees{MaxFee: uint256.NewInt(1e18), GasTipCap: tooWide}, 0),
		"total gas over the cap":     newTx(okFees, TxMaxTotalGasLimit),
	} {
		t.Run(name, func(t *testing.T) {
			if err := tx.ValidatePayload(); !errors.Is(err, ErrInvalidFrameTx) {
				t.Fatalf("got %v, want %v", err, ErrInvalidFrameTx)
			}
		})
	}
}

// TestFrameMempoolPrefix checks the recognized validation prefixes and the
// verification gas caps.
func TestFrameMempoolPrefix(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	paymaster := common.HexToAddress("0xbbbb000000000000000000000000000000000002")
	factory := common.HexToAddress("0xcccc000000000000000000000000000000000003")
	verifyLimits := FrameLimits{Execution: 5_000}

	newTx := func(frames ...*Frame) *FrameTx {
		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	userOp := func() *Frame {
		return UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000})
	}

	valid := []struct {
		name string
		tx   *FrameTx
	}{
		{"self relay", newTx(SelfVerifyFrame(verifyLimits), userOp())},
		{"deploy then self relay", newTx(
			DeployFrame(factory, []byte{0x01}, FrameLimits{Execution: 20_000}),
			SelfVerifyFrame(verifyLimits), userOp())},
		{"expiry then self relay", newTx(
			ExpiryFrame(1<<40, 5_000),
			SelfVerifyFrame(verifyLimits), userOp())},
		{"atomic batch after the prefix", newTx(
			SelfVerifyFrame(verifyLimits),
			userOp().WithAtomicBatch(), userOp())},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.tx.ValidatePayload(); err != nil {
				t.Fatalf("payload should be valid: %v", err)
			}

			if err := tc.tx.ValidateMempoolPrefix(); err != nil {
				t.Fatalf("prefix should be accepted: %v", err)
			}
		})
	}

	invalid := []struct {
		name string
		tx   *FrameTx
	}{
		{"no payment approval", newTx(OnlyVerifyFrame(verifyLimits), userOp())},
		{"pay without only_verify", newTx(PayFrame(paymaster, nil, verifyLimits), userOp())},
		{"paymaster", newTx(
			OnlyVerifyFrame(verifyLimits),
			PayFrame(paymaster, nil, verifyLimits), userOp())},
		{"deploy then paymaster", newTx(
			DeployFrame(factory, []byte{0x01}, FrameLimits{Execution: 20_000}),
			OnlyVerifyFrame(verifyLimits),
			PayFrame(paymaster, nil, verifyLimits), userOp())},
		{"contract verifier proof", newTx(
			ProofFrame(factory, bytes.Repeat([]byte{0x01}, 32), make([]byte, 32), []byte{0x02}, 5_000),
			SelfVerifyFrame(verifyLimits), userOp())},
		{"deploy after verify", newTx(
			SelfVerifyFrame(verifyLimits),
			DeployFrame(factory, nil, FrameLimits{Execution: 20_000}),
			PayFrame(paymaster, nil, verifyLimits))},
		{"verify frame after the prefix", newTx(
			SelfVerifyFrame(verifyLimits), userOp(), SelfVerifyFrame(verifyLimits))},
		{"expiry frame not first", newTx(
			SelfVerifyFrame(verifyLimits), ExpiryFrame(1<<40, 5_000), userOp())},
		{"prefix over the verification gas cap", newTx(
			SelfVerifyFrame(FrameLimits{Execution: MaxVerifyGas}), userOp())},
		{"prefix over the state gas cap", newTx(
			SelfVerifyFrame(FrameLimits{Execution: 5_000, State: MaxVerifyStateGas + 1}), userOp())},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.tx.ValidateMempoolPrefix(); err == nil {
				t.Fatal("expected the prefix to be rejected")
			}
		})
	}
}

// TestFrameReceiptDecode checks the frame receipt decoder, including the derived
// transaction status the consensus receipt does not carry.
func TestFrameReceiptDecode(t *testing.T) {
	raw := `{
		"type": "0x6",
		"cumulativeGasUsed": "0x1234",
		"transactionHash": "0xeeee000000000000000000000000000000000000000000000000000000000009",
		"payer": "0xdddd000000000000000000000000000000000004",
		"frames": [
			{"status": "0x1", "gasUsed": {"execution": "0x2710", "state": "0x0"}, "logs": []},
			{"status": "0x1", "gasUsed": ["0x7530", "0x3e8"], "logs": []},
			{"status": "0x2", "gasUsed": {"execution": "0x0", "state": "0x0"}, "logs": []}
		]
	}`

	var receipt Receipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatalf("failed decoding frame receipt: %v", err)
	}

	extra := receipt.FrameExtra()
	if extra == nil {
		t.Fatal("frame receipt content missing")
	}

	if extra.Payer != common.HexToAddress("0xdddd000000000000000000000000000000000004") {
		t.Fatalf("wrong payer: %s", extra.Payer)
	}

	if len(extra.Frames) != 3 {
		t.Fatalf("expected 3 frame receipts, got %d", len(extra.Frames))
	}

	if extra.Frames[0].ExecutionGas != 10_000 || extra.Frames[1].ExecutionGas != 30_000 {
		t.Fatal("execution gas was not decoded from both shapes")
	}

	if extra.Frames[1].StateGas != 1_000 {
		t.Fatalf("state gas = %d, want 1000", extra.Frames[1].StateGas)
	}

	if !extra.Frames[2].Skipped() {
		t.Fatal("third frame should be marked skipped")
	}

	if extra.FailedFrame() != -1 {
		t.Fatal("no frame failed")
	}

	// The consensus receipt carries no transaction status, so it is derived.
	if !receipt.Successful() {
		t.Fatal("receipt status should be derived as successful")
	}

	if receipt.GasUsed != 41_000 {
		t.Fatalf("gas used = %d, want 41000", receipt.GasUsed)
	}

	// A failed frame must make the derived status a failure.
	failing := `{"type":"0x6","transactionHash":"0xeeee00000000000000000000000000000000000000000000000000000000000a",
		"payer":"0xdddd000000000000000000000000000000000004",
		"frames":[{"status":"0x1","gasUsed":["0x10","0x0"]},{"status":"0x0","gasUsed":["0x20","0x0"]}]}`

	var failed Receipt
	if err := json.Unmarshal([]byte(failing), &failed); err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	if failed.Successful() {
		t.Fatal("a failed frame should make the transaction status a failure")
	}

	if failed.FrameExtra().FailedFrame() != 1 {
		t.Fatal("wrong failed frame index")
	}
}

// TestFrameReceiptWithoutFrameFields checks that a node reporting a frame transaction
// without the frame-specific fields still yields a usable receipt.
func TestFrameReceiptWithoutFrameFields(t *testing.T) {
	raw := `{"type":"0x6","status":"0x1","gasUsed":"0x5208","cumulativeGasUsed":"0x5208",
		"transactionHash":"0xeeee00000000000000000000000000000000000000000000000000000000000b","logs":[]}`

	var receipt Receipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	if receipt.FrameExtra() != nil {
		t.Fatal("no frame content should have been decoded")
	}

	if !receipt.Successful() || receipt.GasUsed != 21_000 {
		t.Fatal("generic receipt fields should still be usable")
	}
}

// TestFrameTxJSONNonceField checks that the sequence of a keyed-envelope frame
// transaction is read from "nonce", the field clients report it in. Reading it as zero
// left every awaited frame transaction unconfirmed until stale recovery.
func TestFrameTxJSONNonceField(t *testing.T) {
	raw := `{"blockNumber":"0x6fc","from":"0xd23e74bc0622087c685981e9974a426d89701053","gas":"0xe051",
		"maxFee":"0xde0b6b3a7640000","maxPriorityFeePerGas":"0x77359400",
		"hash":"0x9bc7aee18912f786f04fea5eaead7ffcb66b6582994c4a76ce4a3fb39cb9ede4","input":"0x",
		"nonce":"0x29a","nonceKeys":[],"to":null,"transactionIndex":"0x0","value":"0x0","type":"0x6",
		"chainId":"0x1a38c5b87","frames":[{"mode":"0x1","flags":"0x3","executionGas":"0x1388","stateGas":"0x0",
		"value":"0x0","data":"0x"}]}`

	tx, err := UnmarshalJSONTx([]byte(raw))
	if err != nil {
		t.Fatalf("failed decoding: %v", err)
	}

	if _, ok := tx.Inner().(*FrameTx); !ok {
		t.Fatalf("decoded as %T, expected a frame transaction", tx.Inner())
	}

	if tx.Nonce() != 0x29a {
		t.Fatalf("nonce %d, expected %d", tx.Nonce(), 0x29a)
	}

	if !tx.UsesAccountNonce() {
		t.Fatal("the empty key set should use the account nonce")
	}
}

// TestFrameTxNotRepresentableInGeth checks that conversion fails loudly rather than
// producing a transaction with a different hash.
func TestFrameTxNotRepresentableInGeth(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")
	tx := NewTx(buildTransferTx(t, sender))

	if _, err := tx.ToGethTx(); err == nil {
		t.Fatal("expected conversion to go-ethereum to fail")
	}
}

// TestFrameExpiryValidity checks the expiry verifier frame's own validity rules.
func TestFrameExpiryValidity(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	build := func(mutate func(expiry *Frame) []*Frame) *FrameTx {
		expiry := ExpiryFrame(1<<40, 5_000)

		frames := []*Frame{expiry, SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000})}

		if mutate != nil {
			frames = mutate(expiry)
		}

		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	if err := build(nil).ValidatePayload(); err != nil {
		t.Fatalf("a well-formed expiry frame should be valid: %v", err)
	}

	if deadline, ok := build(nil).Frames[1].ExpiryDeadline(); !ok || deadline != 1<<40 {
		t.Fatalf("expiry deadline did not round-trip, got %d (ok=%v)", deadline, ok)
	}

	cases := []struct {
		name   string
		mutate func(expiry *Frame) []*Frame
	}{
		{"non-zero flags", func(e *Frame) []*Frame {
			e.Flags = ApprovePayment

			return []*Frame{e, SelfVerifyFrame(FrameLimits{Execution: 5_000})}
		}},
		{"carries value", func(e *Frame) []*Frame {
			e.Value = uint256.NewInt(1)

			return []*Frame{e, SelfVerifyFrame(FrameLimits{Execution: 5_000})}
		}},
		{"budgets state gas", func(e *Frame) []*Frame {
			e.Limits.State = 1

			return []*Frame{e, SelfVerifyFrame(FrameLimits{Execution: 5_000})}
		}},
		{"wrong data length", func(e *Frame) []*Frame {
			e.Data = []byte{0x01}

			return []*Frame{e, SelfVerifyFrame(FrameLimits{Execution: 5_000})}
		}},
		{"two expiry frames", func(e *Frame) []*Frame {
			return []*Frame{e, ExpiryFrame(1<<40, 5_000), SelfVerifyFrame(FrameLimits{Execution: 5_000})}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := build(tc.mutate).ValidatePayload(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}

	// A malformed expiry frame must not be mistaken for a self_verify frame.
	malformed := &Frame{Mode: FrameModeVerify, Flags: ApproveExecutionAndPayment,
		Target: &ExpiryVerifier, Value: new(uint256.Int)}
	if species := malformed.Species(sender); species != SpeciesExpiryVerify {
		t.Fatalf("a VERIFY frame targeting the expiry verifier classified as %s", species)
	}
}

// TestFrameExpiryPlacement checks that the expiry frame may lead the frame list and
// nothing else, and that a deploy frame may follow it.
func TestFrameExpiryPlacement(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	factory := common.HexToAddress("0xcccc000000000000000000000000000000000003")
	verifyLimits := FrameLimits{Execution: 5_000}

	newTx := func(frames ...*Frame) *FrameTx {
		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	userOp := UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000})

	// [expiry, deploy, self_verify] matches [deploy, self_verify] once the expiry
	// frame is skipped.
	withDeploy := newTx(
		ExpiryFrame(1<<40, 5_000),
		DeployFrame(factory, []byte{0x01}, FrameLimits{Execution: 20_000}),
		SelfVerifyFrame(verifyLimits), userOp)

	if err := withDeploy.ValidateMempoolPrefix(); err != nil {
		t.Fatalf("expiry followed by deploy should be accepted: %v", err)
	}

	// An expiry frame anywhere but the front is rejected, even outside the prefix.
	trailing := newTx(SelfVerifyFrame(verifyLimits), userOp, ExpiryFrame(1<<40, 5_000))
	if err := trailing.ValidateMempoolPrefix(); err == nil {
		t.Fatal("an expiry frame after the first position should be rejected")
	}
}

// TestFrameProofBytesValidation checks the encoding rules that keep each secp256k1
// proof to a single canonical form.
func TestFrameProofBytesValidation(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	build := func(mutate func(frame *Frame)) *FrameTx {
		tx := buildTransferTx(t, sender)
		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		mutate(tx.Frames[0])

		return tx
	}

	cases := []struct {
		name   string
		mutate func(frame *Frame)
	}{
		{"short signature", func(f *Frame) { f.Data = f.Data[:Secp256k1ClaimLength+64] }},
		{"recovery id out of range", func(f *Frame) { f.Data[Secp256k1ClaimLength] = 27 }},
		{"zero r", func(f *Frame) { clear(f.Data[Secp256k1ClaimLength+1 : Secp256k1ClaimLength+33]) }},
		{"zero s", func(f *Frame) { clear(f.Data[Secp256k1ClaimLength+33 : Secp256k1ClaimLength+65]) }},
		{"high s", func(f *Frame) {
			// N - s is the malleable counterpart of a canonical low-s value.
			order := crypto.S256().Params().N
			sBytes := f.Data[Secp256k1ClaimLength+33 : Secp256k1ClaimLength+65]
			s2 := new(big.Int).Sub(order, new(big.Int).SetBytes(sBytes))
			s2.FillBytes(sBytes)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := build(tc.mutate).VerifyProofs(); err == nil {
				t.Fatal("expected a proof verification error")
			}
		})
	}

	// Tampering with a covered field leaves the encoding valid but the proof wrong.
	tampered := build(func(*Frame) {})
	tampered.Frames[2].Value = uint256.NewInt(999)

	if err := tampered.ValidatePayload(); err != nil {
		t.Fatalf("a tampered transaction should still be structurally valid: %v", err)
	}

	if err := tampered.VerifyProofs(); err == nil {
		t.Fatal("VerifyProofs should reject a transaction signed over different content")
	}
}

// TestFrameEnvelopeShapes checks that both base EIP-8141 and EIP-8141+EIP-8250 encode
// the 7-field payload (with reserved empty nonce_keys in base EIP-8141), round-trip
// preserving hash and signature hash, and reject legacy 6-field payloads.
func TestFrameEnvelopeShapes(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	shapes := []struct {
		name           string
		extensions     FrameExtensions
		nonceKeys      []*uint256.Int
		wantExtensions FrameExtensions
	}{
		{"8141", 0, nil, 0},
		{"8141+8250-empty", FrameExtKeyedNonces, nil, 0},
		{"8141+8250-keyed", FrameExtKeyedNonces, []*uint256.Int{uint256.NewInt(5)}, FrameExtKeyedNonces},
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			tx := NewFrameTxWithExtensions(shape.extensions, testChainID, sender, 7,
				FrameFees{GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(20e9)},
				[]*Frame{
					Secp256k1ProofFrame(sender),
					SelfVerifyFrame(FrameLimits{Execution: 5_000}),
					UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000}),
				})
			tx.NonceKeys = shape.nonceKeys

			signed, err := SignTx(NewTx(tx), testChainID.ToBig(), key)
			if err != nil {
				t.Fatalf("failed signing: %v", err)
			}

			inner, _ := signed.Inner().(*FrameTx)
			if err := inner.ValidatePayload(); err != nil {
				t.Fatalf("payload should be valid: %v", err)
			}

			encoded, err := signed.MarshalBinary()
			if err != nil {
				t.Fatalf("failed encoding: %v", err)
			}

			// Every EIP-8141 payload carries 7 fields (with nonce_keys at index 1).
			count, err := countRLPFields(encoded[1:])
			if err != nil {
				t.Fatalf("failed counting fields: %v", err)
			}

			if count != 7 {
				t.Fatalf("payload has %d fields, want 7", count)
			}

			decoded, err := DecodeTx(encoded)
			if err != nil {
				t.Fatalf("failed decoding: %v", err)
			}

			back, ok := decoded.Inner().(*FrameTx)
			if !ok {
				t.Fatalf("decoded to %T", decoded.Inner())
			}

			if back.Extensions != shape.wantExtensions {
				t.Fatalf("extensions = %s, want %s", back.Extensions, shape.wantExtensions)
			}

			if decoded.Hash() != signed.Hash() {
				t.Fatalf("hash changed: %s != %s", decoded.Hash(), signed.Hash())
			}

			if back.NonceSeq != 7 {
				t.Fatalf("nonce did not survive: %d", back.NonceSeq)
			}

			if len(back.NonceKeys) != len(shape.nonceKeys) {
				t.Fatalf("nonce keys length = %d, want %d", len(back.NonceKeys), len(shape.nonceKeys))
			}

			// Fork-parameterized helpers compute exact gas and validation without mutating back.
			if got := back.IntrinsicGasFor(shape.extensions); got != inner.IntrinsicGas() {
				t.Fatalf("IntrinsicGasFor(%s) = %d, want %d", shape.extensions, got, inner.IntrinsicGas())
			}

			if got := back.CalldataFloorGasFor(shape.extensions); got != inner.CalldataFloorGas() {
				t.Fatalf("CalldataFloorGasFor(%s) = %d, want %d", shape.extensions, got, inner.CalldataFloorGas())
			}

			if got := back.ExecutionGasFor(shape.extensions); got != inner.ExecutionGas() {
				t.Fatalf("ExecutionGasFor(%s) = %d, want %d", shape.extensions, got, inner.ExecutionGas())
			}

			if got := back.MaxGasFor(shape.extensions); got != inner.MaxGas() {
				t.Fatalf("MaxGasFor(%s) = %d, want %d", shape.extensions, got, inner.MaxGas())
			}

			if err := back.ValidatePayloadFor(shape.extensions); err != nil {
				t.Fatalf("ValidatePayloadFor(%s) rejected valid payload: %v", shape.extensions, err)
			}

			// DecodeFrameTxWithExtensions binds the chain's active extensions at decode time,
			// so gas and validation match the build path directly without manual mutation.
			decodedExt, err := DecodeFrameTxWithExtensions(encoded, shape.extensions)
			if err != nil {
				t.Fatalf("DecodeFrameTxWithExtensions failed: %v", err)
			}

			backExt, ok := decodedExt.Inner().(*FrameTx)
			if !ok {
				t.Fatalf("decoded to %T", decodedExt.Inner())
			}

			if backExt.Extensions != shape.extensions {
				t.Fatalf("decoded extensions = %s, want %s", backExt.Extensions, shape.extensions)
			}

			if decodedExt.Hash() != signed.Hash() {
				t.Fatalf("hash changed: %s != %s", decodedExt.Hash(), signed.Hash())
			}

			if backExt.IntrinsicGas() != inner.IntrinsicGas() {
				t.Fatalf("intrinsic gas = %d, want %d", backExt.IntrinsicGas(), inner.IntrinsicGas())
			}

			if backExt.CalldataFloorGas() != inner.CalldataFloorGas() {
				t.Fatalf("calldata floor gas = %d, want %d", backExt.CalldataFloorGas(), inner.CalldataFloorGas())
			}

			if backExt.MaxGas() != inner.MaxGas() {
				t.Fatalf("max gas = %d, want %d", backExt.MaxGas(), inner.MaxGas())
			}

			if err := backExt.ValidatePayload(); err != nil {
				t.Fatalf("ValidatePayload after DecodeFrameTxWithExtensions: %v", err)
			}

			// WithExtensions on a JSON-decoded tx yields identical gas math too.
			asJSON, err := signed.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON failed: %v", err)
			}

			fromJSON, err := UnmarshalJSONTx(asJSON)
			if err != nil {
				t.Fatalf("UnmarshalJSONTx failed: %v", err)
			}

			jsonInner := fromJSON.Inner().(*FrameTx).WithExtensions(shape.extensions)
			if jsonInner.IntrinsicGas() != inner.IntrinsicGas() || jsonInner.CalldataFloorGas() != inner.CalldataFloorGas() {
				t.Fatalf("JSON decoded gas mismatch: intrinsic=%d/%d floor=%d/%d",
					jsonInner.IntrinsicGas(), inner.IntrinsicGas(),
					jsonInner.CalldataFloorGas(), inner.CalldataFloorGas())
			}

			// Under base EIP-8141, non-empty nonce_keys must be rejected even though generic
			// DecodeTx inferred FrameExtKeyedNonces from the wire.
			if len(shape.nonceKeys) > 0 {
				if err := back.ValidatePayloadFor(0); err == nil {
					t.Fatal("ValidatePayloadFor(0) accepted non-empty nonce_keys")
				}

				baseDecoded, err := DecodeFrameTxWithExtensions(encoded, 0)
				if err != nil {
					t.Fatalf("DecodeFrameTxWithExtensions(0) failed: %v", err)
				}

				baseInner := baseDecoded.Inner().(*FrameTx)
				if baseInner.UsesLegacyNonce() || baseInner.UsesAccountNonce() {
					t.Fatal("DecodeFrameTxWithExtensions(0) on non-empty nonce_keys must not report legacy/account nonce")
				}

				if err := baseInner.ValidatePayload(); err == nil {
					t.Fatal("ValidatePayload after DecodeFrameTxWithExtensions(0) accepted non-empty nonce_keys")
				}
			}

			// On EIP-8250 with empty nonce_keys, rlp([]) || rlp(7) = 0xc0 0x07 (2 non-zero bytes)
			// adds 32 execution gas to intrinsic and 128 gas to calldata floor compared to base 8141.
			if shape.extensions.Has(FrameExtKeyedNonces) && len(shape.nonceKeys) == 0 {
				if diff := back.IntrinsicGasFor(FrameExtKeyedNonces) - back.IntrinsicGasFor(0); diff != 32 {
					t.Fatalf("EIP-8250 empty-key intrinsic delta = %d, want 32", diff)
				}

				if diff := back.CalldataFloorGasFor(FrameExtKeyedNonces) - back.CalldataFloorGasFor(0); diff != 128 {
					t.Fatalf("EIP-8250 empty-key floor delta = %d, want 128", diff)
				}
			}
		})
	}

	if _, err := DecodeFrameTxWithExtensions(nil, 0); err == nil {
		t.Fatal("DecodeFrameTxWithExtensions accepted empty input")
	}

	if _, err := DecodeFrameTxWithExtensions([]byte{FrameTxType}, 0); err == nil {
		t.Fatal("DecodeFrameTxWithExtensions accepted type-only input")
	}

	if _, err := DecodeFrameTxWithExtensions([]byte{DynamicFeeTxType, 0xc0}, 0); err == nil {
		t.Fatal("DecodeFrameTxWithExtensions accepted non-frame tx type")
	}

	// Pre-EIPs#12852 6-field payloads (without nonce_keys) and 8-field payloads must be rejected.
	legacySixField, err := rlp.EncodeToBytes([]any{
		testChainID,
		uint64(7),
		sender,
		[]*Frame{Secp256k1ProofFrame(sender), SelfVerifyFrame(FrameLimits{Execution: 5_000})},
		&frameFeeBudget{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
		[]common.Hash{},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := DecodeTx(append([]byte{FrameTxType}, legacySixField...)); err == nil {
		t.Fatal("legacy 6-field payload without nonce_keys was accepted")
	}

	extraEightField, err := rlp.EncodeToBytes([]any{
		testChainID,
		[]*uint256.Int{},
		uint64(7),
		sender,
		[]*Frame{Secp256k1ProofFrame(sender), SelfVerifyFrame(FrameLimits{Execution: 5_000})},
		&frameFeeBudget{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
		[]common.Hash{},
		uint64(0),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := DecodeTx(append([]byte{FrameTxType}, extraEightField...)); err == nil {
		t.Fatal("8-field payload with trailing element was accepted")
	}
}

// TestFrameWireNonceKeysAndMaxNonceSeqValidation checks wire-level rejection of
// non-canonical nonce keys (leading zero bytes, >32-byte key), wire-decoded duplicate
// nonce keys, and FrameExtKeyedNonces + empty keys + MaxNonceSeq via ValidatePayloadFor.
func TestFrameWireNonceKeysAndMaxNonceSeqValidation(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)

	encodeWithRawNonceKeys := func(rawNonceKeys rlp.RawValue, nonce uint64) []byte {
		t.Helper()

		payload, err := rlp.EncodeToBytes([]any{
			testChainID,
			rawNonceKeys,
			nonce,
			sender,
			[]*Frame{
				Secp256k1ProofFrame(sender),
				SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			},
			&frameFeeBudget{MaxFee: uint256.NewInt(1e15), GasTipCap: uint256.NewInt(1)},
			[]common.Hash{},
		})
		if err != nil {
			t.Fatalf("failed encoding test payload: %v", err)
		}

		return append([]byte{FrameTxType}, payload...)
	}

	// Non-canonical RLP nonce keys must be rejected at decode time.
	key33 := append([]byte{0x01}, make([]byte, 32)...)
	raw33KeyList, err := rlp.EncodeToBytes([][]byte{key33})
	if err != nil {
		t.Fatalf("failed encoding 33-byte key list: %v", err)
	}

	nonCanonicalCases := []struct {
		name         string
		rawNonceKeys rlp.RawValue
	}{
		{"leading zero byte for zero", rlp.RawValue{0xc1, 0x00}},
		{"leading zero byte multi-byte", rlp.RawValue{0xc3, 0x82, 0x00, 0x01}},
		{"33-byte key overflows uint256", rlp.RawValue(raw33KeyList)},
	}

	for _, tc := range nonCanonicalCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := encodeWithRawNonceKeys(tc.rawNonceKeys, 0)

			if _, err := DecodeTx(raw); err == nil {
				t.Fatalf("DecodeTx accepted non-canonical nonce keys (%s)", tc.name)
			}

			if _, err := DecodeFrameTxWithExtensions(raw, FrameExtKeyedNonces); err == nil {
				t.Fatalf("DecodeFrameTxWithExtensions accepted non-canonical nonce keys (%s)", tc.name)
			}
		})
	}

	// Wire-decoded duplicate nonce keys must be rejected by static validation.
	t.Run("wire duplicate nonce keys", func(t *testing.T) {
		rawDupList, err := rlp.EncodeToBytes([]*uint256.Int{uint256.NewInt(7), uint256.NewInt(7)})
		if err != nil {
			t.Fatalf("failed encoding duplicate key list: %v", err)
		}

		raw := encodeWithRawNonceKeys(rlp.RawValue(rawDupList), 0)

		decoded, err := DecodeFrameTxWithExtensions(raw, FrameExtKeyedNonces)
		if err != nil {
			t.Fatalf("DecodeFrameTxWithExtensions failed: %v", err)
		}

		inner := decoded.Inner().(*FrameTx)
		if err := inner.ValidatePayload(); err == nil {
			t.Fatal("ValidatePayload accepted wire-decoded duplicate nonce keys")
		}

		if err := inner.ValidatePayloadFor(FrameExtKeyedNonces); err == nil {
			t.Fatal("ValidatePayloadFor(FrameExtKeyedNonces) accepted wire-decoded duplicate nonce keys")
		}

		if err := inner.ValidatePayloadFor(0); err == nil {
			t.Fatal("ValidatePayloadFor(0) accepted wire-decoded duplicate nonce keys")
		}
	})

	// Empty nonce_keys with MaxNonceSeq must be rejected under ValidatePayloadFor(FrameExtKeyedNonces).
	t.Run("empty nonce keys with MaxNonceSeq under ValidatePayloadFor", func(t *testing.T) {
		tx := NewFrameTxWithExtensions(FrameExtKeyedNonces, testChainID, sender, MaxNonceSeq,
			FrameFees{GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(20e9)},
			[]*Frame{
				Secp256k1ProofFrame(sender),
				SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			})

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		if err := tx.ValidatePayloadFor(FrameExtKeyedNonces); err == nil {
			t.Fatal("ValidatePayloadFor(FrameExtKeyedNonces) accepted empty nonce_keys with MaxNonceSeq")
		}

		if err := tx.ValidatePayloadFor(0); err == nil {
			t.Fatal("ValidatePayloadFor(0) accepted empty nonce_keys with MaxNonceSeq")
		}

		encoded, err := NewTx(tx).MarshalBinary()
		if err != nil {
			t.Fatalf("MarshalBinary failed: %v", err)
		}

		decoded, err := DecodeFrameTxWithExtensions(encoded, FrameExtKeyedNonces)
		if err != nil {
			t.Fatalf("DecodeFrameTxWithExtensions failed: %v", err)
		}

		if err := decoded.Inner().(*FrameTx).ValidatePayloadFor(FrameExtKeyedNonces); err == nil {
			t.Fatal("wire-decoded tx with empty nonce_keys and MaxNonceSeq passed ValidatePayloadFor(FrameExtKeyedNonces)")
		}
	})
}

// countRLPFields returns the number of top-level elements in an RLP list.
func countRLPFields(payload []byte) (int, error) {
	content, _, err := rlp.SplitList(payload)
	if err != nil {
		return 0, err
	}

	count := 0

	for len(content) > 0 {
		_, _, rest, err := rlp.Split(content)
		if err != nil {
			return 0, err
		}

		count++
		content = rest
	}

	return count, nil
}

// TestFrameExtensionMismatch checks that fields belonging to an inactive extension are
// rejected rather than silently dropped at encoding time.
func TestFrameExtensionMismatch(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")

	base := func() *FrameTx {
		return NewFrameTxWithExtensions(0, testChainID, sender, 1,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)},
			[]*Frame{
				Secp256k1ProofFrame(sender),
				SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			})
	}

	withKeys := base()
	withKeys.NonceKeys = []*uint256.Int{new(uint256.Int)}

	if err := withKeys.ValidatePayload(); err == nil {
		t.Fatal("nonce keys without the EIP-8250 extension should be rejected")
	}

	atMaxNonce := base()
	atMaxNonce.NonceSeq = MaxNonceSeq

	if err := atMaxNonce.ValidatePayload(); err == nil {
		t.Fatal("nonce at 2^64-1 without the EIP-8250 extension should be rejected")
	}
}

// TestFrameAssertMode checks EIP-7906's ASSERT mode: it is a valid mode, it must form
// a trailing suffix, and it is classified for display.
func TestFrameAssertMode(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("failed generating key: %v", err)
	}

	sender := crypto.PubkeyToAddress(key.PublicKey)
	assertions := common.HexToAddress("0xeeee000000000000000000000000000000000006")

	build := func(frames ...*Frame) *FrameTx {
		all := append([]*Frame{Secp256k1ProofFrame(sender)}, frames...)
		tx := NewFrameTx(testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)}, all)

		if err := tx.SignPayload(testChainID.ToBig(), key); err != nil {
			t.Fatalf("failed signing: %v", err)
		}

		return tx
	}

	userOp := func() *Frame {
		return UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000})
	}

	assert := func() *Frame {
		return AssertFrame(assertions, []byte{0x01}, FrameLimits{Execution: 20_000})
	}

	// A trailing suffix of ASSERT frames is valid.
	valid := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), userOp(), assert(), assert())
	if err := valid.ValidatePayload(); err != nil {
		t.Fatalf("a trailing ASSERT suffix should be valid: %v", err)
	}

	if err := valid.ValidateMempoolPrefix(); err != nil {
		t.Fatalf("ASSERT frames sit outside the validation prefix: %v", err)
	}

	if species := valid.Frames[3].Species(sender); species != SpeciesAssert {
		t.Fatalf("ASSERT frame classified as %s", species)
	}

	if idx := valid.AssertIndex(); idx != 3 {
		t.Fatalf("AssertIndex = %d, want 3", idx)
	}

	// A non-ASSERT frame after an ASSERT frame is invalid.
	interleaved := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), assert(), userOp())
	if err := interleaved.ValidatePayload(); err == nil {
		t.Fatal("a frame following an ASSERT frame should be rejected")
	}

	// The mode after the last defined one remains unknown.
	bad := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), userOp())
	bad.Frames[2].Mode = FrameModeDepVerify + 1

	if err := bad.ValidatePayload(); err == nil {
		t.Fatal("an undefined mode should be rejected")
	}

	// An ASSERT frame carrying value is rejected, as for any non-SENDER frame.
	valued := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), assert())
	valued.Frames[2].Value = uint256.NewInt(1)

	if err := valued.ValidatePayload(); err == nil {
		t.Fatal("an ASSERT frame carrying value should be rejected")
	}
}

// TestDurableFrames checks which frames' effects survive, which a frame's own status
// does not answer: an unrolled atomic batch and a failed ASSERT both discard the
// effects of frames that report success.
func TestDurableFrames(t *testing.T) {
	sender := common.HexToAddress("0xaaaa000000000000000000000000000000000001")
	assertions := common.HexToAddress("0xeeee000000000000000000000000000000000006")

	userOp := func() *Frame {
		return UserOpFrame(&testTarget, nil, nil, FrameLimits{Execution: 30_000})
	}

	build := func(frames ...*Frame) *FrameTx {
		return NewFrameTx(testChainID, sender, 0,
			FrameFees{GasFeeCap: uint256.NewInt(1e9)}, frames)
	}

	statuses := func(codes ...uint64) *FrameReceiptExtra {
		extra := &FrameReceiptExtra{}
		for _, code := range codes {
			extra.Frames = append(extra.Frames, &FrameReceipt{Status: code})
		}

		return extra
	}

	t.Run("all succeed", func(t *testing.T) {
		tx := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), userOp(), userOp())
		got := statuses(1, 1, 1).DurableFrames(tx)

		for i, ok := range got {
			if !ok {
				t.Fatalf("frame %d should be durable", i)
			}
		}
	})

	t.Run("atomic batch unrolled", func(t *testing.T) {
		// Frames 1 and 2 form a batch with frame 3 closing it; frame 2 fails, so all
		// three lose their effects while frame 1 still reports success.
		tx := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}),
			userOp().WithAtomicBatch(), userOp().WithAtomicBatch(), userOp())
		got := statuses(1, 1, 0, 2).DurableFrames(tx)

		want := []bool{true, false, false, false}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("frame %d durable = %v, want %v (got %v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("assert reverts the body", func(t *testing.T) {
		// Every frame reports success except the ASSERT one, yet nothing after the
		// validation prefix survives.
		tx := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), userOp(), userOp(),
			AssertFrame(assertions, nil, FrameLimits{Execution: 20_000}))
		extra := statuses(1, 1, 1, 0)

		if !extra.AssertReverted(tx) {
			t.Fatal("a failed ASSERT frame should revert the body")
		}

		got := extra.DurableFrames(tx)

		want := []bool{true, false, false, false}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("frame %d durable = %v, want %v (got %v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("assert succeeds", func(t *testing.T) {
		tx := build(SelfVerifyFrame(FrameLimits{Execution: 5_000}), userOp(),
			AssertFrame(assertions, nil, FrameLimits{Execution: 20_000}))
		extra := statuses(1, 1, 1)

		if extra.AssertReverted(tx) {
			t.Fatal("a successful ASSERT frame should not revert the body")
		}

		for i, ok := range extra.DurableFrames(tx) {
			if !ok {
				t.Fatalf("frame %d should be durable", i)
			}
		}
	})
}

// TestFrameJSONStateLimitSpellings checks that both spellings ethrex has shipped for a
// frame's state gas limit decode to the same value. Reading only one of them leaves
// every frame from the other build with a state limit of zero, which changes the
// transaction's hash on re-encoding and is invisible in a round trip against ourselves.
func TestFrameJSONStateLimitSpellings(t *testing.T) {
	for _, key := range []string{"stateLimit", "stateGasLimit", "stateGas"} {
		t.Run(key, func(t *testing.T) {
			raw := []byte(`{"mode":"0x2","flags":"0x0","gasLimit":"0x3d090","` + key + `":"0x2710","value":"0x0","data":"0x"}`)

			var frame jsonFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatalf("failed to decode frame: %v", err)
			}

			if got := frame.stateLimit(); got != 0x2710 {
				t.Errorf("state limit read as %d, want %d", got, 0x2710)
			}
		})
	}
}

// TestSetDelegateFrame checks EIP-8141's default-code set-delegate frame builder
// (EIPs#12975): SENDER frame targeting tx.sender with 0x00 || delegate.
func TestSetDelegateFrame(t *testing.T) {
	delegate := common.HexToAddress("0x00000000000000000000000000000000000a11ce")
	limits := FrameLimits{
		Execution: SetSelfDelegateAccessGas + SetSelfDelegateWriteGas,
		State:     StateBytesPerAuthBase * CostPerStateByte,
	}

	frame := SetDelegateFrame(delegate, limits)
	if frame.Mode != FrameModeSender || frame.Flags != ApproveNone || frame.Target != nil {
		t.Fatalf("unexpected frame header: mode=%d flags=%d target=%v", frame.Mode, frame.Flags, frame.Target)
	}

	if len(frame.Data) != SetDelegateDataLength {
		t.Fatalf("data length = %d, want %d", len(frame.Data), SetDelegateDataLength)
	}

	if frame.Data[0] != SetDelegateSelector {
		t.Fatalf("selector = %x, want %x", frame.Data[0], SetDelegateSelector)
	}

	if !bytes.Equal(frame.Data[1:], delegate.Bytes()) {
		t.Fatalf("delegate = %x, want %x", frame.Data[1:], delegate.Bytes())
	}
}

// TestSetKeyFrame checks EIP-8141's default-code set-key frame builder (EIPs#12975):
// SENDER frame targeting tx.sender with 0x01 || verifier || key (32..64 bytes).
func TestSetKeyFrame(t *testing.T) {
	key40 := bytes.Repeat([]byte{0xab}, LeanSphincsPublicKeyLength)
	limits := FrameLimits{
		Execution: SetSelfDelegateAccessGas + SetSelfDelegateWriteGas + 5_000,
		State:     (StateBytesPerAuthBase + 2*StateBytesPerStorageSet) * CostPerStateByte,
	}

	frame := SetKeyFrame(LeanSphincsVerifier, key40, limits)
	if frame.Mode != FrameModeSender || frame.Flags != ApproveNone || frame.Target != nil {
		t.Fatalf("unexpected frame header: mode=%d flags=%d target=%v", frame.Mode, frame.Flags, frame.Target)
	}

	if got, want := len(frame.Data), 1+20+len(key40); got != want {
		t.Fatalf("data length = %d, want %d", got, want)
	}

	if frame.Data[0] != SetKeySelector {
		t.Fatalf("selector = %x, want %x", frame.Data[0], SetKeySelector)
	}

	if !bytes.Equal(frame.Data[1:21], LeanSphincsVerifier.Bytes()) {
		t.Fatalf("verifier = %x, want %x", frame.Data[1:21], LeanSphincsVerifier)
	}

	if !bytes.Equal(frame.Data[21:], key40) {
		t.Fatalf("key = %x, want %x", frame.Data[21:], key40)
	}
}
