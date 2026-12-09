package selfdelegate

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

type fakeRPCError struct {
	code int
	msg  string
}

func (e fakeRPCError) Error() string  { return e.msg }
func (e fakeRPCError) ErrorCode() int { return e.code }

func newTestWalletPool(preAmsterdam bool) *spamoor.WalletPool {
	poolCtx, cancel := context.WithCancel(context.Background())
	cancel()

	logger := logrus.New()
	txpool := spamoor.NewTxPool(&spamoor.TxPoolOptions{
		Context:              poolCtx,
		Logger:               logrus.NewEntry(logger),
		ClientPool:           spamoor.NewClientPool(poolCtx, logger),
		PreAmsterdamFeeModel: preAmsterdam,
	})

	return spamoor.NewWalletPool(poolCtx, logger, nil, nil, txpool)
}

func TestScenarioFlagsAndInit(t *testing.T) {
	t.Parallel()

	newTestScenario := func() *Scenario {
		s, ok := newScenario(logrus.New()).(*Scenario)
		if !ok {
			t.Fatal("newScenario did not return *Scenario")
		}

		return s
	}

	newTestOpts := func(cfg string) *scenario.Options {
		return &scenario.Options{
			WalletPool: newTestWalletPool(false),
			Config:     cfg,
		}
	}

	t.Run("defaults and flags", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		fs := pflag.NewFlagSet("selfdelegate", pflag.ContinueOnError)

		if err := s.Flags(fs); err != nil {
			t.Fatalf("Flags: %v", err)
		}

		if err := fs.Parse([]string{
			"--opcode", "0xa8",
			"--cases", "lifecycle,ecrecover-restriction",
			"--count", "4",
			"--timeout", "15m",
			"--envelope", "base",
			"--rebroadcast", "0",
		}); err != nil {
			t.Fatalf("Parse flags: %v", err)
		}

		if err := s.Init(newTestOpts("")); err != nil {
			t.Fatalf("Init: %v", err)
		}

		if s.opcode != 0xa8 {
			t.Fatalf("opcode = 0x%02x, want 0xa8", s.opcode)
		}

		if s.timeout != 15*time.Minute {
			t.Fatalf("timeout = %v, want 15m", s.timeout)
		}

		if s.requiresFrame {
			t.Fatalf("expected requiresFrame=false for non-frame cases")
		}

		if s.autoDetect || s.extensions != 0 {
			t.Fatalf("expected pinned base envelope (autoDetect=false, ext=0), got autoDetect=%v ext=%v", s.autoDetect, s.extensions)
		}

		if s.options.Rebroadcast != 0 {
			t.Fatalf("rebroadcast = %d, want 0", s.options.Rebroadcast)
		}

		if len(s.caseNames) != 2 || s.caseNames[0] != "lifecycle" || s.caseNames[1] != "ecrecover-restriction" {
			t.Fatalf("unexpected selected cases: %v", s.caseNames)
		}
	})

	t.Run("all cases require frame support", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		if err := s.Init(newTestOpts("")); err != nil {
			t.Fatalf("Init with defaults: %v", err)
		}

		if s.opcode != DefaultSetSelfDelegateOpcode {
			t.Fatalf("default opcode = 0x%02x, want 0x%02x", s.opcode, DefaultSetSelfDelegateOpcode)
		}

		if !s.requiresFrame || !s.autoDetect || s.options.Rebroadcast != 1 {
			t.Fatalf("unexpected default state: requiresFrame=%v autoDetect=%v rebroadcast=%d",
				s.requiresFrame, s.autoDetect, s.options.Rebroadcast)
		}

		if len(s.cases) != len(defaultCaseNames()) {
			t.Fatalf("got %d cases, want %d default cases", len(s.cases), len(defaultCaseNames()))
		}

		if slices.Contains(s.caseNames, "ecrecover-vouch") {
			t.Fatalf("opt-in case ecrecover-vouch must not be included in default 'all' selection: %v", s.caseNames)
		}
	})

	t.Run("yaml config validation", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		cfg := "total_count: 5\nthroughput: 1\nrebroadcast: 1\nopcode: '0xaa'\nenvelope: keyed\ncases: frame-rotate,pure-ecrecover-halt\ntimeout: 30s\n"

		if err := s.Init(newTestOpts(cfg)); err != nil {
			t.Fatalf("Init with YAML config: %v", err)
		}

		if s.opcode != 0xaa || !s.requiresFrame || len(s.cases) != 2 || s.timeout != 30*time.Second || s.autoDetect || s.extensions != txtypes.FrameExtKeyedNonces {
			t.Fatalf("unexpected state after YAML init: opcode=0x%02x requiresFrame=%v cases=%v timeout=%v autoDetect=%v ext=%v",
				s.opcode, s.requiresFrame, s.caseNames, s.timeout, s.autoDetect, s.extensions)
		}
	})

	t.Run("rejects zero fund_amount when ephemeral funding is required", func(t *testing.T) {
		t.Parallel()

		for _, caseName := range []string{"lifecycle", "self-retire-ecdsa", "frame-rotate", "pure-ecrecover-halt"} {
			s := newTestScenario()
			s.options.Cases = caseName
			s.options.FundAmount = 0

			if err := s.Init(newTestOpts("")); err == nil {
				t.Errorf("expected error for fund_amount=0 with case %q", caseName)
			}
		}

		s := newTestScenario()
		s.options.Cases = "deferred-and-last-wins,ecrecover-restriction,ecrecover-vouch"
		s.options.FundAmount = 0

		if err := s.Init(newTestOpts("")); err != nil {
			t.Fatalf("expected fund_amount=0 to succeed for cases without ephemeral funding: %v", err)
		}
	})

	t.Run("rejects invalid opcode, envelope, unknown case, invalid timeout, and zero limits", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		s.options.Opcode = "0x1ff"

		if err := s.Init(newTestOpts("")); err == nil {
			t.Fatal("expected error for out-of-range opcode")
		}

		s = newTestScenario()
		s.options.Envelope = "invalid-envelope"

		if err := s.Init(newTestOpts("")); err == nil {
			t.Fatal("expected error for invalid envelope")
		}

		s = newTestScenario()
		s.options.Cases = "nonexistent-case"

		if err := s.Init(newTestOpts("")); err == nil {
			t.Fatal("expected error for unknown case")
		}

		s = newTestScenario()
		s.options.Timeout = "not-a-duration"

		if err := s.Init(newTestOpts("")); err == nil {
			t.Fatal("expected error for invalid timeout")
		}

		s = newTestScenario()
		s.options.TotalCount = 0
		s.options.Throughput = 0

		if err := s.Init(newTestOpts("")); err == nil {
			t.Fatal("expected error when both count and throughput are zero")
		}
	})
}

