package selfdelegate

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txbuilder"
	"github.com/ethpandaops/spamoor/txtypes"
)

type caseFn func(ctx context.Context, run *caseRun) error

type caseSpec struct {
	name          string
	requiresFrame bool
	fn            func(s *Scenario) caseFn
}

var caseTable = []caseSpec{
	{name: "lifecycle", requiresFrame: false, fn: func(s *Scenario) caseFn { return s.caseLifecycle }},
	{name: "deferred-and-last-wins", requiresFrame: false, fn: func(s *Scenario) caseFn { return s.caseDeferredAndLastWins }},
	{name: "self-retire-ecdsa", requiresFrame: false, fn: func(s *Scenario) caseFn { return s.caseSelfRetireECDSA }},
	{name: "ecrecover-restriction", requiresFrame: false, fn: func(s *Scenario) caseFn { return s.caseEcrecoverRestriction }},
	{name: "frame-rotate", requiresFrame: true, fn: func(s *Scenario) caseFn { return s.caseFrameRotate }},
	{name: "pure-ecrecover-halt", requiresFrame: true, fn: func(s *Scenario) caseFn { return s.casePureEcrecoverHalt }},
}

func allCaseNames() []string {
	names := make([]string, 0, len(caseTable))
	for _, c := range caseTable {
		names = append(names, c.name)
	}

	return names
}

func selectCases(s *Scenario, spec string) ([]caseFn, []string, bool, error) {
	want := map[string]bool{}
	if spec != "" && spec != "all" {
		for _, name := range strings.Split(spec, ",") {
			trimmed := strings.TrimSpace(name)
			if trimmed != "" {
				want[trimmed] = true
			}
		}
	}

	var (
		fns           []caseFn
		names         []string
		requiresFrame bool
	)

	filter := len(want) > 0

	for _, c := range caseTable {
		if filter && !want[c.name] {
			continue
		}

		delete(want, c.name)
		fns = append(fns, c.fn(s))
		names = append(names, c.name)

		if c.requiresFrame {
			requiresFrame = true
		}
	}

	for name := range want {
		return nil, nil, false, fmt.Errorf("unknown case %q (known: %s)", name, strings.Join(allCaseNames(), ", "))
	}

	if len(fns) == 0 {
		return nil, nil, false, fmt.Errorf("no cases selected (known: %s)", strings.Join(allCaseNames(), ", "))
	}

	return fns, names, requiresFrame, nil
}

type caseRun struct {
	s      *Scenario
	logger *logrus.Entry
	client *spamoor.Client
	wallet *spamoor.Wallet
	passed int
	failed int
}

func (s *Scenario) newCaseRun(name string, idx uint64) *caseRun {
	client := s.client()
	wallet := s.walletPool.GetWallet(spamoor.SelectWalletByIndex, int(idx))

	logger := s.logger.WithField("case", name)
	if client != nil {
		logger = logger.WithField("rpc", client.GetName())
	}

	if wallet != nil {
		logger = logger.WithField("wallet", s.walletPool.GetWalletName(wallet.GetAddress()))
	}

	return &caseRun{s: s, logger: logger, client: client, wallet: wallet}
}

func (r *caseRun) expect(check string, ok bool, format string, args ...any) {
	if ok {
		r.passed++
		r.s.checksPassed.Add(1)

		return
	}

	r.failed++
	r.s.checksFailed.Add(1)
	r.logger.Warnf("check failed: %s: %s", check, fmt.Sprintf(format, args...))
}

func (r *caseRun) ready() error {
	if r.client == nil || r.wallet == nil {
		return scenario.ErrNoClients
	}

	return nil
}

func (r *caseRun) send(ctx context.Context, to *common.Address, value *uint256.Int, data []byte, auths []txtypes.SetCodeAuthorization) (*txtypes.Receipt, error) {
	return r.s.send(ctx, r.client, r.wallet, to, value, data, auths)
}

func (r *caseRun) sweepDelegated(ctx context.Context, account common.Address) {
	if _, err := r.send(ctx, &account, nil, sweepCalldata(), nil); err != nil {
		r.logger.Debugf("sweep delegated account %s failed: %v", account, err)
	}
}

