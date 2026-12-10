package spamoor

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/txtypes"
)

// frameSupportRetryInterval bounds how often an inactive or partially resolved chain is
// re-probed. Once every tracked capability is definitively resolved (active, or
// definitively inactive on an active EIP-8141 fork), the result is final; until then,
// unresolved capabilities are re-probed after this interval.
const frameSupportRetryInterval = 30 * time.Second

const (
	// keyedNonceProbeFeeCap is high enough to clear normal block base fees without extra
	// fee-suggestion RPCs while keeping the probe tx's MaxFee modest (~2 ETH).
	keyedNonceProbeFeeCap uint64 = 10_000_000_000_000 // 10,000 gwei
	keyedNonceProbeTipCap uint64 = 1_000_000_000      // 1 gwei
)

// FrameSupport describes a chain's EIP-8141 frame transaction capability, derived from
// the contracts the three EIPs deploy with keyless deployment transactions:
//
//	EIP-8141  EXPIRY_VERIFIER      0x81413f0cF12e9b6a49B1D0439E081c577D57FfFf
//	EIP-8250  NONCE_MANAGER        0x8250968C12e01A19d6F667b9B2F3b3A4d0e51cB7
//	EIP-8272  RECENT_ROOT_ADDRESS  0x8272D9679689Ea2f307140CdF9002D27dC00Ffff
//
// These are ordinary contracts and may be in state before the fork activates (devnet
// genesis files carry them from block 0), and NONCE_MANAGER may even remain in genesis
// state on chains where EIP-8250 is disabled. Detecting NONCE_MANAGER code is therefore
// followed by a safe behavioral eth_sendRawTransaction probe using a matched pair of
// unfunded Type 0x06 transactions (empty vs non-empty nonce_keys) so a genesis predeploy
// without active EIP-8250 rules is not misreported as supported.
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

	// PendingExtensions are extensions whose predeploy is present in state (for example
	// NONCE_MANAGER in a pre-fork genesis) but whose behavioral activation probe has not
	// yet definitively confirmed or rejected them.
	PendingExtensions txtypes.FrameExtensions

	// RecentRoots reports whether the EIP-8272 recent root contract is installed, so a
	// transaction may carry a recent root verifier frame.
	RecentRoots bool
}

// frameSupportState is the pool's cached capability and the probe that fills it.
type frameSupportState struct {
	mutex        sync.Mutex
	support      FrameSupport
	inactiveExts txtypes.FrameExtensions // extensions definitively rejected on an active EIP-8141 fork
	lastProbe    time.Time
}

// keyedNonceProbeResult classifies the outcome of probing EIP-8250 keyed-nonce support.
type keyedNonceProbeResult uint8

const (
	// keyedNonceProbeAbsent indicates NONCE_MANAGER is not deployed in state yet; it will
	// be re-probed after frameSupportRetryInterval in case of staggered deployment.
	keyedNonceProbeAbsent keyedNonceProbeResult = iota
	// keyedNonceProbePending indicates NONCE_MANAGER is present in state, but EIP-8250
	// support is not yet definitively known (for example the chain has not activated
	// Type 0x06 frame transactions yet, or returned an unrecognized RPC rejection) and
	// should be re-probed after frameSupportRetryInterval.
	keyedNonceProbePending
	// keyedNonceProbeActive indicates the node accepts EIP-8250 keyed nonces.
	keyedNonceProbeActive
	// keyedNonceProbeInactive indicates Type 0x06 frame transactions are active and
	// NONCE_MANAGER is present in state, but the node definitively rejected EIP-8250.
	keyedNonceProbeInactive
)

// GetFrameSupport returns the cached frame transaction capability. It reports an
// inactive chain until a probe has run, so callers that need an answer should use
// GetFrameSupportWithInit.
func (pool *TxPool) GetFrameSupport() FrameSupport {
	pool.frameSupport.mutex.Lock()
	defer pool.frameSupport.mutex.Unlock()

	return pool.frameSupport.support
}

