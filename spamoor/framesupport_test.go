package spamoor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/ethpandaops/spamoor/txtypes"
)

// rpcTestError implements rpc.Error so in-process RPC servers return exact JSON-RPC
// error codes and messages matching live execution clients.
type rpcTestError struct {
	code int
	msg  string
}

func (e rpcTestError) Error() string  { return e.msg }
func (e rpcTestError) ErrorCode() int { return e.code }

// frameSupportNode serves eth_getCode, eth_getTransactionCount, eth_chainId, and
// eth_sendRawTransaction for a mutable set of deployed predeploy addresses.
type frameSupportNode struct {
	mu               sync.Mutex
	deployed         map[common.Address]bool
	queries          map[common.Address]int
	chainID          uint64
	chainIDQueries   int
	rawTxQueries     int
	sendRawTxHandler func(raw []byte, decoded *txtypes.FrameTx, txHash common.Hash) error
}

func newFrameSupportNode() *frameSupportNode {
	return &frameSupportNode{
		deployed: map[common.Address]bool{},
		queries:  map[common.Address]int{},
		chainID:  0x301824,
	}
}

func (n *frameSupportNode) deploy(addr common.Address) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.deployed[addr] = true
}

func (n *frameSupportNode) setSendRawTxHandler(fn func(raw []byte, decoded *txtypes.FrameTx, txHash common.Hash) error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sendRawTxHandler = fn
}

func (n *frameSupportNode) queryCount(addr common.Address) int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.queries[addr]
}

func (n *frameSupportNode) rawTxCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.rawTxQueries
}

func (n *frameSupportNode) chainIDCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.chainIDQueries
}

func (n *frameSupportNode) GetCode(addr common.Address, _ string) (hexutil.Bytes, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.queries[addr]++
	if n.deployed[addr] {
		return hexutil.Bytes{0x60, 0x00, 0x60, 0x00, 0xfd}, nil
	}

	return hexutil.Bytes{}, nil
}

func (n *frameSupportNode) GetTransactionCount(_ common.Address, _ string) (hexutil.Uint64, error) {
	return 0, nil
}

func (n *frameSupportNode) ChainId() (hexutil.Uint64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.chainIDQueries++

	return hexutil.Uint64(n.chainID), nil
}

func (n *frameSupportNode) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	n.mu.Lock()
	n.rawTxQueries++
	handler := n.sendRawTxHandler
	n.mu.Unlock()

	tx, err := txtypes.DecodeTx(raw)
	if err != nil {
		return common.Hash{}, rpcTestError{code: -32602, msg: fmt.Sprintf("failed to decode signed transaction: %v", err)}
	}

	ftx, ok := tx.Inner().(*txtypes.FrameTx)
	if !ok {
		return common.Hash{}, rpcTestError{code: -32000, msg: "expected frame transaction"}
	}

	if handler != nil {
		if err := handler(raw, ftx, tx.Hash()); err != nil {
			return common.Hash{}, err
		}

		return tx.Hash(), nil
	}

	// Default mock behavior: EIP-8141 + EIP-8250 active, rejecting unfunded sender on validation prefix.
	return common.Hash{}, rpcTestError{code: -32000, msg: "EIP-8141 public mempool policy: validation prefix execution failed"}
}

func newFrameSupportTestHarness(t *testing.T, node *frameSupportNode) (*TxPool, *Client, func()) {
	t.Helper()

	server := rpc.NewServer()
	if err := server.RegisterName("eth", node); err != nil {
		server.Stop()
		t.Fatal(err)
	}

	client := testClient("node", 0, ClientTypeClient)
	client.rpcClient = rpc.DialInProc(server)

	ctx := context.Background()
	pool := newTrackingTestPool(ctx)
	pool.options.ClientPool.goodClients = []*Client{client}

	cleanup := func() {
		client.rpcClient.Close()
		server.Stop()
	}

	return pool, client, cleanup
}

