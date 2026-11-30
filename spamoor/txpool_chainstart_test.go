package spamoor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

// chainStartNode serves the head of a chain that is at its genesis block until block,
// and at block 1 from then on. Reads fail from failFrom until failTo.
type chainStartNode struct {
	genesis, block, failFrom, failTo time.Time
}

func (n *chainStartNode) GetBlockByNumber(number string, full bool) (map[string]any, error) {
	now := time.Now()
	if !now.Before(n.failFrom) && now.Before(n.failTo) {
		return nil, errors.New("unavailable")
	}

	head, timestamp := 0, n.genesis
	if !n.block.IsZero() && !now.Before(n.block) {
		head, timestamp = 1, n.block
	}

	return map[string]any{
		"hash":          fmt.Sprintf("0x%064x", head+1),
		"parentHash":    fmt.Sprintf("0x%064x", head),
		"number":        fmt.Sprintf("0x%x", head),
		"timestamp":     fmt.Sprintf("0x%x", timestamp.Unix()),
		"gasLimit":      "0x1c9c380",
		"gasUsed":       "0x0",
		"baseFeePerGas": "0x3b9aca00",
	}, nil
}

func TestWaitForChainStart(t *testing.T) {
	// Times are offsets from the start of the wait, on the test's fake clock. A block or
	// a cancellation at 0 never comes. The slot duration is 12 s, so the cutoff is 24 s
	// after genesis. With noClient, the client is disabled from failFrom on instead of
	// failing its reads, and from the start when failFrom is 0.
	tests := []struct {
		name             string
		genesis, block   time.Duration
		failFrom, failTo time.Duration
		noClient         bool
		cancel           time.Duration
		wantErr          error
		wantReturn       time.Duration
		wantLogs         int
	}{
		{name: "goes ahead at the cutoff while the chain stays at genesis", genesis: 30 * time.Second, wantReturn: 54 * time.Second, wantLogs: 1},
		{name: "keeps waiting through failed reads", genesis: 10 * time.Second, block: 16 * time.Second, failFrom: 5 * time.Second, failTo: 8 * time.Second, wantReturn: 16 * time.Second, wantLogs: 1},
		{name: "goes ahead at the cutoff while no client is left", genesis: 10 * time.Second, failFrom: 5 * time.Second, noClient: true, wantReturn: 34 * time.Second, wantLogs: 1},
		{name: "goes ahead when the head cannot be read", genesis: 10 * time.Second, failTo: time.Hour, wantReturn: 0},
		{name: "goes ahead when no client is available", noClient: true, wantReturn: 0},
		{name: "stops when cancelled", genesis: 30 * time.Second, cancel: 10500 * time.Millisecond, wantErr: context.Canceled, wantReturn: 10500 * time.Millisecond, wantLogs: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				at := func(d time.Duration) time.Time { return start.Add(d) }

				node := &chainStartNode{genesis: at(tt.genesis)}
				if tt.block > 0 {
					node.block = at(tt.block)
				}

				if !tt.noClient {
					node.failFrom, node.failTo = at(tt.failFrom), at(tt.failTo)
				}

				server := rpc.NewServer()
				defer server.Stop()

				if err := server.RegisterName("eth", node); err != nil {
					t.Fatal(err)
				}

				client := testClient("node", 0, ClientTypeClient)
				client.rpcClient = rpc.DialInProc(server)

				defer client.rpcClient.Close()

				// The timeout ends a wait that would never end, on the fake clock.
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				defer cancel()

				if tt.cancel > 0 {
					time.AfterFunc(tt.cancel, cancel)
				}

				pool := newTrackingTestPool(ctx)
				pool.options.SlotDuration = 12 * time.Second

				if !tt.noClient || tt.failFrom > 0 {
					pool.options.ClientPool.goodClients = []*Client{client}
				}

				if tt.noClient && tt.failFrom > 0 {
					time.AfterFunc(tt.failFrom, func() {
						pool.options.ClientPool.selectionMutex.Lock()
						defer pool.options.ClientPool.selectionMutex.Unlock()
						client.SetEnabled(false)
					})
				}

				logs := 0
				err := pool.waitForChainStart(ctx, func(time.Time) { logs++ })

				if !errors.Is(err, tt.wantErr) {
					t.Errorf("returned %v, want %v", err, tt.wantErr)
				}

				if returned := time.Since(start); returned != tt.wantReturn {
					t.Errorf("returned after %v, want %v", returned, tt.wantReturn)
				}

				if logs != tt.wantLogs {
					t.Errorf("logged the wait %d times, want %d", logs, tt.wantLogs)
				}
			})
		})
	}

	t.Run("stops when cancelled with no client", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if err := newTrackingTestPool(ctx).waitForChainStart(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("returned %v, want %v", err, context.Canceled)
		}
	})
}
