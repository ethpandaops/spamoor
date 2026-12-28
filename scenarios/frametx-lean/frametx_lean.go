package frametxlean

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"math/big"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/scenarios/frametx"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txbuilder"
	"github.com/ethpandaops/spamoor/txtypes"
	"github.com/ethpandaops/spamoor/utils"
)

// Account modes: how an account comes to run the account code.
const (
	// AccountModeDeploy deploys every account with its own copy of the account code.
	AccountModeDeploy = "deploy"
	// AccountModeMigrate migrates an EOA: it delegates to a migrator with EIP-7702,
	// which transitions its delegation to an ECDSA-disabled 0xef0101 indicator pointing
	// at the account template via EIP-7851 SETSELFDELEGATE.
	AccountModeMigrate = "migrate"
	// AccountModeInitcode deploys accounts through CREATE2 using EIP-7851 SETSELFDELEGATE
	// in initcode (EIPs#12947), depositing only the 23-byte 0xef0101 indicator pointing at
	// the account template.
	AccountModeInitcode = "initcode"
)

// sweepTimeout bounds the return of the accounts' balances when the scenario ends.
const sweepTimeout = 90 * time.Second

type ScenarioOptions struct {
	TotalCount  uint64  `yaml:"total_count"`
	Throughput  uint64  `yaml:"throughput"`
	MaxPending  uint64  `yaml:"max_pending"`
	MaxWallets  uint64  `yaml:"max_wallets"`
	Rebroadcast uint64  `yaml:"rebroadcast"`
	BaseFee     float64 `yaml:"base_fee"`
	TipFee      float64 `yaml:"tip_fee"`
	BaseFeeWei  string  `yaml:"base_fee_wei"`
	TipFeeWei   string  `yaml:"tip_fee_wei"`
	Timeout     string  `yaml:"timeout"`
	ClientGroup string  `yaml:"client_group"`
	LogTxs      bool    `yaml:"log_txs"`

	AccountMode   string  `yaml:"account_mode"`
	AccountFund   float64 `yaml:"account_fund"`
	AccountRefill float64 `yaml:"account_refill"`
	Sweep         bool    `yaml:"sweep"`

	Shapes        string `yaml:"shapes"`
	Envelope      string `yaml:"envelope"`
	FramesPerTx   uint64 `yaml:"frames_per_tx"`
	UserOpGas     uint64 `yaml:"user_op_gas"`
	VerifyGas     uint64 `yaml:"verify_gas"`
	StateGas      uint64 `yaml:"state_gas"`
	Amount        uint64 `yaml:"amount"`
	RandomAmount  bool   `yaml:"random_amount"`
	RandomTarget  bool   `yaml:"random_target"`
	Data          string `yaml:"data"`
	ExpiryOffset  uint64 `yaml:"expiry_offset"`
	VerifyFrames  bool   `yaml:"verify_frames"`
	SkipMempoolOK bool   `yaml:"skip_mempool_check"`
}

type Scenario struct {
	options    ScenarioOptions
	logger     *logrus.Entry
	walletPool *spamoor.WalletPool

	shapes     *frametx.ShapeSet
	extensions txtypes.FrameExtensions
	autoDetect bool
	callData   []byte

	accountFundWei   *big.Int
	accountRefillWei *big.Int

	// template is the delegate contract migrated EOAs point to via EIP-7851, and
	// migrator is the contract an EOA delegates to for its migration. Only migrate mode
	// deploys them.
	template common.Address
	migrator common.Address

	accounts []*account

	framesChecked  atomic.Uint64
	framesMismatch atomic.Uint64
	missingReceipt atomic.Uint64
}

