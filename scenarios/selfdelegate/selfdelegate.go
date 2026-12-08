package selfdelegate

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
	"github.com/ethpandaops/spamoor/utils"
)

type ScenarioOptions struct {
	TotalCount  uint64  `yaml:"total_count"`
	Throughput  uint64  `yaml:"throughput"`
	MaxPending  uint64  `yaml:"max_pending"`
	MaxWallets  uint64  `yaml:"max_wallets"`
	BaseFee     float64 `yaml:"base_fee"`
	TipFee      float64 `yaml:"tip_fee"`
	BaseFeeWei  string  `yaml:"base_fee_wei"`
	TipFeeWei   string  `yaml:"tip_fee_wei"`
	Timeout     string  `yaml:"timeout"`
	ClientGroup string  `yaml:"client_group"`
	LogTxs      bool    `yaml:"log_txs"`

	Cases      string `yaml:"cases"`
	Opcode     string `yaml:"opcode"`
	FundAmount uint64 `yaml:"fund_amount"`
}

type Scenario struct {
	options       ScenarioOptions
	opcode        byte
	timeout       time.Duration
	logger        *logrus.Entry
	walletPool    *spamoor.WalletPool
	cases         []caseFn
	caseNames     []string
	requiresFrame bool
	support       spamoor.FrameSupport

	delegateA             common.Address
	delegateB             common.Address
	ecrecoverProbe        common.Address
	pureEcrecoverVerifier common.Address
	pureIdentityVerifier  common.Address
	probeEOA              common.Address
	fixtureBlock          uint64

	casesRun     atomic.Uint64
	casesErrored atomic.Uint64
	checksPassed atomic.Uint64
	checksFailed atomic.Uint64
}

var ScenarioName = "selfdelegate"

var ScenarioDefaultOptions = ScenarioOptions{
	TotalCount: 0,
	Throughput: 2,
	MaxPending: 0,
	MaxWallets: 0,
	BaseFee:    20,
	TipFee:     2,
	Cases:      "all",
	Opcode:     fmt.Sprintf("0x%02x", DefaultSetSelfDelegateOpcode),
	FundAmount: 10_000_000,
}

var ScenarioDescriptor = scenario.Descriptor{
	Name:           ScenarioName,
	Description:    "Exercise EIP-7851 SETSELFDELEGATE and EIP-8151 ecRecover restrictions (including EIP-7702 bootstrap, ECDSA-disabled delegation, code-controlled delegate rotation, gas pricing, and EIP-8141 frame interactions)",
	DefaultOptions: ScenarioDefaultOptions,
	NewScenario:    newScenario,
}

func newScenario(logger logrus.FieldLogger) scenario.Scenario {
	return &Scenario{
		options: ScenarioDefaultOptions,
		opcode:  DefaultSetSelfDelegateOpcode,
		logger:  logger.WithField("scenario", ScenarioName),
	}
}

func (s *Scenario) Flags(flags *pflag.FlagSet) error {
	flags.Uint64VarP(&s.options.TotalCount, "count", "c", ScenarioDefaultOptions.TotalCount, "Total number of cases to run")
	flags.Uint64VarP(&s.options.Throughput, "throughput", "t", ScenarioDefaultOptions.Throughput, "Number of cases to start per slot")
	flags.Uint64Var(&s.options.MaxPending, "max-pending", ScenarioDefaultOptions.MaxPending, "Maximum number of cases in flight")
	flags.Uint64Var(&s.options.MaxWallets, "max-wallets", ScenarioDefaultOptions.MaxWallets, "Maximum number of child wallets to use")
	flags.Float64Var(&s.options.BaseFee, "basefee", ScenarioDefaultOptions.BaseFee, "Max fee per gas to use in transactions (in gwei)")
	flags.Float64Var(&s.options.TipFee, "tipfee", ScenarioDefaultOptions.TipFee, "Max tip per gas to use in transactions (in gwei)")
	flags.StringVar(&s.options.BaseFeeWei, "basefee-wei", ScenarioDefaultOptions.BaseFeeWei, "Max fee per gas in wei (overrides --basefee)")
	flags.StringVar(&s.options.TipFeeWei, "tipfee-wei", ScenarioDefaultOptions.TipFeeWei, "Max tip per gas in wei (overrides --tipfee)")
	flags.StringVar(&s.options.Timeout, "timeout", ScenarioDefaultOptions.Timeout, "Timeout for the scenario (e.g. '1h', '30m')")
	flags.StringVar(&s.options.ClientGroup, "client-group", ScenarioDefaultOptions.ClientGroup, "Client group to use for sending transactions")
	flags.BoolVar(&s.options.LogTxs, "log-txs", ScenarioDefaultOptions.LogTxs, "Log every case result")
	flags.StringVar(&s.options.Cases, "cases", ScenarioDefaultOptions.Cases, "Comma-separated cases to run ("+strings.Join(allCaseNames(), ", ")+"), or 'all' (frame-rotate and pure-ecrecover-halt require EIP-8141)")
	flags.StringVar(&s.options.Opcode, "opcode", ScenarioDefaultOptions.Opcode, "SETSELFDELEGATE opcode byte (hex or decimal; provisional default 0xa7)")
	flags.Uint64Var(&s.options.FundAmount, "fund-amount", ScenarioDefaultOptions.FundAmount, "Amount in gwei funded to each test EOA for self-signed and frame transactions (swept back on completion)")

	return nil
}