// TestFrameSupportPartialDeployReprobesMissingExtensions checks that seeing
// EXPIRY_VERIFIER alone does not freeze the cache: NONCE_MANAGER and
// RECENT_ROOT_ADDRESS deployed later are picked up on subsequent probes, and once all
// three are observed the result is cached permanently without further RPC traffic.
func TestFrameSupportPartialDeployReprobesMissingExtensions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newFrameSupportNode()
		pool, _, cleanup := newFrameSupportTestHarness(t, node)
		defer cleanup()

		ctx := context.Background()

		// Step 1: nothing deployed yet.
		got, err := pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("initial probe failed: %v", err)
		}

		if got.Active || got.Extensions != 0 || got.RecentRoots {
			t.Fatalf("initial support = %+v, want all false/zero", got)
		}

		// Step 2: deploy EXPIRY_VERIFIER only.
		node.deploy(txtypes.ExpiryVerifier)

		// Within the retry interval, the cached negative result is returned.
		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("cached probe failed: %v", err)
		}

		if got.Active {
			t.Fatalf("expected cached inactive result inside retry interval, got %+v", got)
		}

		// After the retry interval, EXPIRY_VERIFIER is discovered; extensions are still empty.
		time.Sleep(frameSupportRetryInterval)

		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("partial deploy probe failed: %v", err)
		}

		if !got.Active || got.Extensions != 0 || got.RecentRoots {
			t.Fatalf("after EXPIRY_VERIFIER deploy: got %+v, want Active=true Extensions=0 RecentRoots=false", got)
		}

		if node.rawTxCount() != 0 {
			t.Fatalf("expected zero eth_sendRawTransaction calls when NONCE_MANAGER has no code, got %d", node.rawTxCount())
		}

		expiryQueriesAfterActive := node.queryCount(txtypes.ExpiryVerifier)

		// Step 3: deploy NONCE_MANAGER later (and node accepts EIP-8250 wire format).
		node.deploy(txtypes.NonceManager)
		time.Sleep(frameSupportRetryInterval)

		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("nonce manager re-probe failed: %v", err)
		}

		if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.RecentRoots {
			t.Fatalf("after NONCE_MANAGER deploy: got %+v, want Active=true Extensions=8141+8250 RecentRoots=false", got)
		}

		if gotCached := pool.GetFrameSupport(); gotCached != got {
			t.Fatalf("GetFrameSupport() = %+v, want %+v", gotCached, got)
		}

		if node.queryCount(txtypes.ExpiryVerifier) != expiryQueriesAfterActive {
			t.Fatalf("EXPIRY_VERIFIER was re-queried after already being detected")
		}

		nonceManagerQueriesAfterDetected := node.queryCount(txtypes.NonceManager)
		rawTxAfterDetected := node.rawTxCount()

		// Step 4: deploy RECENT_ROOT_ADDRESS last.
		node.deploy(txtypes.RecentRootAddress)
		time.Sleep(frameSupportRetryInterval)

		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("recent root re-probe failed: %v", err)
		}

		if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.RecentRoots {
			t.Fatalf("after RECENT_ROOT_ADDRESS deploy: got %+v, want all active", got)
		}

		if node.queryCount(txtypes.NonceManager) != nonceManagerQueriesAfterDetected || node.rawTxCount() != rawTxAfterDetected {
			t.Fatalf("NONCE_MANAGER was re-probed after already being detected")
		}

		// Step 5: once all three contracts are observed, cache is permanent even after retry interval.
		recentRootQueriesAfterComplete := node.queryCount(txtypes.RecentRootAddress)
		time.Sleep(2 * frameSupportRetryInterval)

		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("complete cached probe failed: %v", err)
		}

		if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.RecentRoots {
			t.Fatalf("complete cached support = %+v, want all active", got)
		}

		if node.queryCount(txtypes.ExpiryVerifier) != expiryQueriesAfterActive ||
			node.queryCount(txtypes.NonceManager) != nonceManagerQueriesAfterDetected ||
			node.queryCount(txtypes.RecentRootAddress) != recentRootQueriesAfterComplete ||
			node.rawTxCount() != rawTxAfterDetected {
			t.Fatalf("complete cache triggered unexpected RPC queries")
		}
	})
}

// TestFrameSupportNonceManagerAbsentSkipsBehavioralProbe checks the fast path: when
// NONCE_MANAGER has no code, FrameExtKeyedNonces is false with zero eth_chainId or
// eth_sendRawTransaction RPC calls.
func TestFrameSupportNonceManagerAbsentSkipsBehavioralProbe(t *testing.T) {
	node := newFrameSupportNode()
	node.deploy(txtypes.ExpiryVerifier)

	pool, _, cleanup := newFrameSupportTestHarness(t, node)
	defer cleanup()

	got, err := pool.GetFrameSupportWithInit(context.Background())
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}

	if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions.Has(txtypes.FrameExtKeyedNonces) {
		t.Fatalf("got %+v, want Active=true FrameExtKeyedNonces=false PendingExtensions=0", got)
	}

	if node.chainIDCount() != 0 || node.rawTxCount() != 0 {
		t.Fatalf("fast path made extra RPCs: chainID=%d rawTx=%d, want 0/0", node.chainIDCount(), node.rawTxCount())
	}
}