func TestCheckFrameTxSupportGuards(t *testing.T) {
	t.Parallel()

	s, ok := newScenario(logrus.New()).(*Scenario)
	if !ok {
		t.Fatal("newScenario did not return *Scenario")
	}

	// Pre-Amsterdam fee model must be rejected with the standard Amsterdam error.
	s.walletPool = newTestWalletPool(true)

	err := s.checkFrameTxSupport(context.Background())
	if err == nil || !strings.Contains(err.Error(), "--pre-amsterdam-fee-model") {
		t.Fatalf("checkFrameTxSupport(pre-amsterdam) = %v, want --pre-amsterdam-fee-model error", err)
	}

	// Cancelled context on an Amsterdam pool must return context.Canceled without hanging.
	s.walletPool = newTestWalletPool(false)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := s.checkFrameTxSupport(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkFrameTxSupport(canceled) = %v, want context.Canceled", err)
	}
}

func TestSetCodeGasFloor(t *testing.T) {
	t.Parallel()

	if got := setCodeGasFloor(0, false, spamoor.CostPerStateByte); got != 0 {
		t.Fatalf("setCodeGasFloor(0) = %d, want 0", got)
	}

	// On Amsterdam (cpsb=1530), 1 authorization intrinsic alone is 21_000 + 7_500 + (23+120)*1530 = 247_290.
	amsterdamIntrinsic := uint64(21_000) + 7_500 + (spamoor.AuthorizationCreationSize+spamoor.AccountCreationSize)*spamoor.CostPerStateByte

	emptyFloor := setCodeGasFloor(1, false, spamoor.CostPerStateByte)
	if emptyFloor <= amsterdamIntrinsic {
		t.Fatalf("Amsterdam empty SetCode floor %d must exceed EIP-8037 intrinsic %d", emptyFloor, amsterdamIntrinsic)
	}

	callFloor := setCodeGasFloor(1, true, spamoor.CostPerStateByte)
	minCallExpected := amsterdamIntrinsic + 2*txtypes.StateBytesPerStorageSet*spamoor.CostPerStateByte
	if callFloor <= minCallExpected {
		t.Fatalf("Amsterdam call SetCode floor %d must exceed intrinsic + 2 cold SSTOREs (%d)", callFloor, minCallExpected)
	}

	// Pre-Amsterdam (cpsb=0) still returns safe floors.
	if got := setCodeGasFloor(1, false, 0); got < setCodeLegacyEmptyMinGas {
		t.Fatalf("pre-Amsterdam empty floor = %d, want >= %d", got, setCodeLegacyEmptyMinGas)
	}

	if got := setCodeGasFloor(1, true, 0); got < setCodeLegacyCallMinGas {
		t.Fatalf("pre-Amsterdam call floor = %d, want >= %d", got, setCodeLegacyCallMinGas)
	}
}

