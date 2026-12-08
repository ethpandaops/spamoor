package selfdelegate

import (
	"bytes"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/txtypes"
)

func TestScenarioFlagsAndInit(t *testing.T) {
	t.Parallel()

	newTestScenario := func() *Scenario {
		s, ok := newScenario(logrus.New()).(*Scenario)
		if !ok {
			t.Fatal("newScenario did not return *Scenario")
		}

		return s
	}

	t.Run("defaults and flags", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		fs := pflag.NewFlagSet("selfdelegate", pflag.ContinueOnError)

		if err := s.Flags(fs); err != nil {
			t.Fatalf("Flags: %v", err)
		}

		if err := fs.Parse([]string{"--opcode", "0xa8", "--cases", "lifecycle,ecrecover-restriction", "--count", "4", "--timeout", "15m"}); err != nil {
			t.Fatalf("Parse flags: %v", err)
		}

		if err := s.Init(&scenario.Options{}); err != nil {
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

		if len(s.caseNames) != 2 || s.caseNames[0] != "lifecycle" || s.caseNames[1] != "ecrecover-restriction" {
			t.Fatalf("unexpected selected cases: %v", s.caseNames)
		}
	})

	t.Run("all cases require frame support", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		if err := s.Init(&scenario.Options{}); err != nil {
			t.Fatalf("Init with defaults: %v", err)
		}

		if s.opcode != DefaultSetSelfDelegateOpcode {
			t.Fatalf("default opcode = 0x%02x, want 0x%02x", s.opcode, DefaultSetSelfDelegateOpcode)
		}

		if !s.requiresFrame {
			t.Fatalf("expected requiresFrame=true when all cases are selected")
		}

		if len(s.cases) != len(caseTable) {
			t.Fatalf("got %d cases, want %d", len(s.cases), len(caseTable))
		}
	})

	t.Run("yaml config validation", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		cfg := "total_count: 5\nthroughput: 1\nopcode: '0xaa'\ncases: frame-rotate,pure-ecrecover-halt\ntimeout: 30s\n"

		if err := s.Init(&scenario.Options{Config: cfg}); err != nil {
			t.Fatalf("Init with YAML config: %v", err)
		}

		if s.opcode != 0xaa || !s.requiresFrame || len(s.cases) != 2 || s.timeout != 30*time.Second {
			t.Fatalf("unexpected state after YAML init: opcode=0x%02x requiresFrame=%v cases=%v timeout=%v", s.opcode, s.requiresFrame, s.caseNames, s.timeout)
		}
	})

	t.Run("rejects invalid opcode, unknown case, invalid timeout, and zero limits", func(t *testing.T) {
		t.Parallel()

		s := newTestScenario()
		s.options.Opcode = "0x1ff"

		if err := s.Init(&scenario.Options{}); err == nil {
			t.Fatal("expected error for out-of-range opcode")
		}

		s = newTestScenario()
		s.options.Cases = "nonexistent-case"

		if err := s.Init(&scenario.Options{}); err == nil {
			t.Fatal("expected error for unknown case")
		}

		s = newTestScenario()
		s.options.Timeout = "not-a-duration"

		if err := s.Init(&scenario.Options{}); err == nil {
			t.Fatal("expected error for invalid timeout")
		}

		s = newTestScenario()
		s.options.TotalCount = 0
		s.options.Throughput = 0

		if err := s.Init(&scenario.Options{}); err == nil {
			t.Fatal("expected error when both count and throughput are zero")
		}
	})
}

func TestSelectCasesAndWord(t *testing.T) {
	t.Parallel()

	s := &Scenario{}

	cases := []struct {
		spec      string
		wantCount int
		wantFrame bool
		wantErr   bool
	}{
		{"", len(caseTable), true, false},
		{"all", len(caseTable), true, false},
		{"lifecycle", 1, false, false},
		{" lifecycle , lifecycle , self-retire-ecdsa ", 2, false, false},
		{"frame-rotate", 1, true, false},
		{", ,", len(caseTable), true, false},
		{"lifecycle,unknown", 0, false, true},
	}

	for _, tc := range cases {
		fns, names, reqFrame, err := selectCases(s, tc.spec)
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

		if len(fns) != tc.wantCount || len(names) != tc.wantCount || reqFrame != tc.wantFrame {
			t.Errorf("selectCases(%q) = (len=%d, frame=%v), want (len=%d, frame=%v)", tc.spec, len(fns), reqFrame, tc.wantCount, tc.wantFrame)
		}
	}

	if got := word(nil); got != ^uint64(0) {
		t.Fatalf("word(nil) = %d, want max uint64", got)
	}

	if got := word(make([]byte, 31)); got != ^uint64(0) {
		t.Fatalf("word(31 bytes) = %d, want max uint64", got)
	}

	if got := word(slotKey(9507).Bytes()); got != 9507 {
		t.Fatalf("word(9507) = %d, want 9507", got)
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

func TestBuildRotateFrameTx(t *testing.T) {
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

		if !bytes.Equal(frameTx.Frames[2].Data, setSelfDelegateCalldata(delegateB)) {
			t.Fatalf("frame 2 data mismatch: %x", frameTx.Frames[2].Data)
		}

		if !bytes.Equal(frameTx.Frames[3].Data, requireTagCalldata(delegateTagB)) {
			t.Fatalf("frame 3 data mismatch: %x", frameTx.Frames[3].Data)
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

func TestParseEcrecoverProbe(t *testing.T) {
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
}
