package registration

import (
	"context"
	"fmt"
	"math/big"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txbuilder"
	"github.com/ethpandaops/spamoor/txtypes"
	"github.com/ethpandaops/spamoor/utils"
)

const (
	roleValidator = "validator"
	roleBuilder   = "builder"

	validatorContract = "0x8874C93c00294137fc7f76089058d1cdf40A8483"
	builderContract   = "0xB02e5E352e1aBbD14eBB6968110CAc90270b8483"

	// gasPerRequest covers a request that fills new storage slots under EIP-8037 state gas.
	gasPerRequest = 1000000
)

// ScenarioOptions defines the configuration options of the scenario.
type ScenarioOptions struct {
	TotalCount      uint64  `yaml:"total_count"`
	Throughput      uint64  `yaml:"throughput"`
	MaxPending      uint64  `yaml:"max_pending"`
	MaxWallets      uint64  `yaml:"max_wallets"`
	Rebroadcast     uint64  `yaml:"rebroadcast"`
	BaseFee         float64 `yaml:"base_fee"`
	TipFee          float64 `yaml:"tip_fee"`
	BaseFeeWei      string  `yaml:"base_fee_wei"`
	TipFeeWei       string  `yaml:"tip_fee_wei"`
	GasLimit        uint64  `yaml:"gas_limit"`
	Role            string  `yaml:"role"`
	ContractAddress string  `yaml:"contract_address"`
	Kinds           string  `yaml:"kinds"`
	BatchSize       uint64  `yaml:"batch_size"`
	KeyCount        uint64  `yaml:"key_count"`
	Pubkeys         string  `yaml:"pubkeys"`
	SweepThreshold  uint16  `yaml:"sweep_threshold"`
	WalletPrivkeys  string  `yaml:"wallet_privkeys"`
	Timeout         string  `yaml:"timeout"`
	ClientGroup     string  `yaml:"client_group"`
	LogTxs          bool    `yaml:"log_txs"`
}

// Scenario sends EIP-8483 registration requests.
type Scenario struct {
	options    ScenarioOptions
	logger     *logrus.Entry
	walletPool *spamoor.WalletPool

	kinds         []string
	pubkeys       [][]byte
	contract      common.Address
	batcher       common.Address
	fee           *uint256.Int
	registrations []*registration

	accepted atomic.Uint64
	rejected atomic.Uint64
}

// ScenarioName is the name of the scenario.
var ScenarioName = "pq-registration"

// ScenarioDefaultOptions are the options used when none are given.
var ScenarioDefaultOptions = ScenarioOptions{
	Throughput:  10,
	Rebroadcast: 1,
	BaseFee:     20,
	TipFee:      2,
	Role:        roleValidator,
	Kinds:       KindValid,
	BatchSize:   1,
	KeyCount:    32,
}

// ScenarioDescriptor describes the scenario to the plugin loader.
var ScenarioDescriptor = scenario.Descriptor{
	Name:           ScenarioName,
	Description:    "Send EIP-8483 post-quantum registration requests to the system contracts",
	DefaultOptions: ScenarioDefaultOptions,
	NewScenario:    newScenario,
}

func newScenario(logger logrus.FieldLogger) scenario.Scenario {
	return &Scenario{
		options: ScenarioDefaultOptions,
		logger:  logger.WithField("scenario", ScenarioName),
	}
}