func TestWalletRefillAmounts(t *testing.T) {
	t.Parallel()

	// Default 0.01 ETH fund_amount: refill stays at 5 ETH floor, balance > 1 ETH, refill > balance.
	refill, balance := walletRefillAmounts(ScenarioDefaultOptions.FundAmount)
	if refill.Cmp(balance) <= 0 {
		t.Fatalf("refill (%s) must exceed balance threshold (%s)", refill, balance)
	}

	// Large 2 ETH fund_amount: refill scales well above 5 ETH and strictly exceeds threshold.
	largeRefill, largeBalance := walletRefillAmounts(2_000_000_000)
	if largeRefill.Cmp(refill) <= 0 || largeRefill.Cmp(largeBalance) <= 0 {
		t.Fatalf("large fund_amount scaling failed: refill=%s balance=%s", largeRefill, largeBalance)
	}
}

func TestFixtureSaltAndProbeKeyDeterminism(t *testing.T) {
	t.Parallel()

	s1 := fixtureSalt("delegateA")
	s2 := fixtureSalt("delegateA")
	if s1 != s2 {
		t.Fatal("fixtureSalt is not deterministic")
	}

	if s1 == fixtureSalt("delegateB") {
		t.Fatal("distinct fixtures collided on CREATE2 salt")
	}

	deployerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	deployer := spamoor.NewWallet(deployerKey, crypto.PubkeyToAddress(deployerKey.PublicKey))
	delegateA := common.HexToAddress("0x1111111111111111111111111111111111111111")
	delegateB := common.HexToAddress("0x2222222222222222222222222222222222222222")

	k1, err := deriveProbeKey(deployer, delegateA)
	if err != nil {
		t.Fatalf("deriveProbeKey 1: %v", err)
	}

	k2, err := deriveProbeKey(deployer, delegateA)
	if err != nil {
		t.Fatalf("deriveProbeKey 2: %v", err)
	}

	k3, err := deriveProbeKey(deployer, delegateB)
	if err != nil {
		t.Fatalf("deriveProbeKey 3: %v", err)
	}

	if crypto.PubkeyToAddress(k1.PublicKey) != crypto.PubkeyToAddress(k2.PublicKey) {
		t.Fatal("deriveProbeKey is not deterministic")
	}

	if crypto.PubkeyToAddress(k1.PublicKey) == crypto.PubkeyToAddress(k3.PublicKey) {
		t.Fatal("deriveProbeKey did not vary with delegateA address")
	}
}

