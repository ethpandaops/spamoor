package frametxfuzz

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

// environment is everything the generator needs from the chain. It is assembled once,
// before any transaction is generated, so generation stays a function of the recipe.
type environment struct {
	logger      logrus.FieldLogger
	walletPool  *spamoor.WalletPool
	clientGroup string

	// extensions is the active protocol extension set (probed or pinned via --envelope).
	extensions txtypes.FrameExtensions

	// chainExtensions is what the chain's predeploys actually advertise, kept even when
	// --envelope pins a smaller extension set so negative cases do not misclassify valid
	// chain behavior as a client bug.
	chainExtensions txtypes.FrameExtensions

	// recentRoots reports whether the chain runs EIP-8272, whose verifier is a frame
	// rather than an envelope field.
	recentRoots bool

	// probe is the deployed probe contract, or nil when probe axes are disabled.
	probe *ProbeDeployment

	// pending are funded addresses whose account code is not deployed yet, waiting for
	// a transaction whose validation prefix creates them at tx.sender.
	pending *pendingBuffer

	// The wallet pool is split in two: wallets with no code, and wallets delegated to
	// the probe contract, whose validation frames run that code instead of the
	// protocol's default code.
	plainCount    int
	contractCount int

	// accounts are the generated account contracts this run has deployed, which play
	// the sender and paymaster roles.
	accounts *accountBuffer

	// nonces tracks the EIP-8250 keyed nonce sequences this run has consumed.
	nonces *nonceLedger

	// roots tracks the EIP-8272 roots this run has committed.
	roots *rootRing

	// burner sends the transactions that are not meant to land.
	burner *spamoor.Wallet

	// factory is the CREATE2 factory a deploy frame calls, with a salt followed by init
	// code. The address is computable before sending, so a later frame can name it.
	factory common.Address

	// contracts are the generated contracts earlier transactions deployed, so a frame
	// can call code that some other transaction's frame created.
	contractsMutex sync.Mutex
	contracts      []common.Address

	// allowAssert records what the startup probe found, so a recipe asking for
	// ASSERT frames on a chain that refuses them is downgraded rather than sent.
	allowAssert bool
}

// plainWallet returns a wallet with no code, for recipes validated by default code.
func (e *environment) plainWallet(index int) *spamoor.Wallet {
	if e.plainCount == 0 {
		return nil
	}

	return e.walletPool.GetWallet(spamoor.SelectWalletByIndex, index%e.plainCount)
}

// contractWallet returns a wallet carrying the probe delegation.
func (e *environment) contractWallet(index int) *spamoor.Wallet {
	if e.contractCount == 0 {
		return nil
	}

	return e.walletPool.GetWallet(spamoor.SelectWalletByIndex, e.plainCount+index%e.contractCount)
}

// senderFor picks the wallet a recipe calls for. A recipe carrying a deliberate
// violation goes to the burner, since it never lands and would stall a real wallet.
func (e *environment) senderFor(recipe *Recipe, index int) *spamoor.Wallet {
	if recipe.Invalid != "" && e.burner != nil {
		return e.burner
	}

	if recipe.Sender == SenderContract && e.contractCount > 0 {
		return e.contractWallet(index)
	}

	return e.plainWallet(index)
}

// rememberContracts records generated contracts a landed transaction deployed, keeping
// the most recent ones.
func (e *environment) rememberContracts(addresses []common.Address) {
	const keep = 256

	if len(addresses) == 0 {
		return
	}

	e.contractsMutex.Lock()
	defer e.contractsMutex.Unlock()

	e.contracts = append(e.contracts, addresses...)
	if len(e.contracts) > keep {
		e.contracts = e.contracts[len(e.contracts)-keep:]
	}
}

// pickContract returns a previously deployed generated contract, if there is one.
func (e *environment) pickContract(index int) (common.Address, bool) {
	e.contractsMutex.Lock()
	defer e.contractsMutex.Unlock()

	if len(e.contracts) == 0 {
		return common.Address{}, false
	}

	return e.contracts[index%len(e.contracts)], true
}