// complete reports whether every capability this probe tracks has been definitively
// resolved, making further re-probing unnecessary.
func (s *frameSupportState) complete() bool {
	resolvedExts := s.support.Extensions | s.inactiveExts

	return s.support.Active && resolvedExts.Has(txtypes.FrameExtAll) && s.support.RecentRoots
}

// GetFrameSupportWithInit returns the chain's frame transaction capability, probing it on
// first use.
//
// A result is cached for the process lifetime once every tracked capability is
// definitively resolved. While the chain is inactive or still missing extension
// predeploys (NONCE_MANAGER or RECENT_ROOT_ADDRESS), unresolved contracts are re-probed
// after frameSupportRetryInterval so a spammer started during staggered deployment picks
// up extensions as they land. A definitive negative behavioral EIP-8250 result (when
// Type 0x06 is active and NONCE_MANAGER is in state, yet the node rejects keyed nonces)
// is cached so subsequent re-probes do not keep submitting raw probe transactions.
func (pool *TxPool) GetFrameSupportWithInit(ctx context.Context) (FrameSupport, error) {
	pool.frameSupport.mutex.Lock()
	defer pool.frameSupport.mutex.Unlock()

	if pool.frameSupport.complete() {
		return pool.frameSupport.support, nil
	}

	if !pool.frameSupport.lastProbe.IsZero() && time.Since(pool.frameSupport.lastProbe) < frameSupportRetryInterval {
		return pool.frameSupport.support, nil
	}

	prev := pool.frameSupport.support
	prevInactive := pool.frameSupport.inactiveExts

	client := pool.options.ClientPool.GetClient(WithoutBuilder())
	if client == nil {
		if prev.Active {
			return prev, nil
		}

		return FrameSupport{}, fmt.Errorf("no client available to probe frame transaction support")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	support, inactiveExts, err := probeFrameSupport(probeCtx, client, prev, prevInactive)
	if err != nil {
		if prev.Active {
			if inactiveExts.Has(txtypes.FrameExtKeyedNonces) && !prevInactive.Has(txtypes.FrameExtKeyedNonces) {
				logrus.Infof("NONCE_MANAGER predeploy is present but node rejected EIP-8250 keyed nonces; caching base EIP-8141 support")
			}

			pool.frameSupport.inactiveExts = inactiveExts

			if support != prev {
				pool.frameSupport.support = support
				if support.Active != prev.Active || support.Extensions != prev.Extensions || support.RecentRoots != prev.RecentRoots {
					logrus.Infof("detected frame transaction support: extensions %s, recent roots %v", support.Extensions, support.RecentRoots)
				}
			}

			pool.frameSupport.lastProbe = time.Now()

			return pool.frameSupport.support, nil
		}

		return FrameSupport{}, err
	}

	pool.frameSupport.support = support
	pool.frameSupport.inactiveExts = inactiveExts
	pool.frameSupport.lastProbe = time.Now()

	if inactiveExts.Has(txtypes.FrameExtKeyedNonces) && !prevInactive.Has(txtypes.FrameExtKeyedNonces) {
		logrus.Infof("NONCE_MANAGER predeploy is present but node rejected EIP-8250 keyed nonces; caching base EIP-8141 support")
	}

	if support.Active && (support.Active != prev.Active || support.Extensions != prev.Extensions || support.RecentRoots != prev.RecentRoots) {
		logrus.Infof("detected frame transaction support: extensions %s, recent roots %v", support.Extensions, support.RecentRoots)
	}

	return support, nil
}

// probeFrameSupport reads any not-yet-resolved capability from the predeploys.
// Capabilities already observed in prev or definitively rejected in prevInactive are
// not re-probed.
func probeFrameSupport(ctx context.Context, client *Client, prev FrameSupport, prevInactive txtypes.FrameExtensions) (FrameSupport, txtypes.FrameExtensions, error) {
	support := prev
	inactiveExts := prevInactive

	if !support.Active {
		frames, err := predeployActive(ctx, client, txtypes.ExpiryVerifier)
		if err != nil {
			return FrameSupport{}, inactiveExts, fmt.Errorf("failed reading the EIP-8141 expiry verifier predeploy: %w", err)
		}

		if !frames {
			return FrameSupport{}, inactiveExts, nil
		}

		support.Active = true
	}

	if !support.Extensions.Has(txtypes.FrameExtKeyedNonces) && !inactiveExts.Has(txtypes.FrameExtKeyedNonces) {
		keyedResult, err := probeKeyedNonces(ctx, client)
		if err != nil {
			return support, inactiveExts, err
		}

		switch keyedResult {
		case keyedNonceProbeActive:
			support.Extensions |= txtypes.FrameExtKeyedNonces
			support.PendingExtensions &^= txtypes.FrameExtKeyedNonces
		case keyedNonceProbePending:
			support.PendingExtensions |= txtypes.FrameExtKeyedNonces
		case keyedNonceProbeInactive:
			support.PendingExtensions &^= txtypes.FrameExtKeyedNonces
			inactiveExts |= txtypes.FrameExtKeyedNonces
		case keyedNonceProbeAbsent:
			support.PendingExtensions &^= txtypes.FrameExtKeyedNonces
		}
	}

	if !support.RecentRoots {
		roots, err := predeployActive(ctx, client, txtypes.RecentRootAddress)
		if err != nil {
			return support, inactiveExts, fmt.Errorf("failed reading the EIP-8272 recent root predeploy: %w", err)
		}

		support.RecentRoots = roots
	}

	return support, inactiveExts, nil
}

// probeKeyedNonces checks whether the node actually accepts EIP-8250 keyed nonces.
//
// First it checks NONCE_MANAGER code/nonce as a fast path (zero extra RPCs when the
// contract is absent). Because devnet genesis files can carry NONCE_MANAGER even when
// EIP-8250 is disabled, presence of the predeploy is verified with a matched pair of
// unfunded Type 0x06 transactions submitted via eth_sendRawTransaction:
//   - a baseline transaction with empty nonce_keys, and
//   - an otherwise identical transaction with nonce_keys = [1].
//
// Both transactions are signed by a fresh ephemeral key with zero balance and non-zero
// MaxFee, so neither can enter a mempool or land on-chain. When EIP-8250 is inactive on
// an active EIP-8141 fork, ELs reject the keyed transaction during RLP decode or static
// validation while the baseline reaches balance/validation-prefix checks
// (keyedNonceProbeInactive). When Type 0x06 is not active yet (pre-fork), the baseline
// itself is rejected as unsupported (keyedNonceProbePending) so the probe re-runs once
// the fork activates. When EIP-8250 is active, both transactions reach the same
// post-decode balance or validation-prefix rejection (keyedNonceProbeActive).
func probeKeyedNonces(ctx context.Context, client *Client) (keyedNonceProbeResult, error) {
	present, err := predeployActive(ctx, client, txtypes.NonceManager)
	if err != nil {
		return keyedNonceProbeAbsent, fmt.Errorf("failed reading the EIP-8250 nonce manager predeploy: %w", err)
	}

	if !present {
		return keyedNonceProbeAbsent, nil
	}

	return probeKeyedNoncesBehavior(ctx, client)
}

// probeKeyedNoncesBehavior submits a matched pair of guaranteed-unfunded Type 0x06
// transactions (empty vs non-empty nonce_keys) via eth_sendRawTransaction to distinguish
// active EIP-8250 consensus rules from a NONCE_MANAGER predeploy left in genesis state.
func probeKeyedNoncesBehavior(ctx context.Context, client *Client) (keyedNonceProbeResult, error) {
	chainID, err := client.GetChainId(ctx)
	if err != nil {
		return keyedNonceProbePending, fmt.Errorf("failed reading chain ID for EIP-8250 probe: %w", err)
	}

	legacyRaw, legacyHash, keyedRaw, keyedHash, err := buildKeyedNonceProbeTxs(chainID)
	if err != nil {
		return keyedNonceProbePending, fmt.Errorf("failed building EIP-8250 probe transactions: %w", err)
	}

	legacyErr := client.callRPC(ctx, false, nil, "eth_sendRawTransaction", hexutil.Encode(legacyRaw))
	if legacyErr != nil {
		legacyRPC, err := classifyProbeRPCError(legacyErr)
		if err != nil {
			return keyedNonceProbePending, fmt.Errorf("failed probing baseline EIP-8141 transaction: %w", err)
		}

		if isFrameTxUnsupportedError(legacyRPC) {
			return keyedNonceProbePending, nil
		}
	}

	keyedErr := client.callRPC(ctx, false, nil, "eth_sendRawTransaction", hexutil.Encode(keyedRaw))
	if keyedErr == nil {
		return keyedNonceProbeActive, nil
	}

	keyedRPC, err := classifyProbeRPCError(keyedErr)
	if err != nil {
		return keyedNonceProbePending, fmt.Errorf("failed probing EIP-8250 keyed-nonce transaction: %w", err)
	}

	if isKeyedNonceRejectedError(keyedRPC) {
		return keyedNonceProbeInactive, nil
	}

	if legacyErr != nil {
		var legacyRPC rpc.Error
		if errors.As(legacyErr, &legacyRPC) && sameFrameProbeError(legacyRPC, keyedRPC, legacyHash, keyedHash) {
			return keyedNonceProbeActive, nil
		}
	}

	if isPostDecodeFrameRejection(keyedRPC) {
		return keyedNonceProbeActive, nil
	}

	logrus.Debugf("EIP-8250 keyed-nonce probe received unrecognized RPC rejection (code %d: %s); keeping probe pending for retry", keyedRPC.ErrorCode(), keyedRPC.Error())

	return keyedNonceProbePending, nil
}

// buildKeyedNonceProbeTxs constructs a matched pair of guaranteed-unfunded Type 0x06
// transactions (empty nonce_keys vs nonce_keys = [1]) with identical sender, chain ID,
// frame structure, and wire MaxFee.
func buildKeyedNonceProbeTxs(chainID *big.Int) (legacyRaw []byte, legacyHash common.Hash, keyedRaw []byte, keyedHash common.Hash, err error) {
	if chainID == nil || chainID.Sign() < 0 {
		return nil, common.Hash{}, nil, common.Hash{}, fmt.Errorf("invalid chain ID %v", chainID)
	}

	chainIDU256, overflow := uint256.FromBig(chainID)
	if overflow {
		return nil, common.Hash{}, nil, common.Hash{}, fmt.Errorf("chain ID %v overflows uint256", chainID)
	}

	privKey, err := crypto.GenerateKey()
	if err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, fmt.Errorf("failed generating ephemeral probe key: %w", err)
	}

	sender := crypto.PubkeyToAddress(privKey.PublicKey)

	makeFrames := func() []*txtypes.Frame {
		return []*txtypes.Frame{
			txtypes.Secp256k1ProofFrame(sender),
			txtypes.SelfVerifyFrame(txtypes.FrameLimits{
				Execution: 50_000,
				State:     txtypes.KeyedNonceFirstUseStateGas,
			}),
			txtypes.UserOpFrame(nil, nil, nil, txtypes.FrameLimits{Execution: 21_000}),
		}
	}

	keyed := txtypes.NewFrameTxWithExtensions(
		txtypes.FrameExtKeyedNonces,
		chainIDU256,
		sender,
		0,
		txtypes.FrameFees{
			GasFeeCap: uint256.NewInt(keyedNonceProbeFeeCap),
			GasTipCap: uint256.NewInt(keyedNonceProbeTipCap),
		},
		makeFrames(),
	).WithNonceKeys([]*uint256.Int{uint256.NewInt(1)}, 0)

	if err := keyed.DeriveMaxFee(); err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, err
	}

	if err := keyed.SignPayload(chainID, privKey); err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, err
	}

	legacy := txtypes.NewFrameTxWithExtensions(
		0,
		chainIDU256,
		sender,
		0,
		txtypes.FrameFees{
			MaxFee:    keyed.Fees.MaxFee.Clone(),
			GasTipCap: uint256.NewInt(keyedNonceProbeTipCap),
		},
		makeFrames(),
	)

	if err := legacy.SignPayload(chainID, privKey); err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, err
	}

	legacyTx := txtypes.NewTx(legacy)
	legacyRaw, err = legacyTx.MarshalBinary()
	if err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, err
	}

	keyedTx := txtypes.NewTx(keyed)
	keyedRaw, err = keyedTx.MarshalBinary()
	if err != nil {
		return nil, common.Hash{}, nil, common.Hash{}, err
	}

	return legacyRaw, legacyTx.Hash(), keyedRaw, keyedTx.Hash(), nil
}