func TestIsProtocolRejection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// nil error -> not rejected, no abort.
	if rejected, abortErr := isProtocolRejection(ctx, nil); rejected || abortErr != nil {
		t.Fatalf("nil err -> (%v, %v), want (false, nil)", rejected, abortErr)
	}

	if rejected, abortErr := isCallHaltRejection(ctx, nil); rejected || abortErr != nil {
		t.Fatalf("call nil err -> (%v, %v), want (false, nil)", rejected, abortErr)
	}

	// Actual protocol/mempool rejections -> PASS.
	protocolRejections := []fakeRPCError{
		{code: -32000, msg: "invalid sender"},
		{code: -32000, msg: "ECDSA disabled for delegated account"},
		{code: -32003, msg: "transaction rejected: verify frame halted"},
		{code: 3, msg: "execution reverted"},
	}
	for _, rpcErr := range protocolRejections {
		if rejected, abortErr := isProtocolRejection(ctx, rpcErr); !rejected || abortErr != nil {
			t.Errorf("isProtocolRejection(%+v) = (%v, %v), want (true, nil)", rpcErr, rejected, abortErr)
		}
	}

	// Actual eth_call execution halts -> PASS.
	callHalts := []fakeRPCError{
		{code: -32000, msg: "invalid opcode: opcode 0xa7 not defined"},
		{code: -32000, msg: "SETSELFDELEGATE called on non-delegated account"},
		{code: 3, msg: "execution reverted"},
	}
	for _, rpcErr := range callHalts {
		if rejected, abortErr := isCallHaltRejection(ctx, rpcErr); !rejected || abortErr != nil {
			t.Errorf("isCallHaltRejection(%+v) = (%v, %v), want (true, nil)", rpcErr, rejected, abortErr)
		}
	}

	// Unrelated RPC errors must fail closed (rejected=false, abortErr!=nil) instead of counting as PASS.
	unrelatedTxErrors := []fakeRPCError{
		{code: -32000, msg: "nonce too low: next nonce 5, tx nonce 4"},
		{code: -32000, msg: "insufficient funds for gas * price + value"},
		{code: -32000, msg: "max fee per gas less than block base fee"},
		{code: -32000, msg: "replacement transaction underpriced"},
		{code: -32000, msg: "already known"},
		{code: -32000, msg: "txpool is full"},
		{code: -32000, msg: "header not found"},
		{code: -32601, msg: "the method eth_sendRawTransaction does not exist/is not available"},
		{code: -32601, msg: "Method not found"},
		{code: -32602, msg: "invalid params"},
		{code: -32603, msg: "internal error"},
		{code: -32700, msg: "parse error"},
	}
	for _, rpcErr := range unrelatedTxErrors {
		rejected, abortErr := isProtocolRejection(ctx, rpcErr)
		if rejected || !errors.Is(abortErr, rpcErr) {
			t.Errorf("isProtocolRejection(%+v) = (%v, %v), want (false, err)", rpcErr, rejected, abortErr)
		}
	}

	// JSON-RPC protocol/internal error codes must also fail closed for eth_call halts.
	callProtocolErrors := []fakeRPCError{
		{code: -32601, msg: "method not found"},
		{code: -32602, msg: "invalid argument 0: hex string without 0x prefix"},
		{code: -32603, msg: "internal error"},
		{code: -32700, msg: "parse error"},
		{code: -32000, msg: "header not found"},
	}
	for _, rpcErr := range callProtocolErrors {
		rejected, abortErr := isCallHaltRejection(ctx, rpcErr)
		if rejected || !errors.Is(abortErr, rpcErr) {
			t.Errorf("isCallHaltRejection(%+v) = (%v, %v), want (false, err)", rpcErr, rejected, abortErr)
		}
	}

	// Non-RPC transport error -> abort case instead of false-positive PASS.
	transportErr := errors.New("connection refused")
	if rejected, abortErr := isProtocolRejection(ctx, transportErr); rejected || !errors.Is(abortErr, transportErr) {
		t.Fatalf("transport err -> (%v, %v), want (false, transportErr)", rejected, abortErr)
	}

	// Cancelled context -> abort with ctx.Err() even if an rpc.Error was also returned.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if rejected, abortErr := isProtocolRejection(canceledCtx, fakeRPCError{code: -32000, msg: "canceled"}); rejected || !errors.Is(abortErr, context.Canceled) {
		t.Fatalf("canceled ctx -> (%v, %v), want (false, context.Canceled)", rejected, abortErr)
	}
}