// paymasterFor picks the account that sponsors a transaction, spread across every wallet
// carrying the probe delegation.
//
// The public mempool caps how many pending transactions one non-canonical paymaster may
// sponsor, so a single paymaster refuses almost everything behind the first few. The
// sender is skipped: a transaction sponsoring itself is the self-relayed shape.
func (e *environment) paymasterFor(index int, sender common.Address, fuzzed bool) (common.Address, bool) {
	if fuzzed {
		if entry, ok := e.accounts.take(index); ok && entry.Address != sender {
			return entry.Address, true
		}
	}

	if e.probe == nil {
		return common.Address{}, false
	}

	for offset := 0; offset < e.contractCount; offset++ {
		wallet := e.contractWallet(index + offset)
		if wallet != nil && wallet.GetAddress() != sender {
			return wallet.GetAddress(), false
		}
	}

	return e.probe.Paymaster, false
}

// targetWallet returns a funded wallet to address, which is never the sender.
func (e *environment) targetWallet(index int) common.Address {
	wallet := e.plainWallet(index + 1)
	if wallet == nil {
		return common.Address{}
	}

	return wallet.GetAddress()
}

// setupEnvironment probes the chain and deploys what the enabled axes need.
func (s *Scenario) setupEnvironment(ctx context.Context) (*environment, error) {
	txpool := s.walletPool.GetTxPool()
	if txpool == nil {
		return nil, fmt.Errorf("the scenario has no transaction pool")
	}

	if !txpool.IsAmsterdam() {
		return nil, fmt.Errorf("frame transactions need the Amsterdam (EIP-8037) gas model, but --pre-amsterdam-fee-model is set")
	}

	support, err := txpool.AwaitFrameSupport(ctx, s.logger)
	if err != nil {
		return nil, err
	}

	env := &environment{
		logger:          s.logger,
		walletPool:      s.walletPool,
		clientGroup:     s.options.ClientGroup,
		extensions:      support.Extensions,
		chainExtensions: support.Extensions,
		recentRoots:     support.RecentRoots,
	}

	if s.pinnedExtensions != nil {
		env.extensions = *s.pinnedExtensions
		s.logger.Infof("using pinned frame transaction extensions: %s", env.extensions)
	} else {
		s.logger.Infof("detected frame transaction extensions: %s", env.extensions)
	}

	total := int(s.walletPool.GetWalletCount())
	env.plainCount = total
	env.burner = s.walletPool.GetWellKnownWallet(BurnerWalletName)
	env.accounts = newAccountBuffer()
	env.pending = newPendingBuffer()

	client := s.walletPool.GetClient(spamoor.WithClientGroup(s.options.ClientGroup))
	if client == nil {
		return nil, scenario.ErrNoClients
	}

	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return nil, err
	}

	if s.axes.enabled(axisProbe) {
		if err := s.setupProbe(ctx, env, total, feeCap, tipCap); err != nil {
			return nil, err
		}
	}

	// Both generated contracts and deploy-led prefixes address the CREATE2 factory: one
	// deploys through it from a body frame, the other from the validation prefix.
	if s.axes.enabled(axisCode) || s.axes.enabled(axisDeploy) {
		env.factory, err = s.walletPool.GetDeploymentFactory().GetFactoryAddress(ctx)
		if err != nil {
			s.logger.Warnf("generated contract and deploy-prefix axes disabled: %v", err)
		}
	}

	if env.extensions.Has(txtypes.FrameExtKeyedNonces) && s.axes.enabled(axisNonces) {
		env.nonces = newNonceLedger()
	}

	if env.recentRoots && s.axes.enabled(axisRoots) {
		env.roots, err = newRootRing(ctx, s.logger, client)
		if err != nil {
			s.logger.Warnf("recent root axis disabled: %v", err)

			env.roots = nil
		}
	}

	return env, nil
}