func (s *Scenario) signAuth(key *ecdsa.PrivateKey, delegate common.Address, nonce uint64) (txtypes.SetCodeAuthorization, error) {
	return txtypes.SignAuthorization(txtypes.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(s.walletPool.GetChainId()),
		Address: delegate,
		Nonce:   nonce,
	}, key)
}

func (s *Scenario) fundAmount() *uint256.Int {
	return new(uint256.Int).Mul(uint256.NewInt(s.options.FundAmount), uint256.NewInt(1e9))
}

func (s *Scenario) send(ctx context.Context, client *spamoor.Client, wallet *spamoor.Wallet, to *common.Address, value *uint256.Int, data []byte, auths []txtypes.SetCodeAuthorization) (*txtypes.Receipt, error) {
	if value == nil {
		value = new(uint256.Int)
	}

	est, err := client.EstimateGas(ctx, ethereum.CallMsg{
		From:              wallet.GetAddress(),
		To:                to,
		Value:             value.ToBig(),
		Data:              data,
		AuthorizationList: auths,
	})
	if err != nil {
		return nil, fmt.Errorf("estimating gas: %w", err)
	}

	gas := est*3/2 + 20_000
	if len(auths) > 0 {
		// Apply a floor for EIP-7702 transactions so delegated execution and EIP-8037
		// state gas are covered even on RPC clients that ignore authorizationList during
		// eth_estimateGas.
		minGas := uint64(setCodeEmptyMinGas)
		if len(data) > 0 {
			minGas = setCodeCallMinGas
		}

		gas = max(gas, minGas)
	}

	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return nil, fmt.Errorf("getting fees: %w", err)
	}

	metadata := &txbuilder.TxMetadata{
		GasFeeCap: feeCap,
		GasTipCap: tipCap,
		Gas:       gas,
		To:        to,
		Value:     value,
		Data:      data,
		AuthList:  auths,
	}

	var tx *txtypes.Transaction

	if len(auths) > 0 {
		txData, err := txbuilder.SetCodeTx(metadata)
		if err != nil {
			return nil, err
		}

		tx, err = wallet.BuildSetCodeTx(txData)
		if err != nil {
			return nil, err
		}
	} else {
		txData, err := txbuilder.DynFeeTx(metadata)
		if err != nil {
			return nil, err
		}

		tx, err = wallet.BuildDynamicFeeTx(txData)
		if err != nil {
			return nil, err
		}
	}

	receipt, err := s.walletPool.GetTxPool().SendAndAwaitTransaction(ctx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: true,
	})
	if err != nil {
		return nil, err
	}

	if receipt == nil {
		return nil, fmt.Errorf("transaction %s was not confirmed", tx.Hash())
	}

	if receipt.Status != txtypes.ReceiptStatusSuccessful {
		return receipt, fmt.Errorf("transaction %s failed in block %v", tx.Hash(), receipt.BlockNumber)
	}

	return receipt, s.awaitBlock(ctx, client, receipt.BlockNumber.Uint64())
}