func TestSelectCasesAndWord(t *testing.T) {
	t.Parallel()

	s := &Scenario{}

	cases := []struct {
		spec        string
		wantCount   int
		wantFrame   bool
		wantFunding bool
		wantVouch   bool
		wantErr     bool
	}{
		{"", len(defaultCaseNames()), true, true, false, false},
		{"all", len(defaultCaseNames()), true, true, false, false},
		{"lifecycle", 1, false, true, false, false},
		{"deferred-and-last-wins,ecrecover-restriction", 2, false, false, false, false},
		{" lifecycle , lifecycle , self-retire-ecdsa ", 2, false, true, false, false},
		{"frame-rotate", 1, true, true, false, false},
		{"ecrecover-vouch", 1, false, false, true, false},
		{"all,ecrecover-vouch", len(caseTable), true, true, true, false},
		{"ecrecover-vouch,all", len(caseTable), true, true, true, false},
		{"lifecycle,ecrecover-vouch", 2, false, true, true, false},
		{", ,", len(defaultCaseNames()), true, true, false, false},
		{"lifecycle,unknown", 0, false, false, false, true},
		{"all,unknown", 0, false, false, false, true},
	}

	for _, tc := range cases {
		sel, err := selectCases(s, tc.spec)
		if tc.wantErr {
			if err == nil {
				t.Errorf("selectCases(%q) succeeded, want error", tc.spec)
			}

			continue
		}

		if err != nil {
			t.Errorf("selectCases(%q) unexpected error: %v", tc.spec, err)
			continue
		}

		gotVouch := slices.Contains(sel.names, "ecrecover-vouch")
		if len(sel.fns) != tc.wantCount || len(sel.names) != tc.wantCount || sel.requiresFrame != tc.wantFrame || sel.requiresFunding != tc.wantFunding || gotVouch != tc.wantVouch {
			t.Errorf("selectCases(%q) = (len=%d, frame=%v, funding=%v, vouch=%v, names=%v), want (len=%d, frame=%v, funding=%v, vouch=%v)",
				tc.spec, len(sel.fns), sel.requiresFrame, sel.requiresFunding, gotVouch, sel.names, tc.wantCount, tc.wantFrame, tc.wantFunding, tc.wantVouch)
		}
	}

	if wordEq(nil, 0) {
		t.Fatal("wordEq(nil, 0) = true, want false")
	}

	if wordEq(make([]byte, 31), 0) {
		t.Fatal("wordEq(31 bytes, 0) = true, want false")
	}

	if !wordEq(slotKey(9507).Bytes(), 9507) {
		t.Fatal("wordEq(9507, 9507) = false, want true")
	}

	if got, ok := wordUint64(slotKey(9507).Bytes()); !ok || got != 9507 {
		t.Fatalf("wordUint64(9507) = (%d, %v), want (9507, true)", got, ok)
	}

	// Non-zero upper 24 bytes must NOT truncate to the low 64 bits.
	dirty := slotKey(9507)
	dirty[0] = 0x01
	if wordEq(dirty.Bytes(), 9507) {
		t.Fatal("wordEq matched word with non-zero high byte")
	}

	if got, ok := wordUint64(dirty.Bytes()); ok {
		t.Fatalf("wordUint64(dirty) = (%d, true), want ok=false", got)
	}
}

