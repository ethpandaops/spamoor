package spamoor

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/txtypes"
)

// frameSupportRetryInterval bounds how often an inactive or partially deployed chain is
// re-probed. Predeploys only ever turn on, so once all three contracts are observed the
// result is final; until then, missing contracts are re-probed after this interval.
const frameSupportRetryInterval = 30 * time.Second

// FrameSupport describes a chain's EIP-8141 frame transaction capability, derived from
// the contracts the three EIPs deploy with keyless deployment transactions:
//
//	EIP-8141  EXPIRY_VERIFIER      0x81413f0cF12e9b6a49B1D0439E081c577D57FfFf
//	EIP-8250  NONCE_MANAGER        0x8250968C12e01A19d6F667b9B2F3b3A4d0e51cB7
//	EIP-8272  RECENT_ROOT_ADDRESS  0x8272D9679689Ea2f307140CdF9002D27dC00Ffff
//
// These are ordinary contracts and may be in state before the fork activates (devnet
// genesis files carry them from block 0), so their presence settles which protocol
// extensions are enabled but not whether the chain accepts frame transactions yet.
//
// Base EIP-8141 and EIP-8250 share the same 7-field wire layout (with nonce_keys
// reserved empty in base EIP-8141); the extension set determines whether EIP-8250
// keyed-nonce rules and nonce-calldata pricing apply. EIP-8272 is reported separately
// because its verifier is an ordinary VERIFY frame.
type FrameSupport struct {
	// Active reports whether the chain implements frame transactions.
	Active bool

	// Extensions are the protocol extensions the chain activates.
	Extensions txtypes.FrameExtensions

	// RecentRoots reports whether the EIP-8272 recent root contract is installed, so a
	// transaction may carry a recent root verifier frame.
	RecentRoots bool
}

// frameSupportState is the pool's cached capability and the probe that fills it.
type frameSupportState struct {
	mutex     sync.Mutex
	support   FrameSupport
	lastProbe time.Time
}

// GetFrameSupport returns the cached frame transaction capability. It reports an
// inactive chain until a probe has run, so callers that need an answer should use
// GetFrameSupportWithInit.
func (pool *TxPool) GetFrameSupport() FrameSupport {
	pool.frameSupport.mutex.Lock()
	defer pool.frameSupport.mutex.Unlock()

	return pool.frameSupport.support
}

// complete reports whether every predeploy this probe tracks has been observed, making
// further re-probing unnecessary.
func (s FrameSupport) complete() bool {
	return s.Active && s.Extensions.Has(txtypes.FrameExtAll) && s.RecentRoots
}

