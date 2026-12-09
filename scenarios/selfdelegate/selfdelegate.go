package selfdelegate

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/scenarios/frametx"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
	"github.com/ethpandaops/spamoor/utils"
)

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

	Cases      string `yaml:"cases"`
	Opcode     string `yaml:"opcode"`
	Envelope   string `yaml:"envelope"`
	FundAmount uint64 `yaml:"fund_amount"`
}

type Scenario struct {
	options       ScenarioOptions
	opcode        byte
	timeout       time.Duration
	logger        *logrus.Entry
	walletPool    *spamoor.WalletPool
	walletSlots   []chan struct{}
	cases         []caseFn
	caseNames     []string
	requiresFrame bool
	extensions    txtypes.FrameExtensions
	autoDetect    bool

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
	TotalCount:  0,
	Throughput:  2,
	MaxPending:  0,
	MaxWallets:  0,
	Rebroadcast: 1,
	BaseFee:     20,
	TipFee:      2,
	Cases:       "all",
	Opcode:      fmt.Sprintf("0x%02x", DefaultSetSelfDelegateOpcode),
	Envelope:    "auto",
	FundAmount:  10_000_000,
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
	flags.Uint64Var(&s.options.Rebroadcast, "rebroadcast", ScenarioDefaultOptions.Rebroadcast, "Enable reliable rebroadcast system")
	flags.Float64Var(&s.options.BaseFee, "basefee", ScenarioDefaultOptions.BaseFee, "Max fee per gas to use in transactions (in gwei)")
	flags.Float64Var(&s.options.TipFee, "tipfee", ScenarioDefaultOptions.TipFee, "Max tip per gas to use in transactions (in gwei)")
	flags.StringVar(&s.options.BaseFeeWei, "basefee-wei", ScenarioDefaultOptions.BaseFeeWei, "Max fee per gas in wei (overrides --basefee)")
	flags.StringVar(&s.options.TipFeeWei, "tipfee-wei", ScenarioDefaultOptions.TipFeeWei, "Max tip per gas in wei (overrides --tipfee)")
	flags.StringVar(&s.options.Timeout, "timeout", ScenarioDefaultOptions.Timeout, "Timeout for the scenario (e.g. '1h', '30m')")
	flags.StringVar(&s.options.ClientGroup, "client-group", ScenarioDefaultOptions.ClientGroup, "Client group to use for sending transactions")
	flags.BoolVar(&s.options.LogTxs, "log-txs", ScenarioDefaultOptions.LogTxs, "Log every case result")
	flags.StringVar(&s.options.Cases, "cases", ScenarioDefaultOptions.Cases, "Comma-separated cases to run ("+strings.Join(allCaseNames(), ", ")+"), or 'all' (frame-rotate and pure-ecrecover-halt require EIP-8141)")
	flags.StringVar(&s.options.Opcode, "opcode", ScenarioDefaultOptions.Opcode, "SETSELFDELEGATE opcode byte (hex or decimal; provisional default 0xa7)")
	flags.StringVar(&s.options.Envelope, "envelope", ScenarioDefaultOptions.Envelope, "Envelope shape to encode for frame cases: auto, full, keyed or base, as in the frametx scenario")
	flags.Uint64Var(&s.options.FundAmount, "fund-amount", ScenarioDefaultOptions.FundAmount, "Amount in gwei funded to each test EOA for self-signed and frame transactions (swept back on completion)")

	return nil
}