func (s *Scenario) Init(options *scenario.Options) error {
	s.walletPool = options.WalletPool

	if options.Config != "" {
		if err := scenario.ParseAndValidateConfig(&ScenarioDescriptor, options.Config, &s.options, s.logger); err != nil {
			return err
		}
	}

	opcode, err := parseOpcodeByte(s.options.Opcode)
	if err != nil {
		return err
	}

	s.opcode = opcode

	if s.options.Timeout != "" {
		timeout, err := time.ParseDuration(s.options.Timeout)
		if err != nil {
			return fmt.Errorf("invalid timeout value: %w", err)
		}

		s.timeout = timeout
	}

	if s.options.TotalCount == 0 && s.options.Throughput == 0 {
		return fmt.Errorf("neither total count nor throughput limit set, must define at least one of them (see --help for list of all flags)")
	}

	cases, names, requiresFrame, err := selectCases(s, s.options.Cases)
	if err != nil {
		return err
	}

	s.cases = cases
	s.caseNames = names
	s.requiresFrame = requiresFrame

	if s.walletPool != nil {
		if s.options.MaxWallets > 0 {
			s.walletPool.SetWalletCount(s.options.MaxWallets)
		} else {
			s.walletPool.SetWalletCount(max(10, min(s.options.Throughput*10, 200)))
		}

		s.walletPool.AddWellKnownWallet(&spamoor.WellKnownWalletConfig{
			Name:          "selfdelegate-deployer",
			RefillAmount:  utils.EtherToWei(uint256.NewInt(5)),
			RefillBalance: utils.EtherToWei(uint256.NewInt(2)),
		})
	}

	return nil
}

func (s *Scenario) Run(ctx context.Context) error {
	s.logger.Infof("starting scenario: %s (opcode: 0x%02x, cases: %s)", ScenarioName, s.opcode, strings.Join(s.caseNames, ", "))
	defer s.logger.Infof("scenario %s finished.", ScenarioName)

	if s.requiresFrame {
		support, err := s.walletPool.GetTxPool().AwaitFrameSupport(ctx, s.logger)
		if err != nil {
			return err
		}

		s.support = support
	}

	if err := s.deployFixtures(ctx); err != nil {
		return err
	}

	if err := s.awaitActivation(ctx); err != nil {
		return err
	}

	if err := s.checkPreconditions(ctx); err != nil {
		return err
	}

	maxPending := s.options.MaxPending
	if maxPending == 0 {
		maxPending = max(s.options.Throughput*4, 4)
	}

	defer s.logSummary()

	return scenario.RunTransactionScenario(ctx, scenario.TransactionScenarioOptions{
		TotalCount: s.options.TotalCount,
		Throughput: s.options.Throughput,
		MaxPending: maxPending,
		Timeout:    s.timeout,
		WalletPool: s.walletPool,
		Logger:     s.logger,
		ProcessNextTxFn: func(ctx context.Context, params *scenario.ProcessNextTxParams) error {
			idx := params.TxIdx % uint64(len(s.cases))
			name := s.caseNames[idx]
			run := s.newCaseRun(name, params.TxIdx)

			params.NotifySubmitted()

			caseErr := s.cases[idx](ctx, run)
			canceled := caseErr != nil && ctx.Err() != nil

			if caseErr != nil && !canceled {
				s.casesErrored.Add(1)
			}

			params.OrderedLogCb(func() {
				switch {
				case canceled:
					run.logger.Debugf("case %s stopped on shutdown: %v", name, caseErr)
				case caseErr != nil:
					run.logger.Warnf("case %s did not complete: %v", name, caseErr)
				case run.failed > 0:
					run.logger.Warnf("case %s: %d of %d checks failed", name, run.failed, run.failed+run.passed)
				case s.options.LogTxs:
					run.logger.Infof("case %s: %d checks passed", name, run.passed)
				default:
					run.logger.Debugf("case %s: %d checks passed", name, run.passed)
				}
			})

			if !canceled {
				if n := s.casesRun.Add(1); n%50 == 0 {
					s.logSummary()
				}
			}

			return nil
		},
	})
}