func (s *Scenario) awaitBlock(ctx context.Context, client *spamoor.Client, number uint64) error {
	for {
		head, err := client.GetBlockNumber(ctx)
		if err == nil && head >= number {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *Scenario) call(ctx context.Context, client *spamoor.Client, to common.Address, data []byte) ([]byte, error) {
	return client.GetEthClient().CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
}

func word(out []byte) uint64 {
	if len(out) != 32 {
		return ^uint64(0)
	}

	return new(big.Int).SetBytes(out).Uint64()
}

type ecrecoverProbeResult struct {
	success    uint64
	returnSize uint64
	recovered  []byte
}

func parseEcrecoverProbe(out []byte) (ecrecoverProbeResult, bool) {
	if len(out) != 96 {
		return ecrecoverProbeResult{}, false
	}

	return ecrecoverProbeResult{
		success:    word(out[:32]),
		returnSize: word(out[32:64]),
		recovered:  out[64:96],
	}, true
}

func (s *Scenario) probeEcrecover(ctx context.Context, client *spamoor.Client, gasLimit uint64, input []byte) (ecrecoverProbeResult, error) {
	out, err := s.call(ctx, client, s.ecrecoverProbe, ecrecoverProbeCalldata(gasLimit, input))
	if err != nil {
		return ecrecoverProbeResult{}, err
	}

	res, ok := parseEcrecoverProbe(out)
	if !ok {
		return ecrecoverProbeResult{}, fmt.Errorf("unexpected ecrecover probe output length %d (%x)", len(out), out)
	}

	return res, nil
}

// checkPreconditions validates one-time EIP-7851 and EIP-8151 invariants against the
// deployed fixtures before starting the case loop.
func (s *Scenario) checkPreconditions(ctx context.Context) error {
	run := s.newCaseRun("preconditions", 0)
	if run.client == nil {
		return scenario.ErrNoClients
	}

	if err := s.awaitBlock(ctx, run.client, s.fixtureBlock); err != nil {
		return err
	}

	// 1. Calling SETSELFDELEGATE on a regular deployed contract must halt exceptionally.
	out, err := s.call(ctx, run.client, s.delegateA, setSelfDelegateReturnCalldata(s.delegateB))
	run.expect("SETSELFDELEGATE halts on non-delegated contract", err != nil, "got %x err %v", out, err)

	// 2. Positive control for storage-free op_set_return (0x09), then static-context halt check.
	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnCalldata(s.delegateB))
	run.expect("SETSELFDELEGATE storage-free helper pushes 1 on delegated account", err == nil && word(out) == 1, "got %x err %v", out, err)

	out, err = s.call(ctx, run.client, s.probeEOA, staticSelfDelegateCalldata(s.delegateB))
	run.expect("SETSELFDELEGATE halts in static context", err == nil && word(out) == 0, "got %x err %v", out, err)

	// 3. Zero address and 160-bit address masking (dirty high 96 bits).
	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnCalldata(common.Address{}))
	run.expect("SETSELFDELEGATE(0) pushes 0", err == nil && word(out) == 0, "got %x err %v", out, err)

	var dirtyDelegate common.Hash
	for i := range 12 {
		dirtyDelegate[i] = 0xff
	}

	copy(dirtyDelegate[12:], s.delegateB.Bytes())

	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnWordCalldata(dirtyDelegate))
	run.expect("SETSELFDELEGATE masks dirty high 96 bits for non-zero target", err == nil && word(out) == 1, "got %x err %v", out, err)

	var dirtyZero common.Hash
	for i := range 12 {
		dirtyZero[i] = 0xff
	}

	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnWordCalldata(dirtyZero))
	run.expect("SETSELFDELEGATE masks dirty high 96 bits to address(0) and pushes 0", err == nil && word(out) == 0, "got %x err %v", out, err)

	// 4. Account under construction must halt exceptionally.
	initCode, err := constructionSetSelfDelegateInitCode(s.opcode, s.delegateB)
	if err != nil {
		return err
	}

	out, err = run.client.GetEthClient().CallContract(ctx, ethereum.CallMsg{Data: initCode}, nil)
	run.expect("SETSELFDELEGATE halts in account under construction", err != nil, "got %x err %v", out, err)

	// 5. Static gas cost check (SETSELFDELEGATE_GAS = 9500 regular gas).
	expectedGas := SetSelfDelegateGas + gasProbeOverhead
	out, err = s.call(ctx, run.client, s.probeEOA, gasProbeCalldata(s.delegateB))
	run.expect("SETSELFDELEGATE charges 9500 regular gas", err == nil && word(out) == expectedGas,
		"got %d (raw %x) err %v, want %d", word(out), out, err, expectedGas)

	// 6. Deferred write: during the same call, EXTCODECOPY and re-entrant call still see old code.
	expectedOld := delegationIndicator(ecdsaEnabledPrefix, s.delegateA)
	out, err = s.call(ctx, run.client, s.probeEOA, setDeferredCheckCalldata(s.delegateB))
	run.expect("SETSELFDELEGATE deferred write keeps old code visible mid-call",
		err == nil && len(out) == 96 && word(out[:32]) == 1 && bytes.Equal(out[32:55], expectedOld) && word(out[64:96]) == uint64(delegateTagA),
		"got %x err %v", out, err)

	// 7. EIP-8151 ecRecover gas checks: fixed 3000 gas runs OOG on valid sig, succeeds on invalid sig.
	probeKey, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	probeAddr := crypto.PubkeyToAddress(probeKey.PublicKey)

	validInput, err := ecrecoverInput(probeKey)
	if err != nil {
		return err
	}

	res, err := s.probeEcrecover(ctx, run.client, 3_000, validInput)
	run.expect("EIP-8151 ecRecover with 3000 gas halts OOG on valid signature",
		err == nil && res.success == 0, "res %+v err %v", res, err)

	res, err = s.probeEcrecover(ctx, run.client, 10_000, validInput)
	run.expect("EIP-8151 ecRecover with 10000 gas returns empty-code EOA",
		err == nil && res.success == 1 && res.returnSize == 32 && bytes.Equal(res.recovered, common.LeftPadBytes(probeAddr.Bytes(), 32)),
		"res %+v err %v", res, err)

	res, err = s.probeEcrecover(ctx, run.client, 3_000, invalidEcrecoverInput())
	run.expect("EIP-8151 ecRecover with 3000 gas succeeds with empty output on invalid signature",
		err == nil && res.success == 1 && res.returnSize == 0, "res %+v err %v", res, err)

	s.logger.Infof("EIP-7851/8151 precondition checks: %d passed, %d failed", run.passed, run.failed)

	return nil
}