// TestFrameSupportGenesisNonceManagerRejectedByEL checks the Hegota genesis case:
// NONCE_MANAGER bytecode is present in state, but the EL does not enable EIP-8250
// keyed nonces (or has not activated EIP-8141 yet). Every client rejection pattern must
// report FrameExtKeyedNonces = false.
func TestFrameSupportGenesisNonceManagerRejectedByEL(t *testing.T) {
	cases := []struct {
		name      string
		legacyErr error
		keyedErr  error
	}{
		{
			name:      "besu_invalid_params",
			legacyErr: rpcTestError{code: -32000, msg: "Frame transaction violates the transaction pool policy (sender balance 0x0 is below the max fee 0x2c367db45bdd000)"},
			keyedErr:  rpcTestError{code: -32602, msg: "Invalid params"},
		},
		{
			name:      "erigon_rlp_too_many_elements",
			legacyErr: rpcTestError{code: -32000, msg: "INVALID: frame transaction failed validation"},
			keyedErr:  rpcTestError{code: -32000, msg: "rlp: input list has too many elements for types.FrameNonceKeys, decoding into (types.frameTransactionRLP).NonceKeys"},
		},
		{
			name:      "nethermind_keyed_nonces_not_enabled",
			legacyErr: rpcTestError{code: -32000, msg: "frame transaction validation-prefix simulation failed, validation prefix frame reverted"},
			keyedErr:  rpcTestError{code: -32000, msg: "transaction invalid, keyed nonces are not enabled"},
		},
		{
			name:      "ethrex_nonce_keys_must_be_empty",
			legacyErr: rpcTestError{code: -32000, msg: "Frame transaction validation-prefix simulation failed: validation prefix frame reverted"},
			keyedErr:  rpcTestError{code: -32000, msg: "Invalid frame transaction: nonce_keys must be empty"},
		},
		{
			name:      "reth_failed_to_decode",
			legacyErr: rpcTestError{code: -32000, msg: "EIP-8141 public mempool policy: validation prefix execution failed"},
			keyedErr:  rpcTestError{code: -32602, msg: "failed to decode signed transaction"},
		},
		{
			name:      "unknown_client_distinct_static_error",
			legacyErr: rpcTestError{code: -32000, msg: "insufficient funds for gas * price + value"},
			keyedErr:  rpcTestError{code: -32000, msg: "tx envelope violation #7"},
		},
		{
			name:      "pre_fork_type_0x06_not_supported_yet",
			legacyErr: rpcTestError{code: -32000, msg: "transaction type not supported"},
			keyedErr:  rpcTestError{code: -32000, msg: "transaction type not supported"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)
			node.setSendRawTxHandler(func(_ []byte, ftx *txtypes.FrameTx, _ common.Hash) error {
				if len(ftx.NonceKeys) > 0 {
					return tc.keyedErr
				}

				return tc.legacyErr
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			got, err := pool.GetFrameSupportWithInit(context.Background())
			if err != nil {
				t.Fatalf("probe failed unexpectedly: %v", err)
			}

			if !got.Active {
				t.Fatalf("got Active=false, want true")
			}

			if got.Extensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("got FrameExtKeyedNonces=true for %s, want false", tc.name)
			}
		})
	}
}