// walletRefillAmounts computes child wallet refill amount and balance threshold scaled to
// fundAmountGwei so large --fund-amount values never starve child wallets before sweeps return ETH.
func walletRefillAmounts(fundAmountGwei uint64) (refillAmount, refillBalance *uint256.Int) {
	fundWei := new(big.Int).Mul(new(big.Int).SetUint64(fundAmountGwei), big.NewInt(1e9))
	oneEth := utils.EtherToWei(uint256.NewInt(1)).ToBig()
	twoEth := utils.EtherToWei(uint256.NewInt(2)).ToBig()
	fiveEth := utils.EtherToWei(uint256.NewInt(5)).ToBig()

	refill := new(big.Int).Mul(fundWei, big.NewInt(4))
	refill.Add(refill, twoEth)
	if refill.Cmp(fiveEth) < 0 {
		refill = fiveEth
	}

	threshold := new(big.Int).Mul(fundWei, big.NewInt(2))
	threshold.Add(threshold, oneEth)

	return uint256.MustFromBig(refill), uint256.MustFromBig(threshold)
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

	if s.extensions, s.autoDetect, err = frametx.ParseEnvelope(s.options.Envelope); err != nil {
		return err
	}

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
		switch {
		case s.options.MaxWallets > 0:
			s.walletPool.SetWalletCount(s.options.MaxWallets)
		case s.options.TotalCount > 0:
			s.walletPool.SetWalletCount(min(max(s.options.TotalCount/10, 4), 200))
		default:
			s.walletPool.SetWalletCount(min(max(s.options.Throughput*3, 4), 200))
		}

		refillAmount, refillBalance := walletRefillAmounts(s.options.FundAmount)
		s.walletPool.SetRefillAmount(refillAmount)
		s.walletPool.SetRefillBalance(refillBalance)

		s.walletPool.AddWellKnownWallet(&spamoor.WellKnownWalletConfig{
			Name:          "selfdelegate-deployer",
			RefillAmount:  utils.EtherToWei(uint256.NewInt(5)),
			RefillBalance: utils.EtherToWei(uint256.NewInt(2)),
		})
	}

	return nil
}

// checkFrameTxSupport verifies the chain supports Amsterdam (EIP-8037) gas accounting and
// EIP-8141 frame transactions, and resolves the active frame envelope.
func (s *Scenario) checkFrameTxSupport(ctx context.Context) error {
	var txpool *spamoor.TxPool
	if s.walletPool != nil {
		txpool = s.walletPool.GetTxPool()
	}

	if txpool == nil {
		return fmt.Errorf("the scenario has no transaction pool")
	}

	if !txpool.IsAmsterdam() {
		return fmt.Errorf("frame transactions need the Amsterdam (EIP-8037) gas model, but --pre-amsterdam-fee-model is set")
	}

	support, err := txpool.AwaitFrameSupport(ctx, s.logger)
	if err != nil {
		return err
	}

	if !s.autoDetect {
		s.logger.Infof("using pinned frame transaction envelope: %s", s.extensions)

		return nil
	}

	s.extensions = support.Extensions
	s.logger.Infof("detected frame transaction envelope: %s", support.Extensions)

	return nil
}

func (s *Scenario) Run(ctx context.Context) error {
	s.logger.Infof("starting scenario: %s (opcode: 0x%02x, cases: %s)", ScenarioName, s.opcode, strings.Join(s.caseNames, ", "))
	defer s.logger.Infof("scenario %s finished.", ScenarioName)

	if s.requiresFrame {
		if err := s.checkFrameTxSupport(ctx); err != nil {
			return err
		}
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

	// Serialize access to each child wallet so concurrent cases never build overlapping
	// transactions from the same wallet across different RPC clients.
	s.walletSlots = make([]chan struct{}, s.walletPool.GetWalletCount())
	for i := range s.walletSlots {
		s.walletSlots[i] = make(chan struct{}, 1)
	}

	maxPending := s.options.MaxPending
	if maxPending == 0 {
		maxPending = max(s.options.Throughput*4, 4)
		if walletCount := uint64(len(s.walletSlots)); walletCount > 0 && maxPending > walletCount {
			maxPending = walletCount
		}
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
			release, err := s.acquireWallet(ctx, params.TxIdx)
			if err != nil {
				return err
			}
			defer release()

			idx := params.TxIdx % uint64(len(s.cases))
			name := s.caseNames[idx]
			run := s.newCaseRun(name, params.TxIdx)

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
			params.NotifySubmitted()

			if !canceled {
				if n := s.casesRun.Add(1); n%50 == 0 {
					s.logSummary()
				}
			}

			if errors.Is(caseErr, scenario.ErrNoClients) {
				return scenario.ErrNoClients
			}

			return caseErr
		},
	})
}