// caseLifecycle runs the full EIP-7851 + EIP-8151 lifecycle for a fresh EOA:
//  1. Empty EOA passes ecRecover.
//  2. Bootstrap via EIP-7702 to delegateA (0xef0100 || delegateA); ecRecover still passes.
//  3. SETSELFDELEGATE(address(0)) leaves 0xef0100 || delegateA unchanged.
//  4. Reverting sub-frame runs SETSELFDELEGATE(delegateB) (reverts with 1) and leaves 0xef0100 || delegateA unchanged.
//  5. SETSELFDELEGATE(delegateB) transitions to 0xef0101 || delegateB while verifying
//     deferred EXTCODECOPY and re-entrant call (still running delegateA) on-chain.
//  6. After 0xef0101: ecRecover returns empty, ECDSA tx is refused, and an EIP-7702
//     authorization signed by the disabled key is skipped.
//  7. Code-controlled rotation via SETSELFDELEGATE(delegateA) updates code to
//     0xef0101 || delegateA while ECDSA stays permanently disabled.
func (s *Scenario) caseLifecycle(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)

	recoverInput, err := ecrecoverInput(key)
	if err != nil {
		return err
	}

	paddedAccount := common.LeftPadBytes(account.Bytes(), 32)

	out, err := s.call(ctx, run.client, ecrecoverAddress, recoverInput)
	run.expect("ecRecover returns empty-code EOA", err == nil && bytes.Equal(out, paddedAccount), "got %x err %v", out, err)

	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, s.fundAmount(), nil, []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}
	defer run.sweepDelegated(ctx, account)

	enabledA := delegationIndicator(ecdsaEnabledPrefix, s.delegateA)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("EIP-7702 bootstrap writes 0xef0100 || delegateA", err == nil && bytes.Equal(code, enabledA), "code %x err %v", code, err)

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("0xef0100 delegation executes delegateA", err == nil && word(out) == uint64(delegateTagA), "got %x err %v", out, err)

	out, err = s.call(ctx, run.client, ecrecoverAddress, recoverInput)
	run.expect("ecRecover permits 0xef0100 delegated account", err == nil && bytes.Equal(out, paddedAccount), "got %x err %v", out, err)

	// Zero-address call must push 0 and leave 0xef0100 || delegateA unchanged.
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(common.Address{}), nil); err != nil {
		return err
	}

	slot1, err := run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	run.expect("SETSELFDELEGATE(0) stores 0", err == nil && slot1 == (common.Hash{}), "slot1 %s err %v", slot1, err)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("SETSELFDELEGATE(0) keeps 0xef0100 || delegateA", err == nil && bytes.Equal(code, enabledA), "code %x err %v", code, err)

	// Reverting sub-frame must execute SETSELFDELEGATE (revert data == 1) and discard its pending write.
	if _, err := run.send(ctx, &account, nil, subframeRevertCalldata(s.delegateB), nil); err != nil {
		return err
	}

	slot1, err1 := run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	slot2, err2 := run.client.GetStorageAt(ctx, account, slotKey(slotResult2))
	run.expect("reverted sub-frame ran SETSELFDELEGATE and reverted cleanly",
		err1 == nil && err2 == nil && slot1 == (common.Hash{}) && slot2 == slotKey(1),
		"slot1 %s (err %v) slot2 %s (err %v)", slot1, err1, slot2, err2)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("reverted sub-frame discards pending SETSELFDELEGATE", err == nil && bytes.Equal(code, enabledA), "code %x err %v", code, err)

	// Disable ECDSA while rotating delegateA -> delegateB so the mid-tx re-entrant ping
	// (which must still execute delegateA) is non-vacuous.
	if _, err := run.send(ctx, &account, nil, setDeferredCheckCalldata(s.delegateB), nil); err != nil {
		return err
	}

	slot1, err = run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	run.expect("SETSELFDELEGATE transition returns 1", err == nil && slot1 == slotKey(1), "slot1 %s err %v", slot1, err)

	slot2, err = run.client.GetStorageAt(ctx, account, slotKey(slotResult2))
	run.expect("EXTCODECOPY during tx still observed 0xef0100 || delegateA", err == nil && bytes.Equal(slot2[:23], enabledA), "slot2 %x err %v", slot2, err)

	slot3, err := run.client.GetStorageAt(ctx, account, slotKey(slotReentrantTag))
	run.expect("re-entrant call during tx still executed delegateA", err == nil && slot3 == slotKey(uint64(delegateTagA)), "slot3 %s err %v", slot3, err)

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("deferred write commits 0xef0101 || delegateB", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("0xef0101 delegation executes delegateB", err == nil && word(out) == uint64(delegateTagB), "got %x err %v", out, err)

	out, err = s.call(ctx, run.client, ecrecoverAddress, recoverInput)
	run.expect("EIP-8151 ecRecover returns empty for 0xef0101 account", err == nil && len(out) == 0, "got %x err %v", out, err)

	nonce, err := run.client.GetNonceAt(ctx, account, nil)
	if err != nil {
		return err
	}

	_, rawECDSA, err := s.prepareECDSATx(run.client, key, nonce, run.wallet.GetAddress(), common.Big1, nil, ecdsaRefusedTxGas)
	if err != nil {
		return err
	}

	err = run.client.SendRawTransaction(ctx, rawECDSA)
	run.expect("ECDSA tx from 0xef0101 account is refused", err != nil, "node accepted ECDSA tx from disabled account")

	if err != nil {
		run.logger.Debugf("ECDSA tx from disabled account refused: %v", err)
	}

	// EIP-7702 re-authorization signed by disabled ECDSA key must be skipped.
	reAuth, err := s.signAuth(key, s.delegateA, nonce)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, nil, nil, []txtypes.SetCodeAuthorization{reAuth}); err != nil {
		return err
	}

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("disabled ECDSA key cannot authorize EIP-7702 redelegation", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	// Rotate delegate from code after ECDSA is disabled (delegateB -> delegateA).
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), nil); err != nil {
		return err
	}

	disabledA := delegationIndicator(ecdsaDisabledPrefix, s.delegateA)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("code-controlled rotation writes 0xef0101 || delegateA", err == nil && bytes.Equal(code, disabledA), "code %x err %v", code, err)

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("rotated 0xef0101 delegation executes delegateA", err == nil && word(out) == uint64(delegateTagA), "got %x err %v", out, err)

	out, err = s.call(ctx, run.client, ecrecoverAddress, recoverInput)
	run.expect("EIP-8151 ecRecover still returns empty after rotation", err == nil && len(out) == 0, "got %x err %v", out, err)

	return nil
}