// setupProbe deploys the probe contract and splits the wallet pool.
func (s *Scenario) setupProbe(ctx context.Context, env *environment, total int, feeCap, tipCap *big.Int) error {
	deployment, err := SetupProbe(ctx, s.logger, s.walletPool, s.options.ClientGroup, feeCap, tipCap)
	if err != nil {
		return err
	}

	env.probe = deployment

	// The paymaster approves payment from its own code, so it needs the delegation too.
	paymaster := s.walletPool.GetWellKnownWallet(ProbeDeployerWalletName)
	if err := DelegateProbe(ctx, s.logger, s.walletPool, s.options.ClientGroup, deployment.Address,
		[]*spamoor.Wallet{paymaster}, feeCap, tipCap); err != nil {
		return err
	}

	if total < 4 {
		s.logger.Warnf("wallet pool of %d is too small to reserve delegated senders; contract-sender recipes will use default code", total)

		return nil
	}

	env.contractCount = max(total/4, 1)
	env.plainCount = total - env.contractCount

	wallets := make([]*spamoor.Wallet, 0, env.contractCount)
	for i := 0; i < env.contractCount; i++ {
		wallets = append(wallets, s.walletPool.GetWallet(spamoor.SelectWalletByIndex, env.plainCount+i))
	}

	return DelegateProbe(ctx, s.logger, s.walletPool, s.options.ClientGroup, deployment.Address, wallets, feeCap, tipCap)
}

// fees resolves the configured fee caps.
func (s *Scenario) fees(client *spamoor.Client) (*big.Int, *big.Int, error) {
	baseFeeWei, tipFeeWei := spamoor.ResolveFees(s.options.BaseFee, s.options.TipFee, s.options.BaseFeeWei, s.options.TipFeeWei)

	return s.walletPool.GetSuggestedFees(client, baseFeeWei, tipFeeWei)
}

// probeCapabilities settles the features no predeploy announces by sending two
// transactions that differ only in the feature: if the plain one lands and the other does
// not, the feature is unsupported. The signal is accept/reject, never error text.
func (s *Scenario) probeCapabilities(ctx context.Context, env *environment) {
	if s.options.AssertFrames == "off" || !s.axes.enabled(axisAssert) {
		env.allowAssert = false
	} else if s.options.AssertFrames == "on" {
		env.allowAssert = true
	} else {
		s.logger.Infof("probing EIP-7906 ASSERT support, this takes up to %v blocks per probe transaction", probeInclusionBlocks)

		env.allowAssert = s.abProbe(ctx, env, "ASSERT", func(frames []*txtypes.Frame) []*txtypes.Frame {
			return append(frames, txtypes.AssertFrame(txtypes.ExpiryVerifier, expiryData(s.deadline()),
				txtypes.FrameLimits{Execution: s.options.VerifyGas}))
		})
	}

	if s.options.AssertFrames == "auto" && s.axes.enabled(axisAssert) {
		s.logger.Infof("EIP-7906 ASSERT frames are %s on this chain", supportWord(env.allowAssert))
	}
}

// supportWord renders a capability probe's result.
func supportWord(supported bool) string {
	if supported {
		return "supported"
	}

	return "not supported"
}

// abProbe sends a minimal transaction with and without a feature and reports whether the
// chain accepted both.
func (s *Scenario) abProbe(ctx context.Context, env *environment, name string, addFeature func([]*txtypes.Frame) []*txtypes.Frame) bool {
	client := s.walletPool.GetClient(spamoor.WithClientGroup(s.options.ClientGroup))
	if client == nil {
		return false
	}

	wallet := s.walletPool.GetWellKnownWallet(CapabilityProbeWalletName)
	if wallet == nil {
		return false
	}

	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return false
	}

	if err := s.sendProbeTx(ctx, client, wallet, env, s.baselineFrames(), feeCap, tipCap); err != nil {
		s.logger.Warnf("could not establish a baseline for the %s probe, assuming unsupported: %v", name, err)

		return false
	}

	if err := s.sendProbeTx(ctx, client, wallet, env, addFeature(s.baselineFrames()), feeCap, tipCap); err != nil {
		s.logger.Infof("%s probe transaction did not confirm: %v", name, err)

		return false
	}

	return true
}

// CapabilityProbeWalletName is the wallet capability probes are sent from. It is
// deliberately not one of the fuzzing wallets: a probe that is accepted but never
// included leaves a pending transaction behind, and everything the wallet sends after it
// would queue behind that.
const CapabilityProbeWalletName = "frametx-fuzz-prober"

// baselineFrames is the minimal frame transaction body: the sender approves itself and
// runs one empty call.
func (s *Scenario) baselineFrames() []*txtypes.Frame {
	return []*txtypes.Frame{
		txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: s.options.VerifyGas}),
		txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: s.options.UserOpGas}),
	}
}