// Flags registers the scenario's command line flags.
func (s *Scenario) Flags(flags *pflag.FlagSet) error {
	flags.Uint64VarP(&s.options.TotalCount, "count", "c", ScenarioDefaultOptions.TotalCount, "Total number of transactions to send")
	flags.Uint64VarP(&s.options.Throughput, "throughput", "t", ScenarioDefaultOptions.Throughput, "Number of transactions to send per slot")
	flags.Uint64Var(&s.options.MaxPending, "max-pending", ScenarioDefaultOptions.MaxPending, "Maximum number of pending transactions")
	flags.Uint64Var(&s.options.MaxWallets, "max-wallets", ScenarioDefaultOptions.MaxWallets, "Maximum number of child wallets to use")
	flags.Uint64Var(&s.options.Rebroadcast, "rebroadcast", ScenarioDefaultOptions.Rebroadcast, "Enable reliable rebroadcast system")
	flags.Float64Var(&s.options.BaseFee, "basefee", ScenarioDefaultOptions.BaseFee, "Max fee per gas to use in transactions (in gwei)")
	flags.Float64Var(&s.options.TipFee, "tipfee", ScenarioDefaultOptions.TipFee, "Max tip per gas to use in transactions (in gwei)")
	flags.StringVar(&s.options.BaseFeeWei, "basefee-wei", "", "Max fee per gas in wei (overrides --basefee for L2 sub-gwei fees)")
	flags.StringVar(&s.options.TipFeeWei, "tipfee-wei", "", "Max tip per gas in wei (overrides --tipfee for L2 sub-gwei fees)")
	flags.Uint64Var(&s.options.GasLimit, "gas-limit", ScenarioDefaultOptions.GasLimit, "Gas limit per transaction (0: 1,000,000 per request)")
	flags.StringVar(&s.options.Role, "role", ScenarioDefaultOptions.Role, "Contract to send requests to: validator or builder")
	flags.StringVar(&s.options.ContractAddress, "contract-address", ScenarioDefaultOptions.ContractAddress, "Registration contract address (default: the role's EIP-8483 address)")
	flags.StringVar(&s.options.Kinds, "kinds", ScenarioDefaultOptions.Kinds, "Weighted list of request kinds: valid, invalid-proof, consolidation (e.g. 'valid:8,invalid-proof,consolidation')")
	flags.Uint64Var(&s.options.BatchSize, "batch-size", ScenarioDefaultOptions.BatchSize, "Requests per transaction, sent through a helper contract when above 1")
	flags.Uint64Var(&s.options.KeyCount, "key-count", ScenarioDefaultOptions.KeyCount, "Number of leanXMSS keys to generate at startup and send in turn")
	flags.StringVar(&s.options.Pubkeys, "pubkeys", ScenarioDefaultOptions.Pubkeys, "Comma-separated BLS public keys to register for (default: random keys no validator has)")
	flags.Uint16Var(&s.options.SweepThreshold, "sweep-threshold", ScenarioDefaultOptions.SweepThreshold, "Sweep threshold of validator registrations (in ETH)")
	flags.StringVar(&s.options.WalletPrivkeys, "wallet-privkeys", ScenarioDefaultOptions.WalletPrivkeys, "Comma-separated private keys to send from instead of generated wallets, such as the withdrawal address of --pubkeys")
	flags.StringVar(&s.options.Timeout, "timeout", ScenarioDefaultOptions.Timeout, "Timeout for the scenario (e.g. '1h', '30m', '5s') - empty means no timeout")
	flags.StringVar(&s.options.ClientGroup, "client-group", ScenarioDefaultOptions.ClientGroup, "Client group to use for sending transactions")
	flags.BoolVar(&s.options.LogTxs, "log-txs", ScenarioDefaultOptions.LogTxs, "Log all submitted transactions")

	return nil
}

// Init validates the options and configures the wallet pool.
func (s *Scenario) Init(options *scenario.Options) error {
	s.walletPool = options.WalletPool

	if options.Config != "" {
		err := scenario.ParseAndValidateConfig(&ScenarioDescriptor, options.Config, &s.options, s.logger)
		if err != nil {
			return err
		}
	}

	if err := s.parseOptions(); err != nil {
		return err
	}

	privkeys := splitList(s.options.WalletPrivkeys)

	switch {
	case len(privkeys) > 0:
		s.walletPool.SetWalletPrivkeys(privkeys)
		s.walletPool.SetWalletCount(uint64(len(privkeys)))
	case s.options.MaxWallets > 0:
		s.walletPool.SetWalletCount(s.options.MaxWallets)
	case s.options.TotalCount > 0:
		s.walletPool.SetWalletCount(clamp(s.options.TotalCount/50, 10, 1000))
	default:
		s.walletPool.SetWalletCount(clamp(s.options.Throughput*10, 1, 1000))
	}

	if s.options.BatchSize > 1 {
		s.walletPool.AddWellKnownWallet(&spamoor.WellKnownWalletConfig{
			Name:          "deployer",
			RefillAmount:  utils.EtherToWei(uint256.NewInt(2)),
			RefillBalance: utils.EtherToWei(uint256.NewInt(1)),
		})
	}

	return nil
}

// clamp replaces the min and max builtins, which the plugin interpreter does not have.
func clamp(value, low, high uint64) uint64 {
	if value < low {
		return low
	}

	if value > high {
		return high
	}

	return value
}