// caseDeferredAndLastWins exercises same-transaction EIP-7702 bootstrap + SETSELFDELEGATE,
// last-pending-write-wins replacement, and a zero-address call after a pending write.
func (s *Scenario) caseDeferredAndLastWins(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)

	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	// Single tx: bootstrap to delegateA via EIP-7702, then call SETSELFDELEGATE(delegateB)
	// followed by SETSELFDELEGATE(delegateA). Last pending write (delegateA) must win.
	if _, err := run.send(ctx, &account, nil, setTwiceCalldata(s.delegateB, s.delegateA), []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}

	slot1, err1 := run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	slot2, err2 := run.client.GetStorageAt(ctx, account, slotKey(slotResult2))
	run.expect("both SETSELFDELEGATE calls in same tx push 1",
		err1 == nil && err2 == nil && slot1 == slotKey(1) && slot2 == slotKey(1),
		"slot1 %s (err %v) slot2 %s (err %v)", slot1, err1, slot2, err2)

	disabledA := delegationIndicator(ecdsaDisabledPrefix, s.delegateA)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("same-tx 7702 bootstrap + last-write-wins commits 0xef0101 || delegateA",
		err == nil && bytes.Equal(code, disabledA), "code %x err %v", code, err)

	// Next tx: SETSELFDELEGATE(delegateB) followed by SETSELFDELEGATE(address(0)).
	// Zero address must push 0 without clearing the earlier pending delegateB.
	if _, err := run.send(ctx, &account, nil, setTwiceCalldata(s.delegateB, common.Address{}), nil); err != nil {
		return err
	}

	slot1, err1 = run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	slot2, err2 = run.client.GetStorageAt(ctx, account, slotKey(slotResult2))
	run.expect("SETSELFDELEGATE(B) pushes 1 then SETSELFDELEGATE(0) pushes 0",
		err1 == nil && err2 == nil && slot1 == slotKey(1) && slot2 == (common.Hash{}),
		"slot1 %s (err %v) slot2 %s (err %v)", slot1, err1, slot2, err2)

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("SETSELFDELEGATE(0) preserves earlier pending delegateB",
		err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	out, err := s.call(ctx, run.client, account, pingCalldata())
	run.expect("delegateB executes after zero-trailing rotation", err == nil && word(out) == uint64(delegateTagB), "got %x err %v", out, err)

	return nil
}