var ScenarioName = "frametx-lean"
var ScenarioDefaultOptions = ScenarioOptions{
	TotalCount:  0,
	Throughput:  5,
	MaxPending:  0,
	MaxWallets:  0,
	Rebroadcast: 1,
	BaseFee:     20,
	TipFee:      2,
	Timeout:     "",
	ClientGroup: "",
	LogTxs:      false,

	AccountMode:   AccountModeDeploy,
	AccountFund:   1,
	AccountRefill: 0.25,
	Sweep:         true,

	Shapes:       "self-verify,transfer",
	Envelope:     "auto",
	FramesPerTx:  4,
	UserOpGas:    30000,
	VerifyGas:    25000,
	StateGas:     0,
	Amount:       20,
	RandomAmount: true,
	RandomTarget: false,
	Data:         "",
	ExpiryOffset: 600,
	VerifyFrames: true,
}
var ScenarioDescriptor = scenario.Descriptor{
	Name:           ScenarioName,
	Description:    "Send EIP-8141 frame transactions from post-quantum accounts authenticated with leanSPHINCS proof frames",
	DefaultOptions: ScenarioDefaultOptions,
	NewScenario:    newScenario,
}

func newScenario(logger logrus.FieldLogger) scenario.Scenario {
	return &Scenario{
		logger: logger.WithField("scenario", ScenarioName),
	}
}

func (s *Scenario) Flags(flags *pflag.FlagSet) error {
	flags.Uint64VarP(&s.options.TotalCount, "count", "c", ScenarioDefaultOptions.TotalCount, "Total number of frame transactions to send")
	flags.Uint64VarP(&s.options.Throughput, "throughput", "t", ScenarioDefaultOptions.Throughput, "Number of frame transactions to send per slot")
	flags.Uint64Var(&s.options.MaxPending, "max-pending", ScenarioDefaultOptions.MaxPending, "Maximum number of pending transactions")
	flags.Uint64Var(&s.options.MaxWallets, "max-wallets", ScenarioDefaultOptions.MaxWallets, "Maximum number of child wallets, each owning one post-quantum account")
	flags.Uint64Var(&s.options.Rebroadcast, "rebroadcast", ScenarioDefaultOptions.Rebroadcast, "Enable reliable rebroadcast system")
	flags.Float64Var(&s.options.BaseFee, "basefee", ScenarioDefaultOptions.BaseFee, "Max fee per gas to use in transactions (in gwei)")
	flags.Float64Var(&s.options.TipFee, "tipfee", ScenarioDefaultOptions.TipFee, "Max tip per gas to use in transactions (in gwei)")
	flags.StringVar(&s.options.BaseFeeWei, "basefee-wei", "", "Max fee per gas in wei (overrides --basefee for L2 sub-gwei fees)")
	flags.StringVar(&s.options.TipFeeWei, "tipfee-wei", "", "Max tip per gas in wei (overrides --tipfee for L2 sub-gwei fees)")
	flags.StringVar(&s.options.Timeout, "timeout", ScenarioDefaultOptions.Timeout, "Timeout for the scenario (e.g. '1h', '30m', '5s') - empty means no timeout")
	flags.StringVar(&s.options.ClientGroup, "client-group", ScenarioDefaultOptions.ClientGroup, "Client group to use for sending transactions")
	flags.BoolVar(&s.options.LogTxs, "log-txs", ScenarioDefaultOptions.LogTxs, "Log all submitted transactions")

	flags.StringVar(&s.options.AccountMode, "account-mode", ScenarioDefaultOptions.AccountMode, "How accounts get their code: deploy (own copy), migrate (EOA via EIP-7702 + EIP-7851 SETSELFDELEGATE), or initcode (CREATE2 via EIP-7851 initcode SETSELFDELEGATE)")
	flags.Float64Var(&s.options.AccountFund, "account-fund", ScenarioDefaultOptions.AccountFund, "ETH an owner wallet sends to its account per top-up")
	flags.Float64Var(&s.options.AccountRefill, "account-refill", ScenarioDefaultOptions.AccountRefill, "Account balance in ETH below which it is topped up")
	flags.BoolVar(&s.options.Sweep, "sweep", ScenarioDefaultOptions.Sweep, "Return the accounts' balances to their owner wallets when the scenario ends")

	flags.StringVar(&s.options.Shapes, "shapes", ScenarioDefaultOptions.Shapes, "Weighted list of frame shapes to send, as in the frametx scenario (e.g. 'self-verify:10,atomic:2' or 'all')")
	flags.StringVar(&s.options.Envelope, "envelope", ScenarioDefaultOptions.Envelope, "Protocol extension set: auto, full, keyed or base, as in the frametx scenario")
	flags.Uint64Var(&s.options.FramesPerTx, "frames-per-tx", ScenarioDefaultOptions.FramesPerTx, "Number of user operation frames for the batch shape")
	flags.Uint64Var(&s.options.UserOpGas, "user-op-gas", ScenarioDefaultOptions.UserOpGas, "Execution gas limit per user operation frame")
	flags.Uint64Var(&s.options.VerifyGas, "verify-gas", ScenarioDefaultOptions.VerifyGas, "Execution gas limit for the account's validation frame")
	flags.Uint64Var(&s.options.StateGas, "state-gas", ScenarioDefaultOptions.StateGas, "Additional state gas budget per user operation frame")
	flags.Uint64Var(&s.options.Amount, "amount", ScenarioDefaultOptions.Amount, "Transfer amount per value-bearing frame (in gwei)")
	flags.BoolVar(&s.options.RandomAmount, "random-amount", ScenarioDefaultOptions.RandomAmount, "Use random amounts for value-bearing frames (with --amount as limit)")
	flags.BoolVar(&s.options.RandomTarget, "random-target", ScenarioDefaultOptions.RandomTarget, "Use random, non-existent target addresses")
	flags.StringVar(&s.options.Data, "data", ScenarioDefaultOptions.Data, "Call data for user operation frames")
	flags.Uint64Var(&s.options.ExpiryOffset, "expiry-offset", ScenarioDefaultOptions.ExpiryOffset, "Seconds ahead of now for the expiry shape's deadline")
	flags.BoolVar(&s.options.VerifyFrames, "verify-frames", ScenarioDefaultOptions.VerifyFrames, "Check per-frame receipt statuses against what each shape should produce")
	flags.BoolVar(&s.options.SkipMempoolOK, "skip-mempool-check", false, "Skip the local public-mempool policy check before sending")

	return nil
}