func TestEcrecoverInputRecoversSigner(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	wantAddr := crypto.PubkeyToAddress(key.PublicKey)

	input, err := ecrecoverInput(key)
	if err != nil {
		t.Fatalf("ecrecoverInput: %v", err)
	}

	if len(input) != 128 {
		t.Fatalf("ecrecoverInput length = %d, want 128", len(input))
	}

	digest := input[:32]
	v := input[63]

	if v != 27 && v != 28 {
		t.Fatalf("unexpected v=%d", v)
	}

	sig := make([]byte, 65)
	copy(sig[:64], input[64:128])
	sig[64] = v - 27

	pub, err := crypto.SigToPub(digest, sig)
	if err != nil {
		t.Fatalf("SigToPub: %v", err)
	}

	if got := crypto.PubkeyToAddress(*pub); got != wantAddr {
		t.Fatalf("recovered %s, want %s", got, wantAddr)
	}

	invalid := invalidEcrecoverInput()
	if len(invalid) != 128 || invalid[63] != 27 {
		t.Fatalf("unexpected invalidEcrecoverInput")
	}
}

func TestBuildSignedECDSATx(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	chainID := big.NewInt(7014190335)
	to := crypto.PubkeyToAddress(key.PublicKey)
	delegateB := common.HexToAddress("0x000000000000000000000000000000000000b0b0")

	signed, raw, err := buildSignedECDSATx(
		chainID,
		key,
		3,
		to,
		nil,
		setSelfDelegateCalldata(delegateB),
		ecdsaRefusedTxGas,
		uint256.NewInt(20e9),
		uint256.NewInt(2e9),
	)
	if err != nil {
		t.Fatalf("buildSignedECDSATx: %v", err)
	}

	if len(raw) == 0 || signed.Type() != txtypes.DynamicFeeTxType {
		t.Fatalf("unexpected signed tx type=%d rawLen=%d", signed.Type(), len(raw))
	}

	decoded := new(txtypes.Transaction)
	if err := decoded.UnmarshalBinary(raw); err != nil {
		t.Fatalf("UnmarshalBinary: %v", err)
	}

	sender, err := decoded.From(chainID)
	if err != nil {
		t.Fatalf("From: %v", err)
	}

	if sender != to || decoded.Nonce() != 3 || !bytes.Equal(decoded.Data(), setSelfDelegateCalldata(delegateB)) {
		t.Fatalf("decoded tx mismatch: sender=%s nonce=%d data=%x", sender, decoded.Nonce(), decoded.Data())
	}
}