// TestFrameSupportKeyedNoncesActive checks that when NONCE_MANAGER has code AND the EL
// accepts the EIP-8250 wire format (rejecting both probes only on balance/validation
// checks), FrameExtKeyedNonces is reported as true.
func TestFrameSupportKeyedNoncesActive(t *testing.T) {
	cases := []struct {
		name    string
		handler func(ftx *txtypes.FrameTx, txHash common.Hash) error
	}{
		{
			name: "reth_validation_prefix_failed",
			handler: func(_ *txtypes.FrameTx, _ common.Hash) error {
				return rpcTestError{code: -32000, msg: "EIP-8141 public mempool policy: validation prefix execution failed"}
			},
		},
		{
			name: "erigon_failed_validation",
			handler: func(_ *txtypes.FrameTx, _ common.Hash) error {
				return rpcTestError{code: -32000, msg: "INVALID: frame transaction failed validation"}
			},
		},
		{
			name: "besu_same_max_fee_balance_error",
			handler: func(ftx *txtypes.FrameTx, _ common.Hash) error {
				return rpcTestError{
					code: -32000,
					msg:  fmt.Sprintf("Frame transaction violates the transaction pool policy (sender balance 0x0 is below the max fee %s)", ftx.Fees.MaxFee.Hex()),
				}
			},
		},
		{
			name: "client_includes_tx_hash_in_error",
			handler: func(_ *txtypes.FrameTx, txHash common.Hash) error {
				return rpcTestError{
					code: -32000,
					msg:  fmt.Sprintf("tx %s rejected: insufficient funds for gas * price + value", txHash.Hex()),
				}
			},
		},
		{
			name: "client_reports_different_gas_cost_in_balance_error",
			handler: func(ftx *txtypes.FrameTx, _ common.Hash) error {
				if len(ftx.NonceKeys) > 0 {
					return rpcTestError{code: -32000, msg: "insufficient funds for gas * price + value: balance 0, want 112100"}
				}

				return rpcTestError{code: -32000, msg: "insufficient funds for gas * price + value: balance 0, want 100000"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)
			node.setSendRawTxHandler(func(_ []byte, ftx *txtypes.FrameTx, txHash common.Hash) error {
				return tc.handler(ftx, txHash)
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			got, err := pool.GetFrameSupportWithInit(context.Background())
			if err != nil {
				t.Fatalf("probe failed unexpectedly: %v", err)
			}

			if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("got %+v, want Active=true FrameExtKeyedNonces=true", got)
			}
		})
	}
}

// TestFrameSupportGenesisPreForkActivatesLater checks that when NONCE_MANAGER is in
// genesis before the fork activates (baseline returns "transaction type not supported"),
// the probe reports FrameExtKeyedNonces=false initially and discovers true once the fork
// activates after frameSupportRetryInterval.
func TestFrameSupportGenesisPreForkActivatesLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newFrameSupportNode()
		node.deploy(txtypes.ExpiryVerifier)
		node.deploy(txtypes.NonceManager)

		forkActive := false
		node.setSendRawTxHandler(func(_ []byte, _ *txtypes.FrameTx, _ common.Hash) error {
			if !forkActive {
				return rpcTestError{code: -32000, msg: "transaction type not supported"}
			}

			return rpcTestError{code: -32000, msg: "EIP-8141 public mempool policy: validation prefix execution failed"}
		})

		pool, _, cleanup := newFrameSupportTestHarness(t, node)
		defer cleanup()

		ctx := context.Background()

		got, err := pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("pre-fork probe failed: %v", err)
		}

		if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.PendingExtensions.Has(txtypes.FrameExtKeyedNonces) {
			t.Fatalf("pre-fork got %+v, want Active=true FrameExtKeyedNonces=false PendingExtensions=8250", got)
		}

		// Activate fork with EIP-8250 and advance past retry interval.
		forkActive = true
		time.Sleep(frameSupportRetryInterval)

		got, err = pool.GetFrameSupportWithInit(ctx)
		if err != nil {
			t.Fatalf("post-fork probe failed: %v", err)
		}

		if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions != 0 {
			t.Fatalf("post-fork got %+v, want Active=true FrameExtKeyedNonces=true PendingExtensions=0", got)
		}
	})
}

// TestFrameSupportKeyedNonceProbeTransientErrors checks that transport failures and
// infrastructure JSON-RPC errors (rate limit, method not found, internal error) are
// surfaced as probe errors rather than cached as permanent EIP-8250 absence, and recover
// cleanly on retry.
func TestFrameSupportKeyedNonceProbeTransientErrors(t *testing.T) {
	t.Run("infrastructure_rpc_errors_retry_and_recover", func(t *testing.T) {
		for _, infraErr := range []rpcTestError{
			{code: -32601, msg: "the method eth_sendRawTransaction does not exist/is not available"},
			{code: -32603, msg: "internal error"},
			{code: -32005, msg: "limit exceeded"},
		} {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)

			fail := true
			node.setSendRawTxHandler(func(_ []byte, _ *txtypes.FrameTx, _ common.Hash) error {
				if fail {
					return infraErr
				}

				return rpcTestError{code: -32000, msg: "INVALID: frame transaction failed validation"}
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)

			if _, err := pool.GetFrameSupportWithInit(context.Background()); err == nil {
				cleanup()
				t.Fatalf("expected error for RPC code %d, got nil", infraErr.code)
			}

			// Initial failure must not have set lastProbe, so immediate retry succeeds.
			fail = false

			got, err := pool.GetFrameSupportWithInit(context.Background())
			cleanup()

			if err != nil {
				t.Fatalf("retry after RPC code %d failed: %v", infraErr.code, err)
			}

			if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("after recovery from %d: got %+v, want Active=true FrameExtKeyedNonces=true", infraErr.code, got)
			}
		}
	})

	t.Run("transport_error_preserves_previously_active_support", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)

			pool, client, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			ctx := context.Background()

			// First probe succeeds with EXPIRY_VERIFIER only.
			got, err := pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("initial probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("initial got %+v, want Active=true Extensions=0", got)
			}

			// Close the RPC connection to trigger a transport error on re-probe.
			node.deploy(txtypes.NonceManager)
			client.rpcClient.Close()
			time.Sleep(frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("re-probe on already-active chain should degrade gracefully, got err: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("degraded got %+v, want preserved Active=true Extensions=0", got)
			}
		})
	})
}