func (s *Scenario) Init(options *scenario.Options) error {
	s.walletPool = options.WalletPool

	if options.Config != "" {
		err := scenario.ParseAndValidateConfig(&ScenarioDescriptor, options.Config, &s.options, s.logger)
		if err != nil {
			return err
		}
	}

	switch s.options.AccountMode {
	case AccountModeDeploy, AccountModeMigrate, AccountModeInitcode:
	default:
		return fmt.Errorf("unknown account mode %q (want deploy, migrate or initcode)", s.options.AccountMode)
	}

	shapes, err := frametx.ParseShapes(s.options.Shapes)
	if err != nil {
		return err
	}

	s.shapes = shapes

	if s.extensions, s.autoDetect, err = frametx.ParseEnvelope(s.options.Envelope); err != nil {
		return err
	}

	if s.options.Data != "" {
		callData, err := txbuilder.ParseBlobRefsBytes(strings.Split(s.options.Data, ","), nil)
		if err != nil {
			return fmt.Errorf("failed to parse data: %w", err)
		}

		s.callData = callData
	}

	if s.options.AccountFund <= 0 || s.options.AccountRefill >= s.options.AccountFund {
		return fmt.Errorf("account_fund must be positive and above account_refill")
	}

	s.accountFundWei = etherToWei(s.options.AccountFund)
	s.accountRefillWei = etherToWei(s.options.AccountRefill)

	if s.options.TotalCount == 0 && s.options.Throughput == 0 {
		return fmt.Errorf("neither total count nor throughput limit set, must define at least one of them (see --help for list of all flags)")
	}

	// One account per child wallet, and one transaction in flight per account.
	switch {
	case s.options.MaxWallets > 0:
		s.walletPool.SetWalletCount(s.options.MaxWallets)
	case s.options.TotalCount > 0:
		s.walletPool.SetWalletCount(min(max(s.options.TotalCount/10, 4), 200))
	default:
		s.walletPool.SetWalletCount(min(max(s.options.Throughput*3, 4), 200))
	}

	// Child wallets pay for their account's creation and keep it funded.
	refill := new(big.Int).Mul(s.accountFundWei, big.NewInt(2))
	refill.Add(refill, etherToWei(1))
	threshold := new(big.Int).Add(s.accountFundWei, etherToWei(0.5))

	s.walletPool.SetRefillAmount(uint256.MustFromBig(refill))
	s.walletPool.SetRefillBalance(uint256.MustFromBig(threshold))

	if s.options.AccountMode != AccountModeDeploy {
		s.walletPool.AddWellKnownWallet(&spamoor.WellKnownWalletConfig{
			Name:          "deployer",
			RefillAmount:  utils.EtherToWei(uint256.NewInt(5)),
			RefillBalance: utils.EtherToWei(uint256.NewInt(2)),
		})
	}

	return nil
}