func (s *Scenario) logSummary() {
	s.logger.Infof("selfdelegate checks: %d cases (%d did not complete), %d checks passed, %d failed",
		s.casesRun.Load(), s.casesErrored.Load(), s.checksPassed.Load(), s.checksFailed.Load())
}

func (s *Scenario) client() *spamoor.Client {
	return s.walletPool.GetClient(
		spamoor.WithClientSelectionMode(spamoor.SelectClientRandom),
		spamoor.WithClientGroup(s.options.ClientGroup),
	)
}

type fixtureSpec struct {
	name    string
	code    []byte
	address *common.Address
}

func (s *Scenario) deployFixtures(ctx context.Context) error {
	deployer := s.walletPool.GetWellKnownWallet("selfdelegate-deployer")
	if deployer == nil {
		return fmt.Errorf("deployer wallet not found")
	}

	client := s.client()
	if client == nil {
		return scenario.ErrNoClients
	}

	delegateACode, err := delegateInitCode(s.opcode, delegateTagA)
	if err != nil {
		return err
	}

	delegateBCode, err := delegateInitCode(s.opcode, delegateTagB)
	if err != nil {
		return err
	}

	ecrecoverCode, err := ecrecoverProbeInitCode()
	if err != nil {
		return err
	}

	fixtures := []fixtureSpec{
		{"delegateA", delegateACode, &s.delegateA},
		{"delegateB", delegateBCode, &s.delegateB},
		{"ecrecoverProbe", ecrecoverCode, &s.ecrecoverProbe},
	}

	if s.requiresFrame {
		pureEcrecoverCode, err := purePrecompileVerifierInitCode(0x01)
		if err != nil {
			return err
		}

		pureIdentityCode, err := purePrecompileVerifierInitCode(0x04)
		if err != nil {
			return err
		}

		fixtures = append(fixtures,
			fixtureSpec{"pureEcrecoverVerifier", pureEcrecoverCode, &s.pureEcrecoverVerifier},
			fixtureSpec{"pureIdentityVerifier", pureIdentityCode, &s.pureIdentityVerifier},
		)
	}

	var lastBlock uint64

	for _, fixture := range fixtures {
		receipt, err := s.send(ctx, client, deployer, nil, nil, fixture.code, nil)
		if err != nil {
			return fmt.Errorf("deploying %s: %w", fixture.name, err)
		}

		*fixture.address = receipt.ContractAddress
		lastBlock = receipt.BlockNumber.Uint64()
	}

	// Bootstrap a dedicated EIP-7702 probe EOA delegated to delegateA so awaitActivation
	// and read-only precondition checks can probe SETSELFDELEGATE via eth_call without
	// mutating on-chain state.
	probeKey, err := crypto.GenerateKey()
	if err != nil {
		return fmt.Errorf("generating probe key: %w", err)
	}

	s.probeEOA = crypto.PubkeyToAddress(probeKey.PublicKey)

	auth, err := s.signAuth(probeKey, s.delegateA, 0)
	if err != nil {
		return fmt.Errorf("signing probe authorization: %w", err)
	}

	receipt, err := s.send(ctx, client, deployer, &s.probeEOA, nil, nil, []txtypes.SetCodeAuthorization{auth})
	if err != nil {
		return fmt.Errorf("delegating probe EOA: %w", err)
	}

	if bn := receipt.BlockNumber.Uint64(); bn > lastBlock {
		lastBlock = bn
	}

	s.fixtureBlock = lastBlock

	if s.requiresFrame {
		s.logger.Infof("fixtures: delegateA %s, delegateB %s, ecrecoverProbe %s, pureEcrecoverVerifier %s, pureIdentityVerifier %s, probeEOA %s (opcode 0x%02x)",
			s.delegateA, s.delegateB, s.ecrecoverProbe, s.pureEcrecoverVerifier, s.pureIdentityVerifier, s.probeEOA, s.opcode)
	} else {
		s.logger.Infof("fixtures: delegateA %s, delegateB %s, ecrecoverProbe %s, probeEOA %s (opcode 0x%02x)",
			s.delegateA, s.delegateB, s.ecrecoverProbe, s.probeEOA, s.opcode)
	}

	return nil
}

func (s *Scenario) awaitActivation(ctx context.Context) error {
	waiting := false

	for {
		client := s.client()
		if client == nil {
			return scenario.ErrNoClients
		}

		out, err := s.call(ctx, client, s.probeEOA, setSelfDelegateReturnCalldata(s.delegateB))
		if err == nil && word(out) == 1 && s.awaitBlock(ctx, client, s.fixtureBlock) == nil {
			if waiting {
				s.logger.Infof("SETSELFDELEGATE (0x%02x) is active", s.opcode)
			}

			return nil
		}

		if !waiting {
			waiting = true
			s.logger.Warnf("SETSELFDELEGATE (0x%02x) is not active yet, waiting for the fork", s.opcode)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(12 * time.Second):
		}
	}
}