func (s *Scenario) acquireWallet(ctx context.Context, txIdx uint64) (func(), error) {
	if len(s.walletSlots) == 0 {
		return nil, scenario.ErrNoWallet
	}

	slot := s.walletSlots[txIdx%uint64(len(s.walletSlots))]
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scenario) slotDuration() time.Duration {
	if s.walletPool != nil {
		if txpool := s.walletPool.GetTxPool(); txpool != nil {
			if d := txpool.GetSlotDuration(); d > 0 {
				return d
			}
		}
	}

	return 12 * time.Second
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

// fixtureSalt returns the deterministic CREATE2 salt for a named fixture contract.
func fixtureSalt(name string) [32]byte {
	return sha256.Sum256([]byte("selfdelegate/" + name + "/v1"))
}

// deriveProbeKey deterministically derives the read-only EIP-7702 probe EOA key from the
// deployer private key and delegateA address so daemon restarts reuse the existing probe EOA.
func deriveProbeKey(deployer *spamoor.Wallet, delegateA common.Address) (*ecdsa.PrivateKey, error) {
	h := sha256.New()
	h.Write([]byte("selfdelegate/probe-eoa/v1"))
	h.Write(crypto.FromECDSA(deployer.GetPrivateKey()))
	h.Write(delegateA.Bytes())

	return crypto.ToECDSA(h.Sum(nil))
}

func (s *Scenario) deployFixtures(ctx context.Context) error {
	deployer := s.walletPool.GetWellKnownWallet("selfdelegate-deployer")
	if deployer == nil {
		return scenario.ErrNoWallet
	}

	client := s.client()
	if client == nil {
		return scenario.ErrNoClients
	}

	if err := deployer.ResetNoncesIfNeeded(ctx, client); err != nil {
		return fmt.Errorf("resetting deployer nonces: %w", err)
	}

	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return fmt.Errorf("getting deployer fees: %w", err)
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

	factory := s.walletPool.GetDeploymentFactory()
	txpool := s.walletPool.GetTxPool()

	for _, fixture := range fixtures {
		salt := fixtureSalt(fixture.name)

		addr, tx, err := factory.GetContractDeployment(ctx, fixture.code, salt, client, deployer, feeCap.ToBig(), tipCap.ToBig(), false)
		if err != nil {
			return fmt.Errorf("prepare %s deployment: %w", fixture.name, err)
		}

		if tx == nil {
			s.logger.Infof("using existing %s at %s", fixture.name, addr.Hex())
			*fixture.address = addr

			continue
		}

		receipt, err := txpool.SendAndAwaitTransaction(ctx, deployer, tx, &spamoor.SendTransactionOptions{
			Client:      client,
			ClientGroup: s.options.ClientGroup,
			Rebroadcast: s.options.Rebroadcast > 0,
		})
		if err != nil {
			deployer.MarkSkippedNonce(tx.Nonce())

			return fmt.Errorf("deploying %s: %w", fixture.name, err)
		}

		if receipt == nil || receipt.Status != txtypes.ReceiptStatusSuccessful {
			return fmt.Errorf("deploying %s reverted (tx %s)", fixture.name, tx.Hash().Hex())
		}

		*fixture.address = addr
		if bn := receipt.BlockNumber.Uint64(); bn > lastBlock {
			lastBlock = bn
		}

		s.logger.Infof("deployed %s at %s", fixture.name, addr.Hex())
	}

	// Bootstrap (or reuse) a deterministic EIP-7702 probe EOA delegated to delegateA so
	// awaitActivation and read-only precondition checks can probe SETSELFDELEGATE via
	// eth_call without mutating on-chain state.
	probeKey, err := deriveProbeKey(deployer, s.delegateA)
	if err != nil {
		return fmt.Errorf("deriving probe key: %w", err)
	}

	s.probeEOA = crypto.PubkeyToAddress(probeKey.PublicKey)

	wantProbeCode := delegationIndicator(ecdsaEnabledPrefix, s.delegateA)
	if existingCode, codeErr := client.GetCodeAt(ctx, s.probeEOA); codeErr == nil && bytes.Equal(existingCode, wantProbeCode) {
		s.logger.Infof("using existing probeEOA at %s", s.probeEOA.Hex())
	} else {
		probeNonce, err := client.GetNonceAt(ctx, s.probeEOA, nil)
		if err != nil {
			return fmt.Errorf("reading probe EOA nonce: %w", err)
		}

		auth, err := s.signAuth(probeKey, s.delegateA, probeNonce)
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
		case <-time.After(s.slotDuration()):
		}
	}
}