func (s *Scenario) Run(ctx context.Context) error {
	if err := s.checkFrameTxSupport(ctx); err != nil {
		return err
	}

	if err := s.deployInfrastructure(ctx); err != nil {
		return err
	}

	if err := s.prepareAccounts(ctx); err != nil {
		return err
	}

	maxPending := s.options.MaxPending
	if maxPending == 0 {
		// An account has one transaction in flight, so more would only queue.
		maxPending = uint64(len(s.accounts))
	}

	err := scenario.RunTransactionScenario(ctx, scenario.TransactionScenarioOptions{
		TotalCount:                  s.options.TotalCount,
		Throughput:                  s.options.Throughput,
		MaxPending:                  maxPending,
		ThroughputIncrementInterval: 0,
		Timeout:                     s.parseTimeout(),
		WalletPool:                  s.walletPool,

		Logger: s.logger,
		ProcessNextTxFn: func(ctx context.Context, params *scenario.ProcessNextTxParams) error {
			acct := s.accounts[params.TxIdx%uint64(len(s.accounts))]

			// Frame mempools admit one transaction per sender. Hold the account's slot
			// through confirmation, so a fast submission cannot advance its nonce ahead
			// of the chain.
			select {
			case acct.slot <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}

			defer func() { <-acct.slot }()

			logger := s.logger.WithField("account", acct.address.Hex())
			receiptChan, tx, client, err := s.sendTx(ctx, acct, params.TxIdx)

			if client != nil {
				logger = logger.WithField("rpc", client.GetName())
			}

			if tx != nil {
				logger = logger.WithField("nonce", tx.Nonce())
			}

			params.NotifySubmitted()
			params.OrderedLogCb(func() {
				if err != nil {
					logger.Warnf("could not send frame transaction: %v", err)
				} else if s.options.LogTxs {
					logger.Infof("sent frame tx #%6d: %v", params.TxIdx+1, tx.Hash().String())
				} else {
					logger.Debugf("sent frame tx #%6d: %v", params.TxIdx+1, tx.Hash().String())
				}
			})

			if _, waitErr := receiptChan.Wait(ctx); waitErr != nil {
				return waitErr
			}

			return err
		},
	})

	checked := s.framesChecked.Load()
	if s.options.VerifyFrames && checked > 0 {
		s.logger.Infof("frame receipt check: %d transactions verified, %d mismatched, %d without frame receipts",
			checked, s.framesMismatch.Load(), s.missingReceipt.Load())
	}

	if s.options.Sweep {
		s.sweepAccounts(ctx)
	}

	return err
}