// classifyProbeRPCError separates node-level JSON-RPC transaction rejections from
// transport/infrastructure failures (network errors, timeouts, method-not-found,
// internal errors, or rate limits).
func classifyProbeRPCError(err error) (rpc.Error, error) {
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) {
		return nil, err
	}

	switch rpcErr.ErrorCode() {
	case -32601, -32603, -32005:
		return nil, err
	default:
		return rpcErr, nil
	}
}

// isFrameTxUnsupportedError reports whether the baseline (empty nonce_keys) Type 0x06
// probe failed because frame transactions are not active or decodable yet.
func isFrameTxUnsupportedError(rpcErr rpc.Error) bool {
	if rpcErr.ErrorCode() == -32602 {
		return true
	}

	msg := strings.ToLower(rpcErr.Error())
	for _, needle := range []string{
		"not supported",
		"unsupported",
		"not enabled",
		"not active",
		"unknown transaction type",
		"invalid transaction type",
		"unknown tx type",
		"invalid tx type",
		"failed to decode",
		"invalid params",
		"rlp:",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}

	return false
}

// isKeyedNonceRejectedError reports whether the keyed-nonce probe was rejected because
// EIP-8250 keyed nonces are disabled or fail decode/static validation.
func isKeyedNonceRejectedError(rpcErr rpc.Error) bool {
	if rpcErr.ErrorCode() == -32602 {
		return true
	}

	msg := strings.ToLower(rpcErr.Error())
	for _, needle := range []string{
		"nonce_key",
		"noncekey",
		"keyed nonce",
		"eip-8250",
		"eip8250",
		"must be empty",
		"too many elements",
		"not enabled",
		"not supported",
		"unsupported",
		"not active",
		"failed to decode",
		"invalid params",
		"rlp:",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}

	return false
}