func (s *Scenario) parseOptions() error {
	if s.options.TotalCount == 0 && s.options.Throughput == 0 {
		return fmt.Errorf("neither total count nor throughput limit set, must define at least one of them (see --help for list of all flags)")
	}

	if s.options.BatchSize == 0 || s.options.KeyCount == 0 {
		return fmt.Errorf("batch size and key count must be at least 1")
	}

	address := s.options.ContractAddress

	switch s.options.Role {
	case roleValidator:
		if address == "" {
			address = validatorContract
		}
	case roleBuilder:
		if address == "" {
			address = builderContract
		}
	default:
		return fmt.Errorf("unknown role %q (use %s or %s)", s.options.Role, roleValidator, roleBuilder)
	}

	if !common.IsHexAddress(address) {
		return fmt.Errorf("invalid contract address %q", address)
	}

	s.contract = common.HexToAddress(address)

	var err error
	if s.kinds, err = parseKinds(s.options.Kinds); err != nil {
		return err
	}

	if s.options.Role == roleBuilder {
		for _, kind := range s.kinds {
			if kind == KindConsolidation {
				return fmt.Errorf("the builder contract takes no consolidations")
			}
		}
	}

	if s.pubkeys, err = parsePubkeys(s.options.Pubkeys); err != nil {
		return err
	}

	return nil
}

// Run sends requests until the count, the timeout or the context ends it.
func (s *Scenario) Run(ctx context.Context) error {
	s.logger.Infof("starting scenario: %s", ScenarioName)
	defer s.logger.Infof("scenario %s finished.", ScenarioName)

	var timeout time.Duration
	if s.options.Timeout != "" {
		var err error
		if timeout, err = time.ParseDuration(s.options.Timeout); err != nil {
			return fmt.Errorf("invalid timeout value: %w", err)
		}
	}

	if err := s.queryFee(ctx); err != nil {
		return err
	}

	if err := s.generateRegistrations(ctx); err != nil {
		return err
	}

	if s.options.BatchSize > 1 {
		if err := s.deployBatcher(ctx); err != nil {
			return err
		}
	}

	maxPending := s.options.MaxPending
	if maxPending == 0 {
		maxPending = s.options.Throughput * 10
		if limit := s.walletPool.GetConfiguredWalletCount() * 10; maxPending == 0 || maxPending > limit {
			maxPending = limit
		}
	}

	err := scenario.RunTransactionScenario(ctx, scenario.TransactionScenarioOptions{
		TotalCount: s.options.TotalCount,
		Throughput: s.options.Throughput,
		MaxPending: maxPending,
		Timeout:    timeout,
		WalletPool: s.walletPool,
		Logger:     s.logger,
		ProcessNextTxFn: func(ctx context.Context, params *scenario.ProcessNextTxParams) error {
			receiptChan, tx, client, wallet, err := s.sendTx(ctx, params.TxIdx)

			logger := s.logger
			if client != nil {
				logger = logger.WithField("rpc", client.GetName())
			}
			if tx != nil {
				logger = logger.WithField("nonce", tx.Nonce())
			}
			if wallet != nil {
				logger = logger.WithField("wallet", s.walletPool.GetWalletName(wallet.GetAddress()))
			}

			params.NotifySubmitted()
			params.OrderedLogCb(func() {
				if err != nil {
					logger.Warnf("could not send transaction: %v", err)
				} else if s.options.LogTxs {
					logger.Infof("sent tx #%6d: %v", params.TxIdx+1, tx.Hash().String())
				} else {
					logger.Debugf("sent tx #%6d: %v", params.TxIdx+1, tx.Hash().String())
				}
			})

			if err != nil {
				return err
			}

			_, err = receiptChan.Wait(ctx)

			return err
		},
	})

	s.logger.Infof("the contract queued %d requests and rejected %d", s.accepted.Load(), s.rejected.Load())

	return err
}

// queryFee reads the fee from the contract, which also shows that it is deployed and open.
func (s *Scenario) queryFee(ctx context.Context) error {
	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, 0),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	if client == nil {
		return scenario.ErrNoClients
	}

	result, err := client.CallContract(ctx, ethereum.CallMsg{To: &s.contract}, nil)
	if err != nil {
		return fmt.Errorf("could not read the fee of registration contract %s: %w", s.contract.Hex(), err)
	}

	if len(result) != 32 {
		return fmt.Errorf("no registration contract at %s", s.contract.Hex())
	}

	s.fee = new(uint256.Int).SetBytes(result)
	s.logger.Infof("sending %s requests to %s, fee %s wei", s.options.Role, s.contract.Hex(), s.fee.Dec())

	return nil
}