// checkFrameTxSupport waits for the chain to implement EIP-8141 and adopts its active
// protocol extensions.
func (s *Scenario) checkFrameTxSupport(ctx context.Context) error {
	txpool := s.walletPool.GetTxPool()

	if !txpool.IsAmsterdam() {
		return fmt.Errorf("frame transactions need the Amsterdam (EIP-8037) gas model, but --pre-amsterdam-fee-model is set")
	}

	support, err := txpool.AwaitFrameSupport(ctx, s.logger)
	if err != nil {
		return err
	}

	extensions, err := frametx.ResolveExtensions(s.extensions, s.autoDetect, support.Extensions, s.logger)
	if err != nil {
		return err
	}

	s.extensions = extensions

	return nil
}

func (s *Scenario) parseTimeout() time.Duration {
	if s.options.Timeout == "" {
		return 0
	}

	timeout, err := time.ParseDuration(s.options.Timeout)
	if err != nil {
		s.logger.Errorf("invalid timeout value: %v", err)

		return 0
	}

	s.logger.Infof("Timeout set to %v", timeout)

	return timeout
}

// suggestedFees resolves the fee caps for a transaction sent through client.
func (s *Scenario) suggestedFees(client *spamoor.Client) (*big.Int, *big.Int, error) {
	baseFeeWei, tipFeeWei := spamoor.ResolveFees(s.options.BaseFee, s.options.TipFee, s.options.BaseFeeWei, s.options.TipFeeWei)

	return s.walletPool.GetSuggestedFees(client, baseFeeWei, tipFeeWei)
}

// deployInfrastructure deploys the shared contracts needed by migrate and initcode modes,
// through the CREATE2 factory from the deployer wallet: the template that delegated
// accounts point to via EIP-7851, and (in migrate mode) the migrator an EOA delegates to
// via EIP-7702. Existing deployments are reused.
func (s *Scenario) deployInfrastructure(ctx context.Context) error {
	if s.options.AccountMode == AccountModeDeploy {
		return nil
	}

	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, 0),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	if client == nil {
		return scenario.ErrNoClients
	}

	deployer := s.walletPool.GetWellKnownWallet("deployer")
	if deployer == nil {
		return scenario.ErrNoWallet
	}

	feeCap, tipCap, err := s.suggestedFees(client)
	if err != nil {
		return err
	}

	deploy := func(name string, initcode []byte) (common.Address, error) {
		salt := sha256.Sum256([]byte("frametx-lean/" + name + "/v1"))

		addr, tx, err := s.walletPool.GetDeploymentFactory().GetContractDeployment(ctx, initcode, salt, client, deployer, feeCap, tipCap, false)
		if err != nil {
			return common.Address{}, fmt.Errorf("prepare %s deployment: %w", name, err)
		}

		if tx == nil {
			s.logger.Infof("using existing %s at %s", name, addr.Hex())

			return addr, nil
		}

		if err := s.sendAndCheck(ctx, deployer, tx, client, name+" deployment"); err != nil {
			return common.Address{}, err
		}

		s.logger.Infof("deployed %s at %s", name, addr.Hex())

		return addr, nil
	}

	initcode, err := templateInitcode()
	if err != nil {
		return err
	}

	if s.template, err = deploy("account template", initcode); err != nil {
		return err
	}

	if s.options.AccountMode != AccountModeMigrate {
		return nil
	}

	if initcode, err = migratorInitcode(); err != nil {
		return err
	}

	s.migrator, err = deploy("migrator", initcode)

	return err
}

// prepareAccounts derives the key of one account per child wallet, then creates and
// funds the accounts. Keys are derived on every core; the chain work runs a few
// accounts at a time, each from its own owner wallet.
func (s *Scenario) prepareAccounts(ctx context.Context) error {
	count := int(s.walletPool.GetConfiguredWalletCount())
	s.accounts = make([]*account, count)

	for i := range count {
		owner := s.walletPool.GetWallet(spamoor.SelectWalletByIndex, i)
		if owner == nil {
			return scenario.ErrNoWallet
		}

		s.accounts[i] = newAccount(s.logger, owner)
	}

	s.logger.Infof("deriving %d leanSPHINCS keys", count)

	if err := s.forEachAccount(ctx, runtime.NumCPU(), func(_ int, acct *account) error {
		return acct.deriveKey()
	}); err != nil {
		return err
	}

	if err := s.forEachAccount(ctx, 8, func(idx int, acct *account) error {
		client := s.walletPool.GetClient(
			spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, idx),
			spamoor.WithClientGroup(s.options.ClientGroup),
		)
		if client == nil {
			return scenario.ErrNoClients
		}

		feeCap, tipCap, err := s.suggestedFees(client)
		if err != nil {
			return err
		}

		if err := acct.owner.ResetNoncesIfNeeded(ctx, client); err != nil {
			return err
		}

		return acct.prepare(ctx, s, client, feeCap, tipCap)
	}); err != nil {
		return err
	}

	s.logger.Infof("%d post-quantum accounts ready (%s)", count, s.options.AccountMode)

	return nil
}