func TestBuildRotateAndVerifyFrameTxs(t *testing.T) {
	t.Parallel()

	p256Key, p256Signer, err := generateP256Key()
	if err != nil {
		t.Fatal(err)
	}

	sender := common.HexToAddress("0x1111111111111111111111111111111111111111")
	delegateB := common.HexToAddress("0x2222222222222222222222222222222222222222")

	for _, ext := range []txtypes.FrameExtensions{0, txtypes.FrameExtKeyedNonces} {
		tx, raw, err := buildRotateFrameTx(
			ext,
			big.NewInt(7),
			sender,
			1,
			p256Key,
			p256Signer,
			delegateB,
			delegateTagB,
			uint256.NewInt(20e9),
			uint256.NewInt(2e9),
		)
		if err != nil {
			t.Fatalf("buildRotateFrameTx(ext=%v): %v", ext, err)
		}

		if len(raw) == 0 {
			t.Fatalf("empty raw frame tx")
		}

		frameTx, ok := tx.Inner().(*txtypes.FrameTx)
		if !ok {
			t.Fatalf("expected *txtypes.FrameTx")
		}

		if frameTx.Sender != sender || frameTx.NonceSeq != 1 || len(frameTx.Frames) != 4 {
			t.Fatalf("unexpected frameTx fields: sender=%s nonce=%d frames=%d", frameTx.Sender, frameTx.NonceSeq, len(frameTx.Frames))
		}

		key, msg, proof, ok := frameTx.Frames[0].ProofClaim()
		if !ok || *frameTx.Frames[0].Target != txtypes.P256Verifier || key != p256Signer || msg != (common.Hash{}) || len(proof) != txtypes.P256ProofLength {
			t.Fatalf("frame 0 is not a signed P-256 proof frame")
		}

		if !bytes.Equal(frameTx.Frames[2].Data, setSelfDelegateCalldata(delegateB)) || frameTx.Frames[2].Limits.State < frameStorageSetStateGas {
			t.Fatalf("frame 2 mismatch: data=%x stateGas=%d", frameTx.Frames[2].Data, frameTx.Frames[2].Limits.State)
		}

		if !bytes.Equal(frameTx.Frames[3].Data, requireTagCalldata(delegateTagB)) || frameTx.Frames[3].Limits.State < frameStorageSetStateGas {
			t.Fatalf("frame 3 mismatch: data=%x stateGas=%d", frameTx.Frames[3].Data, frameTx.Frames[3].Limits.State)
		}

		// Verify-frame SETSELFDELEGATE negative tx must pass local payload/proof/mempool checks.
		vtx, vraw, err := buildVerifySetSelfDelegateFrameTx(
			ext,
			big.NewInt(7),
			sender,
			2,
			p256Key,
			p256Signer,
			delegateB,
			uint256.NewInt(20e9),
			uint256.NewInt(2e9),
		)
		if err != nil {
			t.Fatalf("buildVerifySetSelfDelegateFrameTx(ext=%v): %v", ext, err)
		}

		if len(vraw) == 0 {
			t.Fatalf("empty raw verify frame tx")
		}

		vFrameTx, ok := vtx.Inner().(*txtypes.FrameTx)
		if !ok || len(vFrameTx.Frames) != 3 || !bytes.Equal(vFrameTx.Frames[1].Data, common.LeftPadBytes(delegateB.Bytes(), 32)) {
			t.Fatalf("unexpected verify frame tx: %+v", vFrameTx)
		}
	}
}

func TestBuildPureVerifierFrameTx(t *testing.T) {
	t.Parallel()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	verifier := common.HexToAddress("0x3333333333333333333333333333333333333333")
	recipient := common.HexToAddress("0x4444444444444444444444444444444444444444")

	for _, ext := range []txtypes.FrameExtensions{0, txtypes.FrameExtKeyedNonces} {
		tx, raw, err := buildPureVerifierFrameTx(
			ext,
			big.NewInt(7),
			key,
			0,
			verifier,
			recipient,
			uint256.NewInt(20e9),
			uint256.NewInt(2e9),
		)
		if err != nil {
			t.Fatalf("buildPureVerifierFrameTx(ext=%v): %v", ext, err)
		}

		if len(raw) == 0 {
			t.Fatalf("empty raw pure verifier frame tx")
		}

		frameTx, ok := tx.Inner().(*txtypes.FrameTx)
		if !ok {
			t.Fatalf("expected *txtypes.FrameTx")
		}

		if len(frameTx.Frames) != 4 || frameTx.ProofCount() != 2 {
			t.Fatalf("expected 4 frames with 2 leading PROOF frames, got %d frames / %d proofs", len(frameTx.Frames), frameTx.ProofCount())
		}

		if *frameTx.Frames[0].Target != verifier {
			t.Fatalf("frame 0 target = %s, want %s", frameTx.Frames[0].Target, verifier)
		}

		if *frameTx.Frames[1].Target != txtypes.Secp256k1Verifier {
			t.Fatalf("frame 1 target = %s, want %s", frameTx.Frames[1].Target, txtypes.Secp256k1Verifier)
		}
	}
}