// GetFrameSupportWithInit returns the chain's frame transaction capability, probing it on
// first use.
//
// A result is cached for the process lifetime only once all three predeploys are present;
// while the chain is inactive or still missing extension predeploys (NONCE_MANAGER or
// RECENT_ROOT_ADDRESS), missing contracts are re-probed after frameSupportRetryInterval
// so a spammer started during staggered deployment picks up extensions as they land.
func (pool *TxPool) GetFrameSupportWithInit(ctx context.Context) (FrameSupport, error) {
	pool.frameSupport.mutex.Lock()
	defer pool.frameSupport.mutex.Unlock()

	if pool.frameSupport.support.complete() {
		return pool.frameSupport.support, nil
	}

	if !pool.frameSupport.lastProbe.IsZero() && time.Since(pool.frameSupport.lastProbe) < frameSupportRetryInterval {
		return pool.frameSupport.support, nil
	}

	prev := pool.frameSupport.support

	client := pool.options.ClientPool.GetClient(WithoutBuilder())
	if client == nil {
		if prev.Active {
			return prev, nil
		}

		return FrameSupport{}, fmt.Errorf("no client available to probe frame transaction support")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	support, err := probeFrameSupport(probeCtx, client, prev)
	if err != nil {
		if prev.Active {
			if support != prev {
				pool.frameSupport.support = support
				logrus.Infof("detected frame transaction support: extensions %s, recent roots %v", support.Extensions, support.RecentRoots)
			}

			pool.frameSupport.lastProbe = time.Now()

			return pool.frameSupport.support, nil
		}

		return FrameSupport{}, err
	}

	pool.frameSupport.support = support
	pool.frameSupport.lastProbe = time.Now()

	if support.Active && support != prev {
		logrus.Infof("detected frame transaction support: extensions %s, recent roots %v", support.Extensions, support.RecentRoots)
	}

	return support, nil
}

// probeFrameSupport reads any not-yet-detected capability from the predeploys.
// Predeploys only ever appear once installed, so contracts already observed in prev
// are not re-read.
func probeFrameSupport(ctx context.Context, client *Client, prev FrameSupport) (FrameSupport, error) {
	support := prev

	if !support.Active {
		frames, err := predeployActive(ctx, client, txtypes.ExpiryVerifier)
		if err != nil {
			return FrameSupport{}, fmt.Errorf("failed reading the EIP-8141 expiry verifier predeploy: %w", err)
		}

		if !frames {
			return FrameSupport{}, nil
		}

		support.Active = true
	}

	if !support.Extensions.Has(txtypes.FrameExtKeyedNonces) {
		keyed, err := predeployActive(ctx, client, txtypes.NonceManager)
		if err != nil {
			return support, fmt.Errorf("failed reading the EIP-8250 nonce manager predeploy: %w", err)
		}

		if keyed {
			support.Extensions |= txtypes.FrameExtKeyedNonces
		}
	}

	if !support.RecentRoots {
		roots, err := predeployActive(ctx, client, txtypes.RecentRootAddress)
		if err != nil {
			return support, fmt.Errorf("failed reading the EIP-8272 recent root predeploy: %w", err)
		}

		support.RecentRoots = roots
	}

	return support, nil
}

// predeployActive reports whether a predeploy account has been installed. Nonce is
// checked as well as code so that a genesis carrying an older code still counts.
func predeployActive(ctx context.Context, client *Client, address common.Address) (bool, error) {
	code, err := client.GetCodeAt(ctx, address)
	if err != nil {
		return false, err
	}

	if len(code) > 0 {
		return true, nil
	}

	nonce, err := client.GetNonceAt(ctx, address, nil)
	if err != nil {
		return false, err
	}

	return nonce > 0, nil
}

// AwaitFrameSupport returns the chain's frame transaction capability, blocking until the
// chain activates it.
//
// On a chain that deploys the contracts by transaction they appear after genesis, so a
// spammer started from genesis simply has to wait for them. Where genesis already carries
// them this returns before the fork; scenarios that read a refusal as an answer have to
// wait for a frame transaction to land as well (see frametx-fuzz's awaitFrameAcceptance).
// That is a normal state rather than a failure, so it is logged once as a warning and
// re-probed until the fork lands or the context is cancelled. Probe errors are treated
// the same way: a node that is not answering yet is not a chain without frames.
func (pool *TxPool) AwaitFrameSupport(ctx context.Context, logger logrus.FieldLogger) (FrameSupport, error) {
	if logger == nil {
		logger = logrus.StandardLogger()
	}

	waiting := false

	for {
		support, err := pool.GetFrameSupportWithInit(ctx)

		switch {
		case err == nil && support.Active:
			if waiting {
				logger.Infof("frame transactions are now active on this chain")
			}

			return support, nil

		case !waiting:
			waiting = true

			if err != nil {
				logger.Warnf("could not probe frame transaction support (%v), waiting for the chain to become available", err)
			} else {
				logger.Warnf("no account at the EIP-8141 expiry verifier predeploy %s, this chain does not implement frame transactions yet, waiting for activation", txtypes.ExpiryVerifier)
			}
		}

		select {
		case <-ctx.Done():
			return FrameSupport{}, ctx.Err()
		case <-time.After(frameSupportRetryInterval):
		}
	}
}
