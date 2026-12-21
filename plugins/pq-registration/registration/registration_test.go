package registration

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/utils"
)

var (
	testFee      = uint256.NewInt(500_000_000_000_000)
	testSender   = common.HexToAddress("0x00000000000000000000000000000000005e4de4")
	testVerifier = common.HexToAddress("0x0435CdB9d078c10dD7bf49838f916C1A260c8483")
	testBatcher  = common.HexToAddress("0x00000000000000000000000000000000000ba7c4")
)

// readCode reads contract code compiled by ethereum/sys-asm at 70787fc (sys-asm#63).
func readCode(t *testing.T, name string) []byte {
	t.Helper()

	content, err := os.ReadFile("testdata/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}

	code, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(content)), "0x"))
	if err != nil {
		t.Fatal(err)
	}

	return code
}

// newChain returns a state with the EIP-8483 contracts of ethereum/sys-asm at their addresses.
func newChain(t *testing.T) *runtime.Config {
	t.Helper()

	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}

	batcher, err := utils.CompileGeas(batcherSource)
	if err != nil {
		t.Fatal(err)
	}

	statedb.CreateAccount(testSender)
	statedb.SetBalance(testSender, uint256.NewInt(1_000_000_000_000_000_000), 0)
	statedb.SetCode(testVerifier, readCode(t, "verifier"), 0)
	statedb.SetCode(common.HexToAddress(validatorContract), readCode(t, "validator"), 0)
	statedb.SetCode(common.HexToAddress(builderContract), readCode(t, "builder"), 0)
	statedb.SetCode(testBatcher, batcher, 0)

	return &runtime.Config{State: statedb, Origin: testSender, GasLimit: 30_000_000, Value: big.NewInt(0)}
}

func newTestScenario(t *testing.T, change func(options *ScenarioOptions)) *Scenario {
	t.Helper()

	s := &Scenario{options: ScenarioDefaultOptions, fee: testFee, batcher: testBatcher}
	s.options.KeyCount = 2
	change(&s.options)

	if err := s.parseOptions(); err != nil {
		t.Fatal(err)
	}

	for i := uint64(0); i < s.options.KeyCount; i++ {
		pubkey, err := s.blsPubkey(i)
		if err != nil {
			t.Fatal(err)
		}

		entry, err := newRegistration(big.NewInt(1), pubkey)
		if err != nil {
			t.Fatal(err)
		}

		s.registrations = append(s.registrations, entry)
	}

	return s
}

// send runs a transaction of the scenario against the contracts and returns the records they
// logged.
func send(t *testing.T, s *Scenario, kind string) ([][]byte, error) {
	t.Helper()

	cfg := newChain(t)

	target, value, data, err := s.buildCall(kind, 0)
	if err != nil {
		t.Fatal(err)
	}

	cfg.Value = value.ToBig()
	_, _, err = runtime.Call(target, data, cfg)

	records := [][]byte{}
	for _, entry := range cfg.State.Logs() {
		records = append(records, entry.Data)
	}

	return records, err
}

func TestContractsAcceptValidRequests(t *testing.T) {
	validator := newTestScenario(t, func(options *ScenarioOptions) { options.SweepThreshold = 0x1234 })

	records, err := send(t, validator, KindValid)
	if err != nil || len(records) != 1 {
		t.Fatalf("validator registration: %d records, error %v", len(records), err)
	}

	entry := validator.registrations[0]
	prefix := append(append(testSender.Bytes(), entry.blsPubkey...), entry.xmssPubkey...)

	if record := records[0]; len(record) != 150 || !bytes.HasPrefix(record, prefix) || !bytes.HasSuffix(record, []byte{0x34, 0x12}) {
		t.Fatalf("unexpected validator record %x", record)
	}

	builder := newTestScenario(t, func(options *ScenarioOptions) { options.Role = roleBuilder })

	records, err = send(t, builder, KindValid)
	if err != nil || len(records) != 1 || len(records[0]) != 108 {
		t.Fatalf("builder registration: records %x, error %v", records, err)
	}

	records, err = send(t, validator, KindConsolidation)
	if err != nil || len(records) != 1 || len(records[0]) != 150 {
		t.Fatalf("consolidation: records %x, error %v", records, err)
	}
}

func TestContractsRejectInvalidProofs(t *testing.T) {
	for _, role := range []string{roleValidator, roleBuilder} {
		s := newTestScenario(t, func(options *ScenarioOptions) { options.Role = role })

		if records, err := send(t, s, KindInvalidProof); err == nil || len(records) != 0 {
			t.Errorf("%s contract accepted an invalid proof", role)
		}
	}
}

func TestBatcher(t *testing.T) {
	s := newTestScenario(t, func(options *ScenarioOptions) { options.BatchSize = 5 })

	for kind, want := range map[string]int{KindValid: 5, KindConsolidation: 5, KindInvalidProof: 0} {
		cfg := newChain(t)
		before := cfg.State.GetBalance(testSender).Clone()

		target, value, data, err := s.buildCall(kind, 0)
		if err != nil {
			t.Fatal(err)
		}

		cfg.Value = value.ToBig()
		if _, _, err := runtime.Call(target, data, cfg); err != nil {
			t.Fatalf("%s batch: %v", kind, err)
		}

		if got := len(cfg.State.Logs()); got != want {
			t.Errorf("%s batch queued %d requests, want %d", kind, got, want)
		}

		// Only the fees of accepted requests may leave the sender.
		spent := new(uint256.Int).Sub(before, cfg.State.GetBalance(testSender))
		if fees := new(uint256.Int).Mul(testFee, uint256.NewInt(uint64(want))); !spent.Eq(fees) {
			t.Errorf("%s batch cost %s wei, want %s", kind, spent.Dec(), fees.Dec())
		}
	}
}

func TestBatcherInitcode(t *testing.T) {
	initcode, err := batcherInitcode()
	if err != nil {
		t.Fatal(err)
	}

	runtimeCode, err := utils.CompileGeas(batcherSource)
	if err != nil {
		t.Fatal(err)
	}

	deployed, _, _, err := runtime.Create(initcode, newChain(t))
	if err != nil || !bytes.Equal(deployed, runtimeCode) {
		t.Fatalf("deployed %x, want %x (error %v)", deployed, runtimeCode, err)
	}
}

func TestParseOptions(t *testing.T) {
	kinds, err := parseKinds("valid:2, invalid-proof:0, consolidation")
	if err != nil || strings.Join(kinds, " ") != "valid valid consolidation" {
		t.Fatalf("kinds %v, error %v", kinds, err)
	}

	invalid := map[string]func(options *ScenarioOptions){
		"unknown kind":          func(options *ScenarioOptions) { options.Kinds = "other" },
		"no kinds":              func(options *ScenarioOptions) { options.Kinds = "valid:0" },
		"bad weight":            func(options *ScenarioOptions) { options.Kinds = "valid:x" },
		"unknown role":          func(options *ScenarioOptions) { options.Role = "other" },
		"builder consolidation": func(options *ScenarioOptions) { options.Role, options.Kinds = roleBuilder, KindConsolidation },
		"short pubkey":          func(options *ScenarioOptions) { options.Pubkeys = "0x1234" },
		"bad address":           func(options *ScenarioOptions) { options.ContractAddress = "0x1234" },
		"empty batch":           func(options *ScenarioOptions) { options.BatchSize = 0 },
		"no volume":             func(options *ScenarioOptions) { options.Throughput = 0 },
	}

	for name, change := range invalid {
		s := &Scenario{options: ScenarioDefaultOptions}
		change(&s.options)

		if err := s.parseOptions(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