// forEachAccount runs fn for every account on up to workers goroutines, and returns the
// first error.
func (s *Scenario) forEachAccount(ctx context.Context, workers int, fn func(idx int, acct *account) error) error {
	jobs := make(chan int, len(s.accounts))
	for i := range s.accounts {
		jobs <- i
	}

	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for range min(workers, len(s.accounts)) {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}

				if err := fn(idx, s.accounts[idx]); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()

					return
				}
			}
		}()
	}

	wg.Wait()

	if firstErr != nil {
		return firstErr
	}

	return ctx.Err()
}

// buildTx assembles and signs a frame transaction of acct: the leanSPHINCS proof of
// its key over the signature hash, then the given frames, which start at the account's
// validation frame.
func (s *Scenario) buildTx(acct *account, frames []*txtypes.Frame, feeCap, tipCap *big.Int) (*txtypes.Transaction, error) {
	frames = append([]*txtypes.Frame{txtypes.LeanSphincsProofFrame(acct.publicKey())}, frames...)

	frameTx := txtypes.NewFrameTxWithExtensions(s.extensions, nil, acct.address, 0,
		txtypes.FrameFees{
			GasTipCap: uint256.MustFromBig(tipCap),
			GasFeeCap: uint256.MustFromBig(feeCap),
		},
		frames,
	)

	if err := acct.wallet.PrepareFrameTx(frameTx); err != nil {
		return nil, err
	}

	fail := func(err error) (*txtypes.Transaction, error) {
		acct.wallet.MarkSkippedNonce(frameTx.NonceSeq)

		return nil, err
	}

	if err := frameTx.SignProofLeanSphincs(0, acct.key); err != nil {
		return fail(fmt.Errorf("sign leanSPHINCS proof: %w", err))
	}

	if err := frameTx.ValidatePayload(); err != nil {
		return fail(err)
	}

	if err := frameTx.VerifyProofs(); err != nil {
		return fail(err)
	}

	if !s.options.SkipMempoolOK {
		if err := frameTx.ValidateMempoolPrefix(); err != nil {
			return fail(err)
		}
	}

	return txtypes.NewTx(frameTx), nil
}

// sendTx builds, signs and submits one transaction of acct. Called with the account's
// slot held.
func (s *Scenario) sendTx(ctx context.Context, acct *account, txIdx uint64) (scenario.ReceiptChan, *txtypes.Transaction, *spamoor.Client, error) {
	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, int(txIdx)),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	if client == nil {
		return nil, nil, nil, scenario.ErrNoClients
	}

	if err := acct.wallet.ResetNoncesIfNeeded(ctx, client); err != nil {
		return nil, nil, client, err
	}

	feeCap, tipCap, err := s.suggestedFees(client)
	if err != nil {
		return nil, nil, client, err
	}

	if err := acct.topUp(ctx, s, client, feeCap, tipCap); err != nil {
		return nil, nil, client, err
	}

	shape, err := s.buildShapeFor(txIdx, acct)
	if err != nil {
		return nil, nil, client, err
	}

	tx, err := s.buildTx(acct, shape.Frames, feeCap, tipCap)
	if err != nil {
		return nil, nil, client, err
	}

	receiptChan := make(scenario.ReceiptChan, 1)

	err = s.walletPool.GetTxPool().SendTransaction(ctx, acct.wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: s.options.Rebroadcast > 0,
		OnComplete: func(_ *txtypes.Transaction, receipt *txtypes.Receipt, _ error) {
			receiptChan <- receipt
		},
		OnConfirm: func(tx *txtypes.Transaction, receipt *txtypes.Receipt) {
			s.onConfirm(client, shape, txIdx, tx, receipt)
		},
		LogFn: spamoor.GetDefaultLogFn(s.logger, shape.Name, fmt.Sprintf("%6d", txIdx+1), tx),
	})
	if err != nil {
		acct.wallet.MarkSkippedNonce(tx.Nonce())

		return nil, nil, client, err
	}

	return receiptChan, tx, client, nil
}