func TestParseEcrecoverProbeAndCodeInspection(t *testing.T) {
	t.Parallel()

	addr := common.HexToAddress("0xabcdef0123456789abcdef0123456789abcdef01")
	buf := make([]byte, 96)
	buf[31] = 1
	buf[63] = 32
	copy(buf[64+12:], addr.Bytes())

	res, ok := parseEcrecoverProbe(buf)
	if !ok {
		t.Fatal("parseEcrecoverProbe returned ok=false")
	}

	if res.success != 1 || res.returnSize != 32 || !bytes.Equal(res.recovered, common.LeftPadBytes(addr.Bytes(), 32)) {
		t.Fatalf("unexpected probe parse result: %+v", res)
	}

	if _, ok := parseEcrecoverProbe(make([]byte, 32)); ok {
		t.Fatal("expected ok=false for short probe buffer")
	}

	dirtyBuf := append([]byte(nil), buf...)
	dirtyBuf[0] = 0x01
	if _, ok := parseEcrecoverProbe(dirtyBuf); ok {
		t.Fatal("expected ok=false for dirty high byte in probe success word")
	}

	indicator := delegationIndicator(ecdsaDisabledPrefix, addr)
	wantHash := crypto.Keccak256Hash(indicator)

	inspBuf := make([]byte, 96)
	inspBuf[31] = 23
	copy(inspBuf[32:64], wantHash.Bytes())
	copy(inspBuf[64:87], indicator)

	insp, ok := parseCodeInspection(inspBuf)
	if !ok || insp.size != 23 || insp.hash != wantHash || !bytes.Equal(insp.code, indicator) {
		t.Fatalf("parseCodeInspection mismatch: %+v (ok=%v)", insp, ok)
	}

	if _, ok := parseCodeInspection(make([]byte, 64)); ok {
		t.Fatal("expected ok=false for short inspection buffer")
	}

	dirtyInsp := append([]byte(nil), inspBuf...)
	dirtyInsp[0] = 0x01
	if _, ok := parseCodeInspection(dirtyInsp); ok {
		t.Fatal("expected ok=false for dirty high byte in code inspection size word")
	}
}

func TestParseVouchEcrecover(t *testing.T) {
	t.Parallel()

	addr := common.HexToAddress("0xabcdef0123456789abcdef0123456789abcdef01")
	slot := common.HexToHash("0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")

	buf := make([]byte, 320)
	buf[31] = 1                         // beforeOk
	buf[63] = 0                         // beforeSize
	buf[95] = 1                         // vouchedOk
	buf[127] = 32                       // vouchedSize
	copy(buf[128+12:160], addr.Bytes()) // vouchedRecovered
	buf[191] = 1                        // otherOk
	buf[223] = 0                        // otherSize
	buf[255] = 1                        // clearedOk
	buf[287] = 0                        // clearedSize
	copy(buf[288:320], slot.Bytes())    // computedSlot

	res, ok := parseVouchEcrecover(buf)
	if !ok {
		t.Fatal("parseVouchEcrecover returned ok=false")
	}

	if res.beforeOk != 1 || res.beforeSize != 0 ||
		res.vouchedOk != 1 || res.vouchedSize != 32 ||
		!bytes.Equal(res.vouchedRecovered, common.LeftPadBytes(addr.Bytes(), 32)) ||
		res.otherOk != 1 || res.otherSize != 0 ||
		res.clearedOk != 1 || res.clearedSize != 0 ||
		res.slot != slot {
		t.Fatalf("unexpected parseVouchEcrecover result: %+v", res)
	}

	if _, ok := parseVouchEcrecover(make([]byte, 288)); ok {
		t.Fatal("expected ok=false for short vouch buffer")
	}

	dirty := append([]byte(nil), buf...)
	dirty[0] = 0x01
	if _, ok := parseVouchEcrecover(dirty); ok {
		t.Fatal("expected ok=false for dirty high byte in vouch output")
	}
}