// sameFrameProbeError reports whether the baseline and keyed probes failed with the
// same RPC code and message (after normalizing per-transaction hashes).
func sameFrameProbeError(legacyErr, keyedErr rpc.Error, legacyHash, keyedHash common.Hash) bool {
	if legacyErr.ErrorCode() != keyedErr.ErrorCode() {
		return false
	}

	return normalizeProbeErrorMsg(legacyErr.Error(), legacyHash) == normalizeProbeErrorMsg(keyedErr.Error(), keyedHash)
}

func normalizeProbeErrorMsg(msg string, txHash common.Hash) string {
	lower := strings.TrimSpace(strings.ToLower(msg))
	if txHash != (common.Hash{}) {
		hexWithPrefix := strings.ToLower(txHash.Hex())
		lower = strings.ReplaceAll(lower, hexWithPrefix, "<txhash>")
		lower = strings.ReplaceAll(lower, strings.TrimPrefix(hexWithPrefix, "0x"), "<txhash>")
	}

	return lower
}

// isPostDecodeFrameRejection reports whether the keyed-nonce rejection clearly came from
// post-decode balance, fee, or validation-prefix checks rather than static rejection.
func isPostDecodeFrameRejection(rpcErr rpc.Error) bool {
	msg := strings.ToLower(rpcErr.Error())
	for _, needle := range []string{
		"insufficient funds",
		"insufficient balance",
		"below the max fee",
		"exceeds balance",
		"validation prefix",
		"validation-prefix",
		"failed validation",
		"gas too low",
		"underpriced",
		"base fee",
		"max fee per gas less than",
		"reverted",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}

	return false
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
