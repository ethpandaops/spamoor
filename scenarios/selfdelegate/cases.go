package selfdelegate

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txbuilder"
	"github.com/ethpandaops/spamoor/txtypes"
)

type caseFn func(ctx context.Context, run *caseRun) error

type caseSpec struct {
	name            string
	requiresFrame   bool
	requiresFunding bool
	optIn           bool
	fn              func(s *Scenario) caseFn
}

var caseTable = []caseSpec{
	{name: "lifecycle", requiresFrame: false, requiresFunding: true, fn: func(s *Scenario) caseFn { return s.caseLifecycle }},
	{name: "deferred-and-last-wins", requiresFrame: false, requiresFunding: false, fn: func(s *Scenario) caseFn { return s.caseDeferredAndLastWins }},
	{name: "self-retire-ecdsa", requiresFrame: false, requiresFunding: true, fn: func(s *Scenario) caseFn { return s.caseSelfRetireECDSA }},
	{name: "ecrecover-restriction", requiresFrame: false, requiresFunding: false, fn: func(s *Scenario) caseFn { return s.caseEcrecoverRestriction }},
	{name: "frame-rotate", requiresFrame: true, requiresFunding: true, fn: func(s *Scenario) caseFn { return s.caseFrameRotate }},
	{name: "pure-ecrecover-halt", requiresFrame: true, requiresFunding: true, fn: func(s *Scenario) caseFn { return s.casePureEcrecoverHalt }},
	{name: "ecrecover-vouch", requiresFrame: false, requiresFunding: false, optIn: true, fn: func(s *Scenario) caseFn { return s.caseEcrecoverVouch }},
}

type selectedCases struct {
	fns             []caseFn
	names           []string
	requiresFrame   bool
	requiresFunding bool
}

func allCaseNames() []string {
	names := make([]string, 0, len(caseTable))
	for _, c := range caseTable {
		names = append(names, c.name)
	}

	return names
}

func defaultCaseNames() []string {
	names := make([]string, 0, len(caseTable))
	for _, c := range caseTable {
		if !c.optIn {
			names = append(names, c.name)
		}
	}

	return names
}

func optInCaseNames() []string {
	names := make([]string, 0, len(caseTable))
	for _, c := range caseTable {
		if c.optIn {
			names = append(names, c.name)
		}
	}

	return names
}

func selectCases(s *Scenario, spec string) (selectedCases, error) {
	want := map[string]bool{}
	includeDefault := false

	for _, name := range strings.Split(spec, ",") {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}

		if trimmed == "all" {
			includeDefault = true

			continue
		}

		want[trimmed] = true
	}

	if !includeDefault && len(want) == 0 {
		includeDefault = true
	}

	var sel selectedCases

	for _, c := range caseTable {
		if !((includeDefault && !c.optIn) || want[c.name]) {
			continue
		}

		delete(want, c.name)
		sel.fns = append(sel.fns, c.fn(s))
		sel.names = append(sel.names, c.name)

		if c.requiresFrame {
			sel.requiresFrame = true
		}

		if c.requiresFunding {
			sel.requiresFunding = true
		}
	}

	for name := range want {
		return selectedCases{}, fmt.Errorf("unknown case %q (known: %s)", name, strings.Join(allCaseNames(), ", "))
	}

	if len(sel.fns) == 0 {
		return selectedCases{}, fmt.Errorf("no cases selected (known: %s)", strings.Join(allCaseNames(), ", "))
	}

	return sel, nil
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
	if r.client == nil {
		return scenario.ErrNoClients
	}

	if r.wallet == nil {
		return scenario.ErrNoWallet
	}

	return nil
}

func (r *caseRun) send(ctx context.Context, to *common.Address, value *uint256.Int, data []byte, auths []txtypes.SetCodeAuthorization) (*txtypes.Receipt, error) {
	return r.s.send(ctx, r.client, r.wallet, to, value, data, auths)
}

// sweepDelegated performs a best-effort ETH sweep from a delegated throwaway account back
// to the child wallet using a bounded cleanup context derived from WithoutCancel so
// shutdown or cancellation does not permanently strand ETH.
func (r *caseRun) sweepDelegated(ctx context.Context, account common.Address) {
	sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepTimeout)
	defer cancel()

	if _, err := r.send(sweepCtx, &account, nil, sweepCalldata(), nil); err != nil {
		r.logger.Debugf("sweep delegated account %s failed: %v", account, err)
	}
}