// caseSelfRetireECDSA verifies that a 0xef0100-delegated EOA can send its own final
// ECDSA-authenticated transaction to itself to execute SETSELFDELEGATE, after which
// further ECDSA transactions from that key are refused.
func (s *Scenario) caseSelfRetireECDSA(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)

	recoverInput, err := ecrecoverInput(key)
	if err != nil {
		return err
	}

	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, s.fundAmount(), nil, []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}
	defer run.sweepDelegated(ctx, account)

	nonce, err := run.client.GetNonceAt(ctx, account, nil)
	if err != nil {
		return err
	}

	// Final ECDSA-authenticated tx signed by the EOA itself calls SETSELFDELEGATE(delegateB).
	if _, err := s.sendECDSAAndAwait(ctx, run.client, key, nonce, account, nil, setSelfDelegateCalldata(s.delegateB)); err != nil {
		return fmt.Errorf("final self-retiring ECDSA tx: %w", err)
	}

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("self-signed ECDSA tx retires key to 0xef0101 || delegateB", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	out, err := s.call(ctx, run.client, ecrecoverAddress, recoverInput)
	run.expect("ecRecover rejects self-retired 0xef0101 account", err == nil && len(out) == 0, "got %x err %v", out, err)

	_, rawECDSA, err := s.prepareECDSATx(run.client, key, nonce+1, run.wallet.GetAddress(), common.Big1, nil, ecdsaRefusedTxGas)
	if err != nil {
		return err
	}

	err = run.client.SendRawTransaction(ctx, rawECDSA)
	run.expect("subsequent ECDSA tx after self-retirement is refused", err != nil, "node accepted post-retirement ECDSA tx")

	if err != nil {
		run.logger.Debugf("post-retirement ECDSA tx refused: %v", err)
	}

	return nil
}