// awaitFrameAcceptance blocks until the chain includes a baseline frame transaction.
//
// The frame-family contracts are ordinary contracts and can be in state before the fork
// activates (the genesis generator deploys them at genesis), so finding them settles the
// active protocol extensions but not whether frame transactions are accepted yet. The capability
// probes read a refusal as "unsupported" and the coverage report counts every refusal,
// so neither may start before the chain takes frame transactions.
func (s *Scenario) awaitFrameAcceptance(ctx context.Context, env *environment) error {
	wallet := s.walletPool.GetWellKnownWallet(CapabilityProbeWalletName)
	if wallet == nil {
		return fmt.Errorf("the %q well-known wallet is not registered", CapabilityProbeWalletName)
	}

	lastReason := ""

	for {
		client := s.walletPool.GetClient(spamoor.WithClientGroup(s.options.ClientGroup))
		if client == nil {
			return scenario.ErrNoClients
		}

		feeCap, tipCap, err := s.fees(client)
		if err == nil {
			err = s.sendProbeTx(ctx, client, wallet, env, s.baselineFrames(), feeCap, tipCap)
		}

		if err == nil {
			if lastReason != "" {
				s.logger.Infof("the chain accepts frame transactions now")
			}

			return nil
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if reason := err.Error(); reason != lastReason {
			s.logger.Infof("the chain does not take frame transactions yet (%v), retrying every slot", err)
			lastReason = reason
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.walletPool.GetTxPool().GetSlotDuration()):
		}
	}
}

// probeInclusionBlocks is how many blocks a capability probe gives its transaction to
// land in.
//
// A rejection is not the only way a chain says no: a client that does not implement the
// feature may still accept the transaction into its mempool and simply never build a
// block containing it. The probe would then wait forever, so a transaction still missing
// after this many blocks counts as a negative result. Blocks rather than a wall clock
// duration, because what the probe is waiting for is a block builder's decision.
const probeInclusionBlocks = 5

// sendProbeTx submits one capability probe transaction and waits for its receipt.
func (s *Scenario) sendProbeTx(ctx context.Context, client *spamoor.Client, wallet *spamoor.Wallet, env *environment, frames []*txtypes.Frame, feeCap, tipCap *big.Int) error {
	allFrames := make([]*txtypes.Frame, 0, 1+len(frames))
	allFrames = append(allFrames, txtypes.Secp256k1ProofFrame(wallet.GetAddress()))
	allFrames = append(allFrames, frames...)

	frameTx := txtypes.NewFrameTxWithExtensions(env.extensions, nil, wallet.GetAddress(), 0,
		txtypes.FrameFees{
			GasTipCap: uint256.MustFromBig(tipCap),
			GasFeeCap: uint256.MustFromBig(feeCap),
		},
		allFrames,
	)

	tx, err := wallet.BuildFrameTx(frameTx)
	if err != nil {
		return err
	}

	txpool := s.walletPool.GetTxPool()

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Give up once the chain has built probeInclusionBlocks blocks without the
	// transaction. The subscription is in place before the transaction is submitted, so
	// the count only covers blocks that could have carried it.
	var blocks atomic.Int64

	subscription := txpool.SubscribeToBlockUpdates(s.walletPool, func(_ uint64, _ *spamoor.WalletPoolBlockStats) {
		if blocks.Add(1) >= probeInclusionBlocks {
			cancel()
		}
	})
	defer txpool.UnsubscribeFromBlockUpdates(subscription)

	if _, err := txpool.SendAndAwaitTransaction(probeCtx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: true,
	}); err != nil {
		if ctx.Err() == nil && errors.Is(probeCtx.Err(), context.Canceled) {
			// The pool's inclusion tracking can miss a transaction that lands in the
			// block right after the wallet's previous one (seen right after the fork,
			// where a probe follows the acceptance probe), so ask the node before
			// counting the transaction as never included.
			if receipt, err := client.GetTransactionReceipt(ctx, tx.Hash()); err == nil && receipt != nil {
				return nil
			}

			// The transaction is in a mempool, it just never made it into a block.
			// Its nonce stays consumed: reusing it would collide with the copy the
			// node still holds, which is why probes run on their own wallet.
			return fmt.Errorf("the probe transaction was accepted but not included within %v blocks", probeInclusionBlocks)
		}

		wallet.MarkSkippedNonce(tx.Nonce())

		return err
	}

	return nil
}