// generateRegistrations signs the proofs of possession up front, since each one takes a
// noticeable amount of CPU time.
func (s *Scenario) generateRegistrations(ctx context.Context) error {
	needed := false

	for _, kind := range s.kinds {
		if kind != KindConsolidation {
			needed = true
		}
	}

	if !needed {
		return nil
	}

	start := time.Now()
	chainID := new(big.Int).Set(s.walletPool.GetChainId())
	s.registrations = make([]*registration, s.options.KeyCount)
	errs := make([]error, s.options.KeyCount)

	var next atomic.Uint64
	var wg sync.WaitGroup

	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for ctx.Err() == nil {
				idx := next.Add(1) - 1
				if idx >= s.options.KeyCount {
					return
				}

				pubkey, err := s.blsPubkey(idx)
				if err == nil {
					s.registrations[idx], err = newRegistration(chainID, pubkey)
				}

				errs[idx] = err
			}
		}()
	}

	wg.Wait()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	for _, err := range errs {
		if err != nil {
			return fmt.Errorf("could not generate a registration: %w", err)
		}
	}

	s.logger.Infof("generated %d leanXMSS registrations in %v", s.options.KeyCount, time.Since(start).Round(time.Millisecond))

	return nil
}

func (s *Scenario) blsPubkey(idx uint64) ([]byte, error) {
	if len(s.pubkeys) == 0 {
		return randomBlsPubkey()
	}

	return s.pubkeys[idx%uint64(len(s.pubkeys))], nil
}

func (s *Scenario) deployBatcher(ctx context.Context) error {
	initcode, err := batcherInitcode()
	if err != nil {
		return err
	}

	wallet := s.walletPool.GetWellKnownWallet("deployer")
	if wallet == nil {
		return scenario.ErrNoWallet
	}

	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, 0),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	if client == nil {
		return scenario.ErrNoClients
	}

	feeCap, tipCap, err := s.suggestedFees(client)
	if err != nil {
		return err
	}

	txData, err := txbuilder.DynFeeTx(&txbuilder.TxMetadata{
		GasFeeCap: feeCap,
		GasTipCap: tipCap,
		Gas:       s.walletPool.EstimateDeployGas(ctx, client, wallet.GetAddress(), uint256.NewInt(0), initcode),
		Value:     uint256.NewInt(0),
		Data:      initcode,
	})
	if err != nil {
		return err
	}

	tx, err := wallet.BuildDynamicFeeTx(txData)
	if err != nil {
		return err
	}

	receipt, err := s.walletPool.GetTxPool().SendAndAwaitTransaction(ctx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: true,
	})
	if err != nil {
		return fmt.Errorf("could not deploy the batch contract: %w", err)
	}

	if receipt == nil || receipt.Status != txtypes.ReceiptStatusSuccessful {
		return fmt.Errorf("could not deploy the batch contract: deployment failed")
	}

	s.batcher = receipt.ContractAddress
	s.logger.Infof("deployed batch contract at %s", s.batcher.Hex())

	return nil
}

func (s *Scenario) suggestedFees(client *spamoor.Client) (*uint256.Int, *uint256.Int, error) {
	baseFeeWei, tipFeeWei := spamoor.ResolveFees(s.options.BaseFee, s.options.TipFee, s.options.BaseFeeWei, s.options.TipFeeWei)

	feeCap, tipCap, err := s.walletPool.GetSuggestedFees(client, baseFeeWei, tipFeeWei)
	if err != nil {
		return nil, nil, err
	}

	return uint256.MustFromBig(feeCap), uint256.MustFromBig(tipCap), nil
}

// buildRequest returns the calldata of one request to the contract.
func (s *Scenario) buildRequest(kind string, idx uint64) ([]byte, error) {
	if kind == KindConsolidation {
		source, err := s.blsPubkey(idx)
		if err != nil {
			return nil, err
		}

		target, err := s.blsPubkey(idx + 1)
		if err != nil {
			return nil, err
		}

		return consolidationCalldata(source, target), nil
	}

	entry := s.registrations[idx%uint64(len(s.registrations))]

	return entry.calldata(s.options.Role == roleBuilder, s.options.SweepThreshold, kind == KindInvalidProof)
}