// nonProtocolRejectionSubstrings lists RPC error message fragments that indicate an
// operational, fee, balance, nonce, or RPC-layer failure rather than a protocol rule
// rejection. Matching errors fail closed (abortErr != nil) instead of counting as a pass.
var nonProtocolRejectionSubstrings = []string{
	"nonce too low",
	"insufficient funds",
	"underpriced",
	"already known",
	"txpool is full",
	"base fee",
	"header not found",
	"method not found",
}

func isJSONRPCProtocolErrorCode(code int) bool {
	switch code {
	case -32700, -32601, -32602, -32603:
		return true
	default:
		return false
	}
}

// isProtocolRejection classifies the error returned by an expected-rejected transaction
// submission. Context cancellation, transport/network errors, and unrelated RPC errors
// (such as nonce, fee, balance, or pool-capacity failures) abort the case (abortErr != nil)
// rather than counting as a false-positive protocol rejection.
func isProtocolRejection(ctx context.Context, err error) (rejected bool, abortErr error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	if err == nil {
		return false, nil
	}

	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) {
		return false, err
	}

	if rpcErr.ErrorCode() == -32601 || rpcErr.ErrorCode() == -32700 {
		return false, err
	}

	lower := strings.ToLower(err.Error())
	for _, sub := range nonProtocolRejectionSubstrings {
		if strings.Contains(lower, sub) {
			return false, err
		}
	}

	return true, nil
}

// isCallHaltRejection classifies the error returned by an eth_call expected to halt
// exceptionally. In addition to isProtocolRejection checks, it fails closed on JSON-RPC
// protocol/internal error codes (-32700, -32601, -32602, -32603) that do not represent
// an EVM execution halt.
func isCallHaltRejection(ctx context.Context, err error) (rejected bool, abortErr error) {
	rejected, abortErr = isProtocolRejection(ctx, err)
	if !rejected || abortErr != nil {
		return rejected, abortErr
	}

	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) && isJSONRPCProtocolErrorCode(rpcErr.ErrorCode()) {
		return false, err
	}

	return true, nil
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

// sendAndAwait submits a wallet-managed transaction and waits for its confirmation.
// It marks the nonce as skipped only when SendTransaction itself fails before any client
// accepts the transaction; once broadcast, cancellation or replacement leaves the nonce
// tracked so it is never reused while an earlier transaction may still land.
func (s *Scenario) sendAndAwait(ctx context.Context, client *spamoor.Client, wallet *spamoor.Wallet, tx *txtypes.Transaction) (*txtypes.Receipt, error) {
	type txResult struct {
		receipt *txtypes.Receipt
		err     error
	}

	resultCh := make(chan txResult, 1)

	err := s.walletPool.GetTxPool().SendTransaction(ctx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: s.options.Rebroadcast > 0,
		OnComplete: func(_ *txtypes.Transaction, receipt *txtypes.Receipt, err error) {
			resultCh <- txResult{receipt: receipt, err: err}
		},
	})
	if err != nil {
		wallet.MarkSkippedNonce(tx.Nonce())

		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}

		if res.receipt == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			return nil, spamoor.ErrTransactionReplaced
		}

		return res.receipt, nil
	}
}