// buildShapeFor assembles the frames of the shape selected for this transaction, with
// the expected status of the proof frame the transaction leads with.
func (s *Scenario) buildShapeFor(txIdx uint64, acct *account) (*frametx.Shape, error) {
	target := s.accounts[(txIdx+1)%uint64(len(s.accounts))].owner.GetAddress()
	targetEmpty := false

	if s.options.RandomTarget {
		addrBytes := make([]byte, 20)
		if _, err := rand.Read(addrBytes); err != nil {
			return nil, err
		}

		target = common.Address(addrBytes)
		targetEmpty = true
	}

	amount := uint256.NewInt(s.options.Amount)
	amount = amount.Mul(amount, uint256.NewInt(1000000000))

	if s.options.RandomAmount && !amount.IsZero() {
		n, err := rand.Int(rand.Reader, amount.ToBig())
		if err == nil {
			amount = uint256.MustFromBig(n)
		}
	}

	shape, err := s.shapes.Build(txIdx, frametx.ShapeParams{
		Sender:         acct.address,
		Target:         target,
		TargetEmpty:    targetEmpty,
		Amount:         amount,
		Data:           s.callData,
		UserOpGas:      s.options.UserOpGas,
		VerifyGas:      s.options.VerifyGas,
		StateGas:       s.options.StateGas,
		FrameCount:     s.options.FramesPerTx,
		ReservedFrames: 1,
		ExpiryAt:       uint64(time.Now().Unix()) + s.options.ExpiryOffset,
	})
	if err != nil {
		return nil, err
	}

	shape.ExpectedStatus = append([]uint64{txtypes.FrameStatusSuccess}, shape.ExpectedStatus...)

	return shape, nil
}

// onConfirm logs the confirmation and compares the frame receipts against what the
// shape should have produced.
func (s *Scenario) onConfirm(client *spamoor.Client, shape *frametx.Shape, txIdx uint64, tx *txtypes.Transaction, receipt *txtypes.Receipt) {
	txFees := utils.GetTransactionFees(tx, receipt)
	logger := s.logger.WithField("rpc", client.GetName())

	extra := receipt.FrameExtra()
	if extra == nil {
		s.missingReceipt.Add(1)
		logger.Debugf(" frame tx %d (%s) confirmed in block #%v without frame receipts. total fee: %v gwei",
			txIdx+1, shape.Name, receipt.BlockNumber.String(), txFees.TotalFeeGweiString())

		return
	}

	logger.Debugf(" frame tx %d (%s) confirmed in block #%v. payer: %v, frames: %v, exec gas: %v, state gas: %v, total fee: %v gwei",
		txIdx+1, shape.Name, receipt.BlockNumber.String(), extra.Payer.Hex(), frametx.FormatStatuses(extra),
		extra.TotalExecutionGas(), extra.TotalStateGas(), txFees.TotalFeeGweiString())

	if !s.options.VerifyFrames {
		return
	}

	s.framesChecked.Add(1)

	if mismatch := frametx.CompareStatuses(shape.ExpectedStatus, extra); mismatch != "" {
		s.framesMismatch.Add(1)
		logger.Warnf("frame receipt mismatch for %s tx %v: %s", shape.Name, tx.Hash().Hex(), mismatch)

		return
	}

	if frameTx, ok := tx.Inner().(*txtypes.FrameTx); ok && extra.AssertReverted(frameTx) != shape.ExpectBodyReverted {
		s.framesMismatch.Add(1)
		logger.Warnf("frame body revert mismatch for %s tx %v: expected body reverted = %v",
			shape.Name, tx.Hash().Hex(), shape.ExpectBodyReverted)
	}
}

