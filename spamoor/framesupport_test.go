package spamoor

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/ethpandaops/spamoor/txtypes"
)

// frameSupportNode serves eth_getCode and eth_getTransactionCount for a mutable set of
// deployed predeploy addresses and counts how often each address is queried.
type frameSupportNode struct {
	mu       sync.Mutex
	deployed map[common.Address]bool
	queries  map[common.Address]int
}

func newFrameSupportNode() *frameSupportNode {
	return &frameSupportNode{
		deployed: map[common.Address]bool{},
		queries:  map[common.Address]int{},
	}
}

func (n *frameSupportNode) deploy(addr common.Address) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.deployed[addr] = true
}

func (n *frameSupportNode) queryCount(addr common.Address) int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.queries[addr]
}

func (n *frameSupportNode) GetCode(addr common.Address, _ string) (hexutil.Bytes, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.queries[addr]++
	if n.deployed[addr] {
		return hexutil.Bytes{0x60, 0x00}, nil
	}

	return hexutil.Bytes{}, nil
}

func (n *frameSupportNode) GetTransactionCount(_ common.Address, _ string) (hexutil.Uint64, error) {
	return 0, nil
}

// TestFrameSupportPartialDeployReprobesMissingExtensions checks that seeing
// EXPIRY_VERIFIER alone does not freeze the cache: NONCE_MANAGER and
// RECENT_ROOT_ADDRESS deployed later are picked up on subsequent probes, and once all
// three are observed the result is cached permanently without further RPC traffic.
func TestFrameSupportPartialDeployReprobesMissingExtensions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newFrameSupportNode()

		server := rpc.NewServer()
		defer server.Stop()

		if err := server.RegisterName("eth", node); err != nil {
			t.Fatal(err)
		}

		client := testClient("node", 0, ClientTypeClient)
		client.rpcClient = rpc.DialInProc(server)
		defer client.rpcClient.Close()

		ctx := context.Background()
		pool := newTrackingTestPool(ctx)
		pool.options.ClientPool.goodClients = []*Client{client}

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

		expiryQueriesAfterActive := node.queryCount(txtypes.ExpiryVerifier)

		// Step 3: deploy NONCE_MANAGER later.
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

		if node.queryCount(txtypes.NonceManager) != nonceManagerQueriesAfterDetected {
			t.Fatalf("NONCE_MANAGER was re-queried after already being detected")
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
			node.queryCount(txtypes.RecentRootAddress) != recentRootQueriesAfterComplete {
			t.Fatalf("complete cache triggered unexpected RPC queries")
		}
	})
}