// caseEcrecoverRestriction focuses on EIP-8151 ecRecover code checks and gas pricing
// across empty, 0xef0100-delegated, and 0xef0101-disabled account states.
func (s *Scenario) caseEcrecoverRestriction(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)
	paddedAccount := common.LeftPadBytes(account.Bytes(), 32)

	validInput, err := ecrecoverInput(key)
	if err != nil {
		return err
	}

	// Empty account: 3000 gas -> OOG; 10000 gas -> recovered address.
	res, err := s.probeEcrecover(ctx, run.client, 3_000, validInput)
	run.expect("empty EOA: ecRecover(3000 gas) halts OOG", err == nil && res.success == 0, "res %+v err %v", res, err)

	res, err = s.probeEcrecover(ctx, run.client, 10_000, validInput)
	run.expect("empty EOA: ecRecover(10000 gas) returns address",
		err == nil && res.success == 1 && res.returnSize == 32 && bytes.Equal(res.recovered, paddedAccount),
		"res %+v err %v", res, err)

	// Delegate via EIP-7702 to delegateA (0xef0100).
	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, nil, nil, []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}

	res, err = s.probeEcrecover(ctx, run.client, 3_000, validInput)
	run.expect("0xef0100 EOA: ecRecover(3000 gas) halts OOG", err == nil && res.success == 0, "res %+v err %v", res, err)

	res, err = s.probeEcrecover(ctx, run.client, 10_000, validInput)
	run.expect("0xef0100 EOA: ecRecover(10000 gas) returns address",
		err == nil && res.success == 1 && res.returnSize == 32 && bytes.Equal(res.recovered, paddedAccount),
		"res %+v err %v", res, err)

	// Transition to 0xef0101 || delegateA via SETSELFDELEGATE.
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), nil); err != nil {
		return err
	}

	res, err = s.probeEcrecover(ctx, run.client, 3_000, validInput)
	run.expect("0xef0101 account: ecRecover(3000 gas) still halts OOG before code rejection",
		err == nil && res.success == 0, "res %+v err %v", res, err)

	res, err = s.probeEcrecover(ctx, run.client, 10_000, validInput)
	run.expect("0xef0101 account: ecRecover(10000 gas) succeeds with empty output",
		err == nil && res.success == 1 && res.returnSize == 0, "res %+v err %v", res, err)

	return nil
}

// caseFrameRotate verifies EIP-7851 with EIP-8141 frame transactions:
//   - An EOA delegates to delegateA, stores a P-256 signer key, and disables ECDSA.
//   - A P-256 authenticated frame transaction executes SETSELFDELEGATE(delegateB) in
//     frame 2, and frame 3 asserts delegateB's tag (2), confirming per-frame deferred
//     delegation commit under EIP-7851.
func (s *Scenario) caseFrameRotate(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	ecdsaKey, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(ecdsaKey.PublicKey)

	p256Key, p256Signer, err := generateP256Key()
	if err != nil {
		return err
	}

	auth, err := s.signAuth(ecdsaKey, s.delegateA, 0)
	if err != nil {
		return err
	}

	// Bootstrap EIP-7702 to delegateA, fund the account, and store the P-256 signer in slot 0.
	if _, err := run.send(ctx, &account, s.fundAmount(), setP256KeyCalldata(p256Signer), []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}
	defer run.sweepDelegated(ctx, account)

	storedKey, err := run.client.GetStorageAt(ctx, account, slotKey(slotP256Key))
	run.expect("P-256 signer stored in slot 0", err == nil && storedKey == p256Signer, "slot0 %s err %v", storedKey, err)

	// Disable ECDSA while staying on delegateA (0xef0101 || delegateA).
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), nil); err != nil {
		return err
	}

	nonce, err := run.client.GetNonceAt(ctx, account, nil)
	if err != nil {
		return err
	}

	feeCap, tipCap, err := s.fees(run.client)
	if err != nil {
		return err
	}

	tx, raw, err := buildRotateFrameTx(s.support.Extensions, s.walletPool.GetChainId(), account, nonce, p256Key, s.delegateB, delegateTagB, feeCap, tipCap)
	if err != nil {
		return err
	}

	if err := run.client.SendRawTransaction(ctx, raw); err != nil {
		return fmt.Errorf("sending P-256 rotate frame tx: %w", err)
	}

	receipt, err := s.awaitReceipt(ctx, run.client, tx.Hash())
	if err != nil {
		return err
	}

	if err := s.awaitBlock(ctx, run.client, receipt.BlockNumber.Uint64()); err != nil {
		return err
	}

	run.expect("P-256 frame tx lands after ECDSA retirement", receipt.Status == txtypes.ReceiptStatusSuccessful, "receipt %s", receiptStatus(receipt))

	extra := receipt.FrameExtra()
	run.expect("frame tx receipt includes per-frame statuses", extra != nil && len(extra.Frames) == 4, "extra %+v", extra)

	if extra != nil && len(extra.Frames) == 4 {
		allOK := true
		for _, fr := range extra.Frames {
			if fr.Status != txtypes.FrameStatusSuccess {
				allOK = false
			}
		}

		run.expect("frame 3 runs newly committed delegateB immediately after frame 2 SETSELFDELEGATE",
			allOK && extra.Frames[3].Status == txtypes.FrameStatusSuccess,
			"frame statuses: %+v", extra.Frames)
	}

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("frame tx rotated account to 0xef0101 || delegateB", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	return nil
}