// sweepAccounts sends every account's balance back to its owner wallet with a
// post-quantum frame transaction, so the funds are within reach of the wallet pool's
// reclaim again. It is best effort: an account whose sweep fails keeps its balance,
// which the next run with the same wallets finds and uses.
func (s *Scenario) sweepAccounts(ctx context.Context) {
	// The scenario's context is usually cancelled by now.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepTimeout)
	defer cancel()

	var swept atomic.Uint64

	_ = s.forEachAccount(ctx, 8, func(idx int, acct *account) error {
		if acct.wallet == nil {
			return nil
		}

		ok, err := s.sweepAccount(ctx, idx, acct)
		if err != nil {
			acct.logger.Warnf("could not return the account's balance to its owner: %v", err)
		} else if ok {
			swept.Add(1)
		}

		return nil
	})

	s.logger.Infof("returned the balance of %d of %d accounts to their owner wallets", swept.Load(), len(s.accounts))
}

// sweepAccount sends the account's balance, less what the transaction can cost, to its
// owner. It reports false when there is nothing worth sending.
func (s *Scenario) sweepAccount(ctx context.Context, idx int, acct *account) (bool, error) {
	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, idx),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	if client == nil {
		return false, scenario.ErrNoClients
	}

	select {
	case acct.slot <- struct{}{}:
		defer func() { <-acct.slot }()
	case <-ctx.Done():
		return false, ctx.Err()
	}

	if err := acct.wallet.UpdateWallet(ctx, client, true); err != nil {
		return false, err
	}

	feeCap, tipCap, err := s.suggestedFees(client)
	if err != nil {
		return false, err
	}

	owner := acct.owner.GetAddress()
	frames := func(value *uint256.Int) []*txtypes.Frame {
		return []*txtypes.Frame{
			txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: s.options.VerifyGas}),
			txtypes.UserOpFrame(&owner, value, nil, txtypes.FrameLimits{Execution: s.options.UserOpGas}),
		}
	}

	// The fee budget does not depend on the value, so a first transaction prices it.
	probe, err := s.buildTx(acct, frames(uint256.NewInt(1)), feeCap, tipCap)
	if err != nil {
		return false, err
	}

	acct.wallet.MarkSkippedNonce(probe.Nonce())

	probeTx, ok := probe.Inner().(*txtypes.FrameTx)
	if !ok || probeTx.Fees.MaxFee == nil {
		return false, fmt.Errorf("sweep transaction has no fee budget")
	}

	// The payer is charged the whole budget up front, and what it does not use comes
	// back after the transfer: that remainder stays in the account.
	value := new(big.Int).Sub(acct.wallet.GetBalance(), probeTx.Fees.MaxFee.ToBig())
	if value.Sign() <= 0 {
		return false, nil
	}

	tx, err := s.buildTx(acct, frames(uint256.MustFromBig(value)), feeCap, tipCap)
	if err != nil {
		return false, err
	}

	receipt, err := s.walletPool.GetTxPool().SendAndAwaitTransaction(ctx, acct.wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: true,
	})
	if err != nil {
		return false, err
	}

	if receipt == nil || receipt.Status != txtypes.ReceiptStatusSuccessful {
		return false, fmt.Errorf("sweep transaction %s failed", tx.Hash().Hex())
	}

	return true, nil
}

func etherToWei(eth float64) *big.Int {
	wei, _ := new(big.Float).Mul(big.NewFloat(eth), big.NewFloat(1e18)).Int(nil)

	return wei
}