func (s *Scenario) send(ctx context.Context, client *spamoor.Client, wallet *spamoor.Wallet, to *common.Address, value *uint256.Int, data []byte, auths []txtypes.SetCodeAuthorization) (*txtypes.Receipt, error) {
	if value == nil {
		value = new(uint256.Int)
	}

	if err := wallet.ResetNoncesIfNeeded(ctx, client); err != nil {
		return nil, fmt.Errorf("resetting nonces: %w", err)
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
		var cpsb uint64
		if txpool := s.walletPool.GetTxPool(); txpool != nil {
			cpsb = txpool.GetCostPerStateByte()
		}

		gas = max(gas, setCodeGasFloor(uint64(len(auths)), len(data) > 0, cpsb))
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

	receipt, err := s.sendAndAwait(ctx, client, wallet, tx)
	if err != nil {
		return nil, err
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

// wordEq reports whether out is a full 32-byte big-endian word equal to expected.
func wordEq(out []byte, expected uint64) bool {
	return len(out) == 32 && common.BytesToHash(out) == slotKey(expected)
}

// wordUint64 decodes a 32-byte big-endian word whose upper 24 bytes are zero.
func wordUint64(out []byte) (uint64, bool) {
	if len(out) != 32 {
		return 0, false
	}

	for _, b := range out[:24] {
		if b != 0 {
			return 0, false
		}
	}

	return binary.BigEndian.Uint64(out[24:32]), true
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

	success, ok1 := wordUint64(out[:32])
	returnSize, ok2 := wordUint64(out[32:64])
	if !ok1 || !ok2 {
		return ecrecoverProbeResult{}, false
	}

	return ecrecoverProbeResult{
		success:    success,
		returnSize: returnSize,
		recovered:  out[64:96],
	}, true
}

func (s *Scenario) probeEcrecover(ctx context.Context, client *spamoor.Client, gasLimit uint64, input []byte, warm bool) (ecrecoverProbeResult, error) {
	out, err := s.call(ctx, client, s.ecrecoverProbe, ecrecoverProbeCalldata(gasLimit, input, warm))
	if err != nil {
		return ecrecoverProbeResult{}, err
	}

	res, ok := parseEcrecoverProbe(out)
	if !ok {
		return ecrecoverProbeResult{}, fmt.Errorf("unexpected ecrecover probe output length %d (%x)", len(out), out)
	}

	return res, nil
}

type codeInspection struct {
	size uint64
	hash common.Hash
	code []byte
}

func parseCodeInspection(out []byte) (codeInspection, bool) {
	if len(out) != 96 {
		return codeInspection{}, false
	}

	size, ok := wordUint64(out[:32])
	if !ok {
		return codeInspection{}, false
	}

	return codeInspection{
		size: size,
		hash: common.BytesToHash(out[32:64]),
		code: out[64:87],
	}, true
}

type vouchEcrecoverResult struct {
	beforeOk         uint64
	beforeSize       uint64
	vouchedOk        uint64
	vouchedSize      uint64
	vouchedRecovered []byte
	otherOk          uint64
	otherSize        uint64
	clearedOk        uint64
	clearedSize      uint64
	slot             common.Hash
}

func parseVouchEcrecover(out []byte) (vouchEcrecoverResult, bool) {
	if len(out) != 320 {
		return vouchEcrecoverResult{}, false
	}

	beforeOk, ok1 := wordUint64(out[0:32])
	beforeSize, ok2 := wordUint64(out[32:64])
	vouchedOk, ok3 := wordUint64(out[64:96])
	vouchedSize, ok4 := wordUint64(out[96:128])
	otherOk, ok5 := wordUint64(out[160:192])
	otherSize, ok6 := wordUint64(out[192:224])
	clearedOk, ok7 := wordUint64(out[224:256])
	clearedSize, ok8 := wordUint64(out[256:288])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return vouchEcrecoverResult{}, false
	}

	return vouchEcrecoverResult{
		beforeOk:         beforeOk,
		beforeSize:       beforeSize,
		vouchedOk:        vouchedOk,
		vouchedSize:      vouchedSize,
		vouchedRecovered: out[128:160],
		otherOk:          otherOk,
		otherSize:        otherSize,
		clearedOk:        clearedOk,
		clearedSize:      clearedSize,
		slot:             common.BytesToHash(out[288:320]),
	}, true
}

// expectCodeInspection verifies EXTCODESIZE, EXTCODEHASH, and EXTCODECOPY against the
// expected 23-byte delegation indicator via op_inspect_code.
func (s *Scenario) expectCodeInspection(ctx context.Context, run *caseRun, account common.Address, wantCode []byte, label string) error {
	out, err := s.call(ctx, run.client, account, inspectCodeCalldata())
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	insp, ok := parseCodeInspection(out)
	wantHash := crypto.Keccak256Hash(wantCode)

	run.expect(label+": EXTCODESIZE/EXTCODEHASH/EXTCODECOPY match indicator",
		err == nil && ok && insp.size == uint64(len(wantCode)) && insp.hash == wantHash && bytes.Equal(insp.code, wantCode),
		"size=%d hash=%s code=%x err=%v (want size=%d hash=%s code=%x)",
		insp.size, insp.hash, insp.code, err, len(wantCode), wantHash, wantCode)

	return nil
}

// expectEcrecoverGasBoundaries asserts the exact EIP-8151 + EIP-8038 cold (6099 OOG / 6100 OK)
// and warm (3199 OOG / 3200 OK) gas boundaries for validInput. When wantAddr is non-nil,
// successful calls must return the padded 32-byte address; when nil (0xef0101 disabled),
// successful calls must return empty output (returnSize == 0).
func (s *Scenario) expectEcrecoverGasBoundaries(ctx context.Context, run *caseRun, validInput []byte, wantAddr []byte, label string) error {
	check := func(gas uint64, warm bool, expectSuccess bool, desc string) error {
		res, err := s.probeEcrecover(ctx, run.client, gas, validInput, warm)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		if !expectSuccess {
			run.expect(fmt.Sprintf("%s: %s", label, desc), err == nil && res.success == 0, "res %+v err %v", res, err)

			return nil
		}

		if wantAddr != nil {
			run.expect(fmt.Sprintf("%s: %s", label, desc),
				err == nil && res.success == 1 && res.returnSize == 32 && bytes.Equal(res.recovered, wantAddr),
				"res %+v err %v", res, err)

			return nil
		}

		run.expect(fmt.Sprintf("%s: %s", label, desc),
			err == nil && res.success == 1 && res.returnSize == 0,
			"res %+v err %v", res, err)

		return nil
	}

	if err := check(EcrecoverColdGas-1, false, false, "cold ecRecover(6099 gas) halts OOG"); err != nil {
		return err
	}

	if err := check(EcrecoverColdGas, false, true, "cold ecRecover(6100 gas) succeeds"); err != nil {
		return err
	}

	if err := check(EcrecoverWarmGas-1, true, false, "warm ecRecover(3199 gas) halts OOG"); err != nil {
		return err
	}

	if err := check(EcrecoverWarmGas, true, true, "warm ecRecover(3200 gas) succeeds"); err != nil {
		return err
	}

	return nil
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
	rejected, abortErr := isCallHaltRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("SETSELFDELEGATE halts on non-delegated contract", rejected, "got %x err %v", out, err)

	// 2. Positive control for storage-free op_set_return (0x09), then static-context halt check.
	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnCalldata(s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE storage-free helper pushes 1 on delegated account", err == nil && wordEq(out, 1), "got %x err %v", out, err)

	out, err = s.call(ctx, run.client, s.probeEOA, staticSelfDelegateCalldata(s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE halts in static context", err == nil && wordEq(out, 0), "got %x err %v", out, err)

	// 3. DELEGATECALL into a helper running SETSELFDELEGATE uses the outer executing account:
	//    succeeds on a delegated EOA (probeEOA) and halts on a regular contract (delegateA).
	out, err = s.call(ctx, run.client, s.probeEOA, delegatecallSetCalldata(s.delegateB, s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("DELEGATECALL SETSELFDELEGATE succeeds on delegated account",
		err == nil && len(out) == 64 && wordEq(out[:32], 1) && wordEq(out[32:64], 1),
		"got %x err %v", out, err)

	out, err = s.call(ctx, run.client, s.delegateA, delegatecallSetCalldata(s.delegateB, s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("DELEGATECALL SETSELFDELEGATE halts on non-delegated contract",
		err == nil && len(out) == 64 && wordEq(out[:32], 0),
		"got %x err %v", out, err)

	// 4. Zero address and 160-bit address masking (dirty high 96 bits).
	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnCalldata(common.Address{}))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE(0) pushes 0", err == nil && wordEq(out, 0), "got %x err %v", out, err)

	var dirtyDelegate common.Hash
	for i := range 12 {
		dirtyDelegate[i] = 0xff
	}

	copy(dirtyDelegate[12:], s.delegateB.Bytes())

	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnWordCalldata(dirtyDelegate))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE masks dirty high 96 bits for non-zero target", err == nil && wordEq(out, 1), "got %x err %v", out, err)

	var dirtyZero common.Hash
	for i := range 12 {
		dirtyZero[i] = 0xff
	}

	out, err = s.call(ctx, run.client, s.probeEOA, setSelfDelegateReturnWordCalldata(dirtyZero))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE masks dirty high 96 bits to address(0) and pushes 0", err == nil && wordEq(out, 0), "got %x err %v", out, err)

	// 5. Account under construction must halt exceptionally.
	initCode, err := constructionSetSelfDelegateInitCode(s.opcode, s.delegateB)
	if err != nil {
		return err
	}

	out, err = run.client.GetEthClient().CallContract(ctx, ethereum.CallMsg{Data: initCode}, nil)
	rejected, abortErr = isCallHaltRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("SETSELFDELEGATE halts in account under construction", rejected, "got %x err %v", out, err)

	// 6. Static gas cost check (SETSELFDELEGATE_GAS = 9500 regular gas).
	expectedGas := SetSelfDelegateGas + gasProbeOverhead
	out, err = s.call(ctx, run.client, s.probeEOA, gasProbeCalldata(s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	gotGas, gasOK := wordUint64(out)
	run.expect("SETSELFDELEGATE charges 9500 regular gas", err == nil && wordEq(out, expectedGas),
		"got %d (ok=%v raw=%x) err %v, want %d", gotGas, gasOK, out, err, expectedGas)

	// 7. Deferred write: during the same call, EXTCODECOPY, EXTCODESIZE, EXTCODEHASH, and
	//    re-entrant call still observe the old 0xef0100 || delegateA code.
	expectedOld := delegationIndicator(ecdsaEnabledPrefix, s.delegateA)
	expectedOldHash := crypto.Keccak256Hash(expectedOld)

	out, err = s.call(ctx, run.client, s.probeEOA, setDeferredCheckCalldata(s.delegateB))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("SETSELFDELEGATE deferred write keeps old code/size/hash visible mid-call",
		err == nil && len(out) == 160 &&
			wordEq(out[:32], 1) &&
			bytes.Equal(out[32:55], expectedOld) &&
			wordEq(out[64:96], uint64(delegateTagA)) &&
			wordEq(out[96:128], uint64(len(expectedOld))) &&
			common.BytesToHash(out[128:160]) == expectedOldHash,
		"got %x err %v", out, err)

	// 8. EIP-8151 + EIP-8038 ecRecover warm/cold gas boundaries and invalid-sig base gas.
	probeKey, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	probeAddr := crypto.PubkeyToAddress(probeKey.PublicKey)

	validInput, err := ecrecoverInput(probeKey)
	if err != nil {
		return err
	}

	if err := s.expectEcrecoverGasBoundaries(ctx, run, validInput, common.LeftPadBytes(probeAddr.Bytes(), 32), "precondition empty EOA"); err != nil {
		return err
	}

	res, err := s.probeEcrecover(ctx, run.client, EcrecoverBaseGas, invalidEcrecoverInput(), false)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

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
//     deferred EXTCODECOPY, EXTCODESIZE, EXTCODEHASH, and re-entrant call (still running delegateA) on-chain.
//  6. After 0xef0101: ecRecover returns empty, ECDSA tx is refused, and an EIP-7702
//     authorization signed by the disabled key is skipped without changing its nonce.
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
	enabledAHash := crypto.Keccak256Hash(enabledA)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("EIP-7702 bootstrap writes 0xef0100 || delegateA", err == nil && bytes.Equal(code, enabledA), "code %x err %v", code, err)

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("0xef0100 delegation executes delegateA", err == nil && wordEq(out, uint64(delegateTagA)), "got %x err %v", out, err)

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

	slot4, err4 := run.client.GetStorageAt(ctx, account, slotKey(slotDeferredCodeSize))
	slot5, err5 := run.client.GetStorageAt(ctx, account, slotKey(slotDeferredCodeHash))
	run.expect("EXTCODESIZE and EXTCODEHASH during tx still observed 0xef0100 || delegateA",
		err4 == nil && err5 == nil && slot4 == slotKey(uint64(len(enabledA))) && slot5 == enabledAHash,
		"slot4 %s (err %v) slot5 %s (err %v, want %s)", slot4, err4, slot5, err5, enabledAHash)

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("deferred write commits 0xef0101 || delegateB", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	if err := s.expectCodeInspection(ctx, run, account, disabledB, "post-transition 0xef0101 || delegateB"); err != nil {
		return err
	}

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("0xef0101 delegation executes delegateB", err == nil && wordEq(out, uint64(delegateTagB)), "got %x err %v", out, err)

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
	rejected, abortErr := isProtocolRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("ECDSA tx from 0xef0101 account is refused", rejected, "node accepted ECDSA tx from disabled account")

	if err != nil {
		run.logger.Debugf("ECDSA tx from disabled account refused: %v", err)
	}

	// EIP-7702 re-authorization signed by disabled ECDSA key must be skipped without changing nonce.
	reAuth, err := s.signAuth(key, s.delegateA, nonce)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, nil, nil, []txtypes.SetCodeAuthorization{reAuth}); err != nil {
		return err
	}

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("disabled ECDSA key cannot authorize EIP-7702 redelegation", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	nonceAfter, err := run.client.GetNonceAt(ctx, account, nil)
	run.expect("skipped EIP-7702 re-authorization leaves disabled account nonce unchanged",
		err == nil && nonceAfter == nonce, "nonce before %d after %d err %v", nonce, nonceAfter, err)

	// Rotate delegate from code after ECDSA is disabled (delegateB -> delegateA).
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), nil); err != nil {
		return err
	}

	disabledA := delegationIndicator(ecdsaDisabledPrefix, s.delegateA)

	code, err = run.client.GetCodeAt(ctx, account)
	run.expect("code-controlled rotation writes 0xef0101 || delegateA", err == nil && bytes.Equal(code, disabledA), "code %x err %v", code, err)

	out, err = s.call(ctx, run.client, account, pingCalldata())
	run.expect("rotated 0xef0101 delegation executes delegateA", err == nil && wordEq(out, uint64(delegateTagA)), "got %x err %v", out, err)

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

	if err := s.expectCodeInspection(ctx, run, account, disabledA, "last-write-wins 0xef0101 || delegateA"); err != nil {
		return err
	}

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

	if err := s.expectCodeInspection(ctx, run, account, disabledB, "zero-trailing 0xef0101 || delegateB"); err != nil {
		return err
	}

	out, err := s.call(ctx, run.client, account, pingCalldata())
	run.expect("delegateB executes after zero-trailing rotation", err == nil && wordEq(out, uint64(delegateTagB)), "got %x err %v", out, err)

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
	rejected, abortErr := isProtocolRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("subsequent ECDSA tx after self-retirement is refused", rejected, "node accepted post-retirement ECDSA tx")

	if err != nil {
		run.logger.Debugf("post-retirement ECDSA tx refused: %v", err)
	}

	return nil
}

// caseEcrecoverRestriction focuses on EIP-8151 + EIP-8038 ecRecover code checks and exact
// cold/warm gas boundaries across empty, 0xef0100-delegated, and 0xef0101-disabled states.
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

	// Empty account: cold 6099 OOG / 6100 OK, warm 3199 OOG / 3200 OK.
	if err := s.expectEcrecoverGasBoundaries(ctx, run, validInput, paddedAccount, "empty EOA"); err != nil {
		return err
	}

	// Delegate via EIP-7702 to delegateA (0xef0100).
	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	if _, err := run.send(ctx, &account, nil, nil, []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}

	if err := s.expectEcrecoverGasBoundaries(ctx, run, validInput, paddedAccount, "0xef0100 EOA"); err != nil {
		return err
	}

	// Transition to 0xef0101 || delegateA via SETSELFDELEGATE.
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), nil); err != nil {
		return err
	}

	if err := s.expectEcrecoverGasBoundaries(ctx, run, validInput, nil, "0xef0101 account"); err != nil {
		return err
	}

	return nil
}

// caseFrameRotate verifies EIP-7851 with EIP-8141 frame transactions:
//   - An EOA delegates to delegateA, stores a P-256 signer key, and disables ECDSA.
//   - A P-256 authenticated frame transaction executes SETSELFDELEGATE(delegateB) in
//     frame 2, and frame 3 asserts and records delegateB's tag (2) in slot 6, confirming
//     per-frame deferred delegation commit under EIP-7851 even if a client omits per-frame
//     receipt extras.
//   - A subsequent P-256 frame transaction attempting SETSELFDELEGATE inside its read-only
//     VERIFY frame is rejected.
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

	tx, raw, err := buildRotateFrameTx(s.extensions, s.walletPool.GetChainId(), account, nonce, p256Key, p256Signer, s.delegateB, delegateTagB, feeCap, tipCap)
	if err != nil {
		return err
	}

	receipt, err := s.sendRawAndAwait(ctx, run.client, tx, raw)
	if err != nil {
		return fmt.Errorf("sending P-256 rotate frame tx: %w", err)
	}

	if err := s.awaitBlock(ctx, run.client, receipt.BlockNumber.Uint64()); err != nil {
		return err
	}

	run.expect("P-256 frame tx lands after ECDSA retirement", receipt.Status == txtypes.ReceiptStatusSuccessful, "receipt %s", receiptStatus(receipt))

	verifiedTag, err := run.client.GetStorageAt(ctx, account, slotKey(slotVerifiedTag))
	run.expect("frame 3 recorded delegateB tag on-chain immediately after frame 2 SETSELFDELEGATE",
		err == nil && verifiedTag == slotKey(uint64(delegateTagB)),
		"slot6 %s err %v", verifiedTag, err)

	if extra := receipt.FrameExtra(); extra != nil {
		allOK := len(extra.Frames) == 4
		for _, fr := range extra.Frames {
			if fr.Status != txtypes.FrameStatusSuccess {
				allOK = false
			}
		}

		run.expect("frame tx receipt reports all 4 frames succeeded",
			allOK,
			"got %d frame receipts: %+v", len(extra.Frames), extra.Frames)
	}

	disabledB := delegationIndicator(ecdsaDisabledPrefix, s.delegateB)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("frame tx rotated account to 0xef0101 || delegateB", err == nil && bytes.Equal(code, disabledB), "code %x err %v", code, err)

	// Negative check: SETSELFDELEGATE inside an EIP-8141 VERIFY frame (static context) must
	// halt and cause the transaction to be rejected.
	_, verifyRaw, err := buildVerifySetSelfDelegateFrameTx(s.extensions, s.walletPool.GetChainId(), account, nonce+1, p256Key, p256Signer, s.delegateA, feeCap, tipCap)
	if err != nil {
		return err
	}

	err = run.client.SendRawTransaction(ctx, verifyRaw)
	rejected, abortErr := isProtocolRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("SETSELFDELEGATE inside EIP-8141 VERIFY frame is rejected", rejected, "node accepted VERIFY frame executing SETSELFDELEGATE")

	if err != nil {
		run.logger.Debugf("VERIFY frame SETSELFDELEGATE rejected: %v", err)
	}

	return nil
}

// casePureEcrecoverHalt exercises EIP-8151 (Specification / Pure-Context Restriction)
// with EIP-8141 PROOF frames: in a PROOF frame's pure context, STATICCALL to IDENTITY
// (0x04) succeeds while STATICCALL to ecRecover (0x01) halts exceptionally even with
// empty input, causing the transaction to be rejected.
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
	ctrlTx, ctrlRaw, err := buildPureVerifierFrameTx(s.extensions, s.walletPool.GetChainId(), key, nonce, s.pureIdentityVerifier, run.wallet.GetAddress(), feeCap, tipCap)
	if err != nil {
		return err
	}

	receipt, err := s.sendRawAndAwait(ctx, run.client, ctrlTx, ctrlRaw)
	if err != nil {
		return fmt.Errorf("sending pure identity control frame tx: %w", err)
	}

	if err := s.awaitBlock(ctx, run.client, receipt.BlockNumber.Uint64()); err != nil {
		return err
	}

	run.expect("pure-context PROOF frame STATICCALL to IDENTITY (0x04) succeeds",
		receipt.Status == txtypes.ReceiptStatusSuccessful, "receipt %s", receiptStatus(receipt))

	// Target: pure-context STATICCALL to ecRecover (0x01) must halt and be rejected.
	_, haltRaw, err := buildPureVerifierFrameTx(s.extensions, s.walletPool.GetChainId(), key, nonce+1, s.pureEcrecoverVerifier, run.wallet.GetAddress(), feeCap, tipCap)
	if err != nil {
		return err
	}

	err = run.client.SendRawTransaction(ctx, haltRaw)
	rejected, abortErr := isProtocolRejection(ctx, err)
	if abortErr != nil {
		return abortErr
	}

	run.expect("pure-context PROOF frame STATICCALL to ecRecover (0x01) is rejected",
		rejected, "node accepted pure-context STATICCALL to ecRecover")

	if err != nil {
		run.logger.Debugf("pure-context ecRecover frame tx rejected: %v", err)
	}

	return nil
}

// caseEcrecoverVouch exercises EIP-8151 transient storage vouching for a 0xef0101 account:
//   - Bootstraps a fresh EOA to 0xef0101 || delegateA (ECDSA-disabled).
//   - In a single call (op_vouch_ecrecover), verifies:
//     1. ecRecover(input1) before vouching returns empty.
//     2. Contract computes slot = keccak256(VOUCH_PREFIX || hash || v || r || s) and runs TSTORE(slot, 1).
//     3. ecRecover(input1) while vouched returns the 0xef0101 account address.
//     4. ecRecover(input2) (different hash signed by the same key, unvouched) returns empty.
//     5. After clearing with TSTORE(slot, 0), ecRecover(input1) returns empty again.
//   - Sends an on-chain transaction (op_vouch_leave) that sets TSTORE(slot, 1), records
//     the successful vouched ecRecover(input1) output in storage slots 1..3, and leaves
//     the transient vouch set at transaction end.
//   - In a subsequent eth_call (fresh transaction, empty transient storage), verifies
//     ecRecover(input1) returns empty, confirming transient expiry.
func (s *Scenario) caseEcrecoverVouch(ctx context.Context, run *caseRun) error {
	if err := run.ready(); err != nil {
		return err
	}

	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	account := crypto.PubkeyToAddress(key.PublicKey)
	paddedAccount := common.LeftPadBytes(account.Bytes(), 32)

	input1, err := ecrecoverInput(key)
	if err != nil {
		return err
	}

	input2, err := ecrecoverInput(key)
	if err != nil {
		return err
	}

	for bytes.Equal(input1[:32], input2[:32]) {
		input2, err = ecrecoverInput(key)
		if err != nil {
			return err
		}
	}

	wantSlot, err := vouchSlotFromInput(input1)
	if err != nil {
		return err
	}

	auth, err := s.signAuth(key, s.delegateA, 0)
	if err != nil {
		return err
	}

	// Bootstrap EIP-7702 to delegateA and transition immediately to 0xef0101 || delegateA.
	if _, err := run.send(ctx, &account, nil, setSelfDelegateCalldata(s.delegateA), []txtypes.SetCodeAuthorization{auth}); err != nil {
		return err
	}

	disabledA := delegationIndicator(ecdsaDisabledPrefix, s.delegateA)

	code, err := run.client.GetCodeAt(ctx, account)
	run.expect("bootstrap writes 0xef0101 || delegateA", err == nil && bytes.Equal(code, disabledA), "code %x err %v", code, err)

	// In-tx lifecycle: before vouch, while vouched, unvouched second signature, after TSTORE(slot, 0) clear.
	out, err := s.call(ctx, run.client, account, vouchEcrecoverCalldata(input1, input2))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	res, ok := parseVouchEcrecover(out)
	run.expect("vouch lifecycle call returns expected slot",
		err == nil && ok && res.slot == wantSlot,
		"len=%d ok=%v slot=%s want=%s err=%v", len(out), ok, res.slot, wantSlot, err)

	if err == nil && ok {
		run.expect("ecRecover before vouch returns empty for 0xef0101 account",
			res.beforeOk == 1 && res.beforeSize == 0,
			"ok=%d size=%d", res.beforeOk, res.beforeSize)

		run.expect("ecRecover while vouched returns 0xef0101 account address",
			res.vouchedOk == 1 && res.vouchedSize == 32 && bytes.Equal(res.vouchedRecovered, paddedAccount),
			"ok=%d size=%d recovered=%x want=%x", res.vouchedOk, res.vouchedSize, res.vouchedRecovered, paddedAccount)

		run.expect("ecRecover for unvouched signature of same key returns empty",
			res.otherOk == 1 && res.otherSize == 0,
			"ok=%d size=%d", res.otherOk, res.otherSize)

		run.expect("ecRecover after TSTORE(slot, 0) clear returns empty",
			res.clearedOk == 1 && res.clearedSize == 0,
			"ok=%d size=%d", res.clearedOk, res.clearedSize)
	}

	// On-chain tx leaving the vouch set until transaction end.
	if _, err := run.send(ctx, &account, nil, vouchLeaveCalldata(input1), nil); err != nil {
		return err
	}

	slot1, err1 := run.client.GetStorageAt(ctx, account, slotKey(slotResult1))
	slot2, err2 := run.client.GetStorageAt(ctx, account, slotKey(slotResult2))
	slot3, err3 := run.client.GetStorageAt(ctx, account, slotKey(slotReentrantTag))
	run.expect("on-chain tx ecRecover succeeds while vouched",
		err1 == nil && err2 == nil && err3 == nil &&
			slot1 == slotKey(1) && slot2 == slotKey(32) &&
			bytes.Equal(slot3.Bytes(), paddedAccount),
		"slot1 %s (err %v) slot2 %s (err %v) slot3 %s (err %v, want %x)",
		slot1, err1, slot2, err2, slot3, err3, paddedAccount)

	// Subsequent eth_call (fresh transaction, empty transient storage) must not see the expired vouch.
	out, err = s.call(ctx, run.client, ecrecoverAddress, input1)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	run.expect("transient vouch expires in subsequent call",
		err == nil && len(out) == 0,
		"got %x err %v", out, err)

	return nil
}

func receiptStatus(receipt *txtypes.Receipt) string {
	if receipt == nil {
		return "none"
	}

	return fmt.Sprintf("status %d in block %v", receipt.Status, receipt.BlockNumber)
}