// casePureEcrecoverHalt exercises EELS #4140 (fbc5b8c9): in an EIP-8141 PROOF frame's
// pure context, STATICCALL to IDENTITY (0x04) succeeds while STATICCALL to ecRecover
// (0x01) halts exceptionally even with empty input, causing the transaction to be rejected.
func (s *Scenario) casePureEcrecoverHalt(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)

	if _, err := run.send(ctx, &account, s.fundAmount(), nil, nil); err != nil {
		return err
	}
	defer s.sweepEOABalance(ctx, run.client, key, run.wallet.GetAddress())

	nonce, err := run.client.GetNonceAt(ctx, account, nil)
	if err != nil {
		return err
	}

	feeCap, tipCap, err := s.fees(run.client)
	if err != nil {
		return err
	}

	// Control: pure-context STATICCALL to IDENTITY (0x04) must succeed.
	ctrlTx, ctrlRaw, err := buildPureVerifierFrameTx(s.support.Extensions, s.walletPool.GetChainId(), key, nonce, s.pureIdentityVerifier, run.wallet.GetAddress(), feeCap, tipCap)
	if err != nil {
		return err
	}

	if err := run.client.SendRawTransaction(ctx, ctrlRaw); err != nil {
		return fmt.Errorf("sending pure identity control frame tx: %w", err)
	}

	receipt, err := s.awaitReceipt(ctx, run.client, ctrlTx.Hash())
	if err != nil {
		return err
	}

	if err := s.awaitBlock(ctx, run.client, receipt.BlockNumber.Uint64()); err != nil {
		return err
	}

	run.expect("pure-context PROOF frame STATICCALL to IDENTITY (0x04) succeeds",
		receipt.Status == txtypes.ReceiptStatusSuccessful, "receipt %s", receiptStatus(receipt))

	// Target: pure-context STATICCALL to ecRecover (0x01) must halt and be rejected.
	_, haltRaw, err := buildPureVerifierFrameTx(s.support.Extensions, s.walletPool.GetChainId(), key, nonce+1, s.pureEcrecoverVerifier, run.wallet.GetAddress(), feeCap, tipCap)
	if err != nil {
		return err
	}

	err = run.client.SendRawTransaction(ctx, haltRaw)
	run.expect("pure-context PROOF frame STATICCALL to ecRecover (0x01) is rejected",
		err != nil, "node accepted pure-context STATICCALL to ecRecover")

	if err != nil {
		run.logger.Debugf("pure-context ecRecover frame tx rejected: %v", err)
	}

	return nil
}

func receiptStatus(receipt *txtypes.Receipt) string {
	if receipt == nil {
		return "none"
	}

	return fmt.Sprintf("status %d in block %v", receipt.Status, receipt.BlockNumber)
}