// TestFrameSupportGenesisNonceManagerCachesNegativeProbe checks that once an active
// EIP-8141 chain with NONCE_MANAGER in genesis definitively rejects EIP-8250 keyed
// nonces, repeated GetFrameSupportWithInit calls across retry intervals do NOT
// re-submit eth_sendRawTransaction probe transactions, while pre-fork chains still
// re-probe and late RECENT_ROOT_ADDRESS deployment is still picked up.
func TestFrameSupportGenesisNonceManagerCachesNegativeProbe(t *testing.T) {
	t.Run("definitive_negative_stops_raw_tx_resubmission", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)
			node.setSendRawTxHandler(func(_ []byte, ftx *txtypes.FrameTx, _ common.Hash) error {
				if len(ftx.NonceKeys) > 0 {
					return rpcTestError{code: -32000, msg: "Invalid frame transaction: nonce_keys must be empty"}
				}

				return rpcTestError{code: -32000, msg: "Frame transaction validation-prefix simulation failed: validation prefix frame reverted"}
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			ctx := context.Background()

			// Initial probe runs the behavioral check once (2 raw txs) and caches negative.
			got, err := pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("initial probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions != 0 || got.RecentRoots {
				t.Fatalf("initial got %+v, want Active=true Extensions=0 PendingExtensions=0 RecentRoots=false", got)
			}

			if node.rawTxCount() != 2 || node.chainIDCount() != 1 || node.queryCount(txtypes.NonceManager) != 1 {
				t.Fatalf("initial probe counts: rawTx=%d chainID=%d nonceManager=%d, want 2/1/1",
					node.rawTxCount(), node.chainIDCount(), node.queryCount(txtypes.NonceManager))
			}

			// Repeated calls past frameSupportRetryInterval must NOT re-probe NONCE_MANAGER
			// or re-submit eth_sendRawTransaction.
			for i := 0; i < 3; i++ {
				time.Sleep(frameSupportRetryInterval)

				got, err = pool.GetFrameSupportWithInit(ctx)
				if err != nil {
					t.Fatalf("repeat probe %d failed: %v", i, err)
				}

				if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.RecentRoots {
					t.Fatalf("repeat probe %d got %+v, want Active=true Extensions=0 RecentRoots=false", i, got)
				}
			}

			if node.rawTxCount() != 2 || node.chainIDCount() != 1 || node.queryCount(txtypes.NonceManager) != 1 {
				t.Fatalf("cached negative triggered extra EIP-8250 probes: rawTx=%d chainID=%d nonceManager=%d, want 2/1/1",
					node.rawTxCount(), node.chainIDCount(), node.queryCount(txtypes.NonceManager))
			}

			// Deploying RECENT_ROOT_ADDRESS later is still discovered without re-probing EIP-8250.
			node.deploy(txtypes.RecentRootAddress)
			time.Sleep(frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("recent root deploy probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.RecentRoots {
				t.Fatalf("after RECENT_ROOT_ADDRESS deploy: got %+v, want Active=true Extensions=0 RecentRoots=true", got)
			}

			if node.rawTxCount() != 2 {
				t.Fatalf("rawTxCount = %d after RECENT_ROOT_ADDRESS deploy, want 2", node.rawTxCount())
			}

			// Once RECENT_ROOT_ADDRESS is also observed, all capabilities are resolved and no
			// further RPC queries happen at all.
			recentRootQueries := node.queryCount(txtypes.RecentRootAddress)
			time.Sleep(2 * frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("complete negative cached probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.RecentRoots {
				t.Fatalf("complete cached support = %+v, want Active=true Extensions=0 RecentRoots=true", got)
			}

			if node.queryCount(txtypes.RecentRootAddress) != recentRootQueries || node.rawTxCount() != 2 {
				t.Fatalf("complete negative cache triggered unexpected RPC queries: recentRoot=%d (want %d), rawTx=%d (want 2)",
					node.queryCount(txtypes.RecentRootAddress), recentRootQueries, node.rawTxCount())
			}
		})
	})

	t.Run("prefork_reprobes_then_caches_base_fork_negative", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)

			forkActive := false
			node.setSendRawTxHandler(func(_ []byte, ftx *txtypes.FrameTx, _ common.Hash) error {
				if !forkActive {
					return rpcTestError{code: -32000, msg: "transaction type not supported"}
				}

				if len(ftx.NonceKeys) > 0 {
					return rpcTestError{code: -32602, msg: "Invalid params"}
				}

				return rpcTestError{code: -32000, msg: "Frame transaction violates the transaction pool policy (sender balance 0x0 is below the max fee 0x2c367db45bdd000)"}
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			ctx := context.Background()

			// Pre-fork: baseline fails with unsupported type (1 raw tx); must NOT cache negative.
			got, err := pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("pre-fork probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.PendingExtensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("pre-fork got %+v, want Active=true FrameExtKeyedNonces=false PendingExtensions=8250", got)
			}

			if node.rawTxCount() != 1 {
				t.Fatalf("pre-fork rawTxCount = %d, want 1", node.rawTxCount())
			}

			// Activate base EIP-8141 fork (without EIP-8250): re-probes (2 more raw txs) and latches negative.
			forkActive = true
			time.Sleep(frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("post-fork base probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions != 0 {
				t.Fatalf("post-fork base got %+v, want Active=true FrameExtKeyedNonces=false PendingExtensions=0", got)
			}

			if node.rawTxCount() != 3 {
				t.Fatalf("post-fork base rawTxCount = %d, want 3", node.rawTxCount())
			}

			// Subsequent retry window must NOT re-submit raw probe transactions.
			time.Sleep(frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("post-latch probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions != 0 {
				t.Fatalf("post-latch got %+v, want Active=true FrameExtKeyedNonces=false PendingExtensions=0", got)
			}

			if node.rawTxCount() != 3 {
				t.Fatalf("post-latch rawTxCount = %d, want 3 (no extra eth_sendRawTransaction calls)", node.rawTxCount())
			}
		})
	})

	t.Run("unrecognized_rejection_stays_pending_and_retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			node := newFrameSupportNode()
			node.deploy(txtypes.ExpiryVerifier)
			node.deploy(txtypes.NonceManager)

			ambiguous := true
			node.setSendRawTxHandler(func(_ []byte, ftx *txtypes.FrameTx, _ common.Hash) error {
				if ambiguous {
					if len(ftx.NonceKeys) > 0 {
						return rpcTestError{code: -32000, msg: "custom client error: keyed sender account unfunded"}
					}

					return rpcTestError{code: -32000, msg: "insufficient funds for gas * price + value"}
				}

				return rpcTestError{code: -32000, msg: "EIP-8141 public mempool policy: validation prefix execution failed"}
			})

			pool, _, cleanup := newFrameSupportTestHarness(t, node)
			defer cleanup()

			ctx := context.Background()

			// Unrecognized keyed-tx rejection must NOT permanently latch inactive.
			got, err := pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("initial probe failed: %v", err)
			}

			if !got.Active || got.Extensions.Has(txtypes.FrameExtKeyedNonces) || !got.PendingExtensions.Has(txtypes.FrameExtKeyedNonces) {
				t.Fatalf("ambiguous probe got %+v, want Active=true Extensions=0 PendingExtensions=8250", got)
			}

			if node.rawTxCount() != 2 {
				t.Fatalf("initial rawTxCount = %d, want 2", node.rawTxCount())
			}

			// After retry interval, a recognized post-decode response resolves EIP-8250 active.
			ambiguous = false
			time.Sleep(frameSupportRetryInterval)

			got, err = pool.GetFrameSupportWithInit(ctx)
			if err != nil {
				t.Fatalf("retry probe failed: %v", err)
			}

			if !got.Active || !got.Extensions.Has(txtypes.FrameExtKeyedNonces) || got.PendingExtensions != 0 {
				t.Fatalf("retry probe got %+v, want Active=true Extensions=8141+8250 PendingExtensions=0", got)
			}

			if node.rawTxCount() != 4 {
				t.Fatalf("retry rawTxCount = %d, want 4", node.rawTxCount())
			}
		})
	})
}