// buildCall returns the target, value and calldata of a transaction. All requests of a batch
// have the same kind.
func (s *Scenario) buildCall(kind string, txIdx uint64) (common.Address, *uint256.Int, []byte, error) {
	requests := make([][]byte, s.options.BatchSize)

	for i := range requests {
		request, err := s.buildRequest(kind, txIdx*s.options.BatchSize+uint64(i))
		if err != nil {
			return common.Address{}, nil, nil, err
		}

		requests[i] = request
	}

	if s.options.BatchSize == 1 {
		return s.contract, new(uint256.Int).Set(s.fee), requests[0], nil
	}

	value := new(uint256.Int).Mul(s.fee, uint256.NewInt(s.options.BatchSize))

	return s.batcher, value, batchCalldata(s.contract, s.fee, requests), nil
}

func (s *Scenario) sendTx(ctx context.Context, txIdx uint64) (scenario.ReceiptChan, *txtypes.Transaction, *spamoor.Client, *spamoor.Wallet, error) {
	client := s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientByIndex, int(txIdx)),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
	wallet := s.walletPool.GetWallet(spamoor.SelectWalletByIndex, int(txIdx))

	if client == nil {
		return nil, nil, client, wallet, scenario.ErrNoClients
	}

	if wallet == nil {
		return nil, nil, client, wallet, scenario.ErrNoWallet
	}

	if err := wallet.ResetNoncesIfNeeded(ctx, client); err != nil {
		return nil, nil, client, wallet, err
	}

	feeCap, tipCap, err := s.suggestedFees(client)
	if err != nil {
		return nil, nil, client, wallet, err
	}

	kind := s.kinds[txIdx%uint64(len(s.kinds))]

	target, value, data, err := s.buildCall(kind, txIdx)
	if err != nil {
		return nil, nil, client, wallet, err
	}

	gasLimit := s.options.GasLimit
	if gasLimit == 0 {
		gasLimit = gasPerRequest * s.options.BatchSize
	}

	txData, err := txbuilder.DynFeeTx(&txbuilder.TxMetadata{
		GasFeeCap: feeCap,
		GasTipCap: tipCap,
		Gas:       gasLimit,
		To:        &target,
		Value:     value,
		Data:      data,
	})
	if err != nil {
		return nil, nil, client, wallet, err
	}

	tx, err := wallet.BuildDynamicFeeTx(txData)
	if err != nil {
		return nil, nil, client, wallet, err
	}

	receiptChan := make(scenario.ReceiptChan, 1)
	err = s.walletPool.GetTxPool().SendTransaction(ctx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: s.options.Rebroadcast > 0,
		OnComplete: func(tx *txtypes.Transaction, receipt *txtypes.Receipt, err error) {
			receiptChan <- receipt
		},
		OnConfirm: func(tx *txtypes.Transaction, receipt *txtypes.Receipt) {
			s.countRequests(txIdx, kind, tx, receipt)
		},
		LogFn: spamoor.GetDefaultLogFn(s.logger, kind, fmt.Sprintf("%6d", txIdx+1), tx),
	})
	if err != nil {
		// mark nonce as skipped if tx was not sent
		wallet.MarkSkippedNonce(tx.Nonce())

		return nil, nil, client, wallet, err
	}

	return receiptChan, tx, client, wallet, nil
}

// countRequests counts the requests a transaction queued by the logs of the registration
// contract, which emits one per request it accepts.
func (s *Scenario) countRequests(txIdx uint64, kind string, tx *txtypes.Transaction, receipt *txtypes.Receipt) {
	if receipt == nil {
		return
	}

	queued := uint64(0)

	for _, entry := range receipt.Logs {
		if entry.Address == s.contract {
			queued++
		}
	}

	s.accepted.Add(queued)
	s.rejected.Add(s.options.BatchSize - queued)

	expected := s.options.BatchSize
	if kind == KindInvalidProof {
		expected = 0
	}

	message := fmt.Sprintf("tx %d (%s, %s) queued %d of %d requests, gas used: %d",
		txIdx+1, kind, tx.Hash().Hex(), queued, s.options.BatchSize, receipt.GasUsed)

	if queued != expected {
		s.logger.Warnf("%s, expected %d", message, expected)
	} else {
		s.logger.Debug(message)
	}
}
