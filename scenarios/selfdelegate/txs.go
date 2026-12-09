package selfdelegate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

const (
	p256VerifyGas            = 30_000
	frameSelfDelegateGas     = 50_000
	frameRequireTagGas       = 50_000
	frameStorageSetStateGas  = txtypes.StateBytesPerStorageSet * txtypes.CostPerStateByte
	pureVerifierProofGas     = 60_000
	frameTransferGas         = 30_000
	ecdsaRefusedTxGas        = 100_000
	ecdsaSelfTxMinGas        = 150_000
	eoaSweepGas              = 21_000
	txIntrinsicBaseGas       = 21_000
	setCodePerAuthLegacyGas  = 25_000
	setCodePerAuthRegularGas = 7_500
	setCodeEmptyHeadroom     = 50_000
	setCodeCallHeadroom      = 200_000
	setCodeLegacyEmptyMinGas = 100_000
	setCodeLegacyCallMinGas  = 300_000
	txReceiptAwait           = 3 * time.Minute
	sweepTimeout             = 30 * time.Second
)

// setCodeGasFloor returns a safe minimum gas limit for an EIP-7702 SetCode transaction
// with authCount authorizations, dynamically incorporating EIP-8037 state gas when
// cpsb > 0 (matching scenarios/setcodetx). This prevents under-estimation on RPC nodes
// that ignore authorizationList during eth_estimateGas.
func setCodeGasFloor(authCount uint64, hasData bool, cpsb uint64) uint64 {
	if authCount == 0 {
		return 0
	}

	var perAuth uint64
	if cpsb > 0 {
		perAuth = setCodePerAuthRegularGas + (spamoor.AuthorizationCreationSize+spamoor.AccountCreationSize)*cpsb
	} else {
		perAuth = setCodePerAuthLegacyGas
	}

	intrinsic := txIntrinsicBaseGas + authCount*perAuth

	if hasData {
		// Cover delegated contract execution plus up to two cold storage slot writes
		// (e.g. setTwiceCalldata writes slots 1 and 2).
		storageStateGas := uint64(2) * txtypes.StateBytesPerStorageSet * cpsb
		floor := intrinsic + setCodeCallHeadroom + storageStateGas
		if cpsb == 0 && floor < setCodeLegacyCallMinGas {
			return setCodeLegacyCallMinGas
		}

		return floor
	}

	floor := intrinsic + setCodeEmptyHeadroom
	if cpsb == 0 && floor < setCodeLegacyEmptyMinGas {
		return setCodeLegacyEmptyMinGas
	}

	return floor
}

// ecrecoverInput builds a valid 128-byte input (hash || v || r || s) for the
// ecRecover precompile signed by key.
func ecrecoverInput(key *ecdsa.PrivateKey) ([]byte, error) {
	digest := make([]byte, 32)
	if _, err := rand.Read(digest); err != nil {
		return nil, err
	}

	sig, err := crypto.Sign(digest, key)
	if err != nil {
		return nil, err
	}

	input := make([]byte, 0, 128)
	input = append(input, digest...)
	input = append(input, common.LeftPadBytes([]byte{sig[64] + 27}, 32)...)
	input = append(input, sig[:64]...)

	return input, nil
}

// invalidEcrecoverInput builds a 128-byte ecRecover input whose ECDSA recovery fails
// (v=27, r=0, s=0), exercising the EIP-8151 rule that recovery failure charges only
// BASE_GAS (3000) with no code-check fee.
func invalidEcrecoverInput() []byte {
	input := make([]byte, 128)
	input[0] = 0x42
	input[63] = 27

	return input
}

// generateP256Key returns a fresh P-256 private key and its EIP-8141 P256Verifier
// signer hash (left-padded 20-byte P256Signer address).
func generateP256Key() (*ecdsa.PrivateKey, common.Hash, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, common.Hash{}, err
	}

	signer := common.BytesToHash(txtypes.P256Signer(key.X, key.Y).Bytes())

	return key, signer, nil
}

func (s *Scenario) fees(client *spamoor.Client) (*uint256.Int, *uint256.Int, error) {
	baseFeeWei, tipFeeWei := spamoor.ResolveFees(s.options.BaseFee, s.options.TipFee, s.options.BaseFeeWei, s.options.TipFeeWei)

	feeCap, tipCap, err := s.walletPool.GetSuggestedFees(client, baseFeeWei, tipFeeWei)
	if err != nil {
		return nil, nil, err
	}

	return uint256.MustFromBig(feeCap), uint256.MustFromBig(tipCap), nil
}

// buildSignedECDSATx constructs and signs an EIP-1559 transaction from key.
func buildSignedECDSATx(chainID *big.Int, key *ecdsa.PrivateKey, nonce uint64, to common.Address, value *big.Int, data []byte, gas uint64, feeCap, tipCap *uint256.Int) (*txtypes.Transaction, []byte, error) {
	if value == nil {
		value = new(big.Int)
	}

	tx := txtypes.NewTx(&txtypes.DynamicFeeTx{
		ChainID:   new(big.Int).Set(chainID),
		Nonce:     nonce,
		GasTipCap: tipCap.ToBig(),
		GasFeeCap: feeCap.ToBig(),
		Gas:       gas,
		To:        &to,
		Value:     value,
		Data:      data,
	})

	signed, err := txtypes.SignTx(tx, chainID, key)
	if err != nil {
		return nil, nil, fmt.Errorf("signing ECDSA tx: %w", err)
	}

	raw, err := signed.MarshalNetwork()
	if err != nil {
		return nil, nil, fmt.Errorf("encoding ECDSA tx: %w", err)
	}

	return signed, raw, nil
}

// prepareECDSATx fetches fees and signs an ECDSA tx without submitting it, so callers
// testing RPC refusal can separate local preparation errors from node rejection.
func (s *Scenario) prepareECDSATx(client *spamoor.Client, key *ecdsa.PrivateKey, nonce uint64, to common.Address, value *big.Int, data []byte, gas uint64) (*txtypes.Transaction, []byte, error) {
	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return nil, nil, fmt.Errorf("getting fees: %w", err)
	}

	return buildSignedECDSATx(s.walletPool.GetChainId(), key, nonce, to, value, data, gas, feeCap, tipCap)
}

// sendECDSAAndAwait estimates gas, signs, submits, and awaits a self-signed ECDSA
// transaction from key via TxPool.WatchTransaction.
func (s *Scenario) sendECDSAAndAwait(ctx context.Context, client *spamoor.Client, key *ecdsa.PrivateKey, nonce uint64, to common.Address, value *big.Int, data []byte) (*txtypes.Receipt, error) {
	from := crypto.PubkeyToAddress(key.PublicKey)

	est, err := client.EstimateGas(ctx, ethereum.CallMsg{
		From:  from,
		To:    &to,
		Value: value,
		Data:  data,
	})
	if err != nil {
		return nil, fmt.Errorf("estimating ECDSA tx gas: %w", err)
	}

	gas := max(est*3/2+20_000, ecdsaSelfTxMinGas)

	tx, raw, err := s.prepareECDSATx(client, key, nonce, to, value, data, gas)
	if err != nil {
		return nil, err
	}

	receipt, err := s.sendRawAndAwait(ctx, client, tx, raw)
	if err != nil {
		return nil, err
	}

	if receipt.Status != txtypes.ReceiptStatusSuccessful {
		return receipt, fmt.Errorf("transaction %s failed in block %v", tx.Hash(), receipt.BlockNumber)
	}

	return receipt, s.awaitBlock(ctx, client, receipt.BlockNumber.Uint64())
}

// sweepEOABalance performs a best-effort ETH sweep from an undelegated throwaway EOA back
// to recipient using a bounded cleanup context derived from WithoutCancel so shutdown or
// timeout does not permanently strand ETH.
func (s *Scenario) sweepEOABalance(ctx context.Context, client *spamoor.Client, key *ecdsa.PrivateKey, recipient common.Address) {
	sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepTimeout)
	defer cancel()

	account := crypto.PubkeyToAddress(key.PublicKey)

	balance, err := client.GetBalanceAt(sweepCtx, account)
	if err != nil || balance.Sign() <= 0 {
		return
	}

	feeCap, tipCap, err := s.fees(client)
	if err != nil {
		return
	}

	cost := new(big.Int).Mul(new(big.Int).SetUint64(eoaSweepGas), feeCap.ToBig())
	if balance.Cmp(cost) <= 0 {
		return
	}

	nonce, err := client.GetNonceAt(sweepCtx, account, nil)
	if err != nil {
		return
	}

	value := new(big.Int).Sub(balance, cost)

	tx, raw, err := buildSignedECDSATx(s.walletPool.GetChainId(), key, nonce, recipient, value, nil, eoaSweepGas, feeCap, tipCap)
	if err != nil {
		return
	}

	if _, err := s.sendRawAndAwait(sweepCtx, client, tx, raw); err != nil {
		s.logger.Debugf("sweep EOA %s failed: %v", account, err)
	}
}

// buildRotateFrameTx builds a signed EIP-8141 frame transaction authenticated by a
// P-256 PROOF frame that:
//   - Frame 0 (PROOF): P256Verifier proof over the canonical signature hash
//   - Frame 1 (VERIFY): SelfVerifyFrame checking HASCLAIM(P256Verifier, slot 0, sig_hash)
//   - Frame 2 (SENDER): calls sender with SETSELFDELEGATE(newDelegate) (commits at end of frame 2)
//   - Frame 3 (SENDER): calls sender with requireTag(expectedTag), asserting and recording
//     expectedTag in slot 6 to prove frame 2's deferred write took effect before frame 3 ran
func buildRotateFrameTx(
	extensions txtypes.FrameExtensions,
	chainID *big.Int,
	sender common.Address,
	nonce uint64,
	p256Key *ecdsa.PrivateKey,
	newDelegate common.Address,
	expectedTag byte,
	feeCap, tipCap *uint256.Int,
) (*txtypes.Transaction, []byte, error) {
	signer := common.BytesToHash(txtypes.P256Signer(p256Key.X, p256Key.Y).Bytes())

	proof, err := txtypes.ProtocolProofFrame(txtypes.P256Verifier, signer, common.Hash{}, false)
	if err != nil {
		return nil, nil, fmt.Errorf("building P-256 proof frame: %w", err)
	}

	verify := txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: p256VerifyGas})
	rotate := txtypes.UserOpFrame(&sender, nil, setSelfDelegateCalldata(newDelegate), txtypes.FrameLimits{
		Execution: frameSelfDelegateGas,
		State:     frameStorageSetStateGas,
	})
	checkTag := txtypes.UserOpFrame(&sender, nil, requireTagCalldata(expectedTag), txtypes.FrameLimits{
		Execution: frameRequireTagGas,
		State:     frameStorageSetStateGas,
	})

	frameTx := txtypes.NewFrameTxWithExtensions(
		extensions,
		uint256.MustFromBig(chainID),
		sender,
		nonce,
		txtypes.FrameFees{GasTipCap: tipCap, GasFeeCap: feeCap},
		[]*txtypes.Frame{proof, verify, rotate, checkTag},
	)

	if err := frameTx.SignProofP256(0, p256Key); err != nil {
		return nil, nil, fmt.Errorf("signing P-256 proof: %w", err)
	}

	if err := frameTx.ValidatePayload(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx payload: %w", err)
	}

	if err := frameTx.VerifyProofs(); err != nil {
		return nil, nil, fmt.Errorf("verifying frame tx proofs: %w", err)
	}

	if err := frameTx.ValidateMempoolPrefix(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx mempool prefix: %w", err)
	}

	tx := txtypes.NewTx(frameTx)

	raw, err := tx.MarshalNetwork()
	if err != nil {
		return nil, nil, fmt.Errorf("encoding frame tx: %w", err)
	}

	return tx, raw, nil
}

// buildVerifySetSelfDelegateFrameTx builds a signed EIP-8141 frame transaction whose
// VERIFY frame passes non-empty target calldata so delegate.geas attempts
// SETSELFDELEGATE inside the read-only VERIFY frame before calling APPROVE. Per
// EIP-7851 + EIP-8141, SETSELFDELEGATE must halt in the static VERIFY context and the
// transaction must be rejected.
func buildVerifySetSelfDelegateFrameTx(
	extensions txtypes.FrameExtensions,
	chainID *big.Int,
	sender common.Address,
	nonce uint64,
	p256Key *ecdsa.PrivateKey,
	target common.Address,
	feeCap, tipCap *uint256.Int,
) (*txtypes.Transaction, []byte, error) {
	signer := common.BytesToHash(txtypes.P256Signer(p256Key.X, p256Key.Y).Bytes())

	proof, err := txtypes.ProtocolProofFrame(txtypes.P256Verifier, signer, common.Hash{}, false)
	if err != nil {
		return nil, nil, fmt.Errorf("building P-256 proof frame: %w", err)
	}

	verify := txtypes.SelfVerifyFrame(txtypes.FrameLimits{Execution: p256VerifyGas + SetSelfDelegateGas})
	verify.Data = common.LeftPadBytes(target.Bytes(), 32)
	noop := txtypes.UserOpFrame(&sender, nil, pingCalldata(), txtypes.FrameLimits{Execution: frameTransferGas})

	frameTx := txtypes.NewFrameTxWithExtensions(
		extensions,
		uint256.MustFromBig(chainID),
		sender,
		nonce,
		txtypes.FrameFees{GasTipCap: tipCap, GasFeeCap: feeCap},
		[]*txtypes.Frame{proof, verify, noop},
	)

	if err := frameTx.SignProofP256(0, p256Key); err != nil {
		return nil, nil, fmt.Errorf("signing P-256 proof: %w", err)
	}

	if err := frameTx.ValidatePayload(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx payload: %w", err)
	}

	if err := frameTx.VerifyProofs(); err != nil {
		return nil, nil, fmt.Errorf("verifying frame tx proofs: %w", err)
	}

	if err := frameTx.ValidateMempoolPrefix(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx mempool prefix: %w", err)
	}

	tx := txtypes.NewTx(frameTx)

	raw, err := tx.MarshalNetwork()
	if err != nil {
		return nil, nil, fmt.Errorf("encoding frame tx: %w", err)
	}

	return tx, raw, nil
}

// buildPureVerifierFrameTx builds a signed EIP-8141 frame transaction for an empty-code
// EOA that leads with a contract-verifier PROOF frame (testing EELS #4140 pure-context
// STATICCALL rules) followed by a standard secp256k1 PROOF, default-code VERIFY, and a
// 1-wei transfer SENDER frame.
func buildPureVerifierFrameTx(
	extensions txtypes.FrameExtensions,
	chainID *big.Int,
	senderKey *ecdsa.PrivateKey,
	nonce uint64,
	contractVerifier common.Address,
	recipient common.Address,
	feeCap, tipCap *uint256.Int,
) (*txtypes.Transaction, []byte, error) {
	sender := crypto.PubkeyToAddress(senderKey.PublicKey)

	contractProof := txtypes.ProofFrame(contractVerifier, common.HexToHash("0x01"), common.Hash{}, nil, pureVerifierProofGas, false)
	ecdsaProof := txtypes.Secp256k1ProofFrame(sender)
	verify := txtypes.SelfVerifyFrame(txtypes.DefaultCodeVerifyLimits(true))
	transfer := txtypes.UserOpFrame(&recipient, uint256.NewInt(1), nil, txtypes.FrameLimits{Execution: frameTransferGas})

	frameTx := txtypes.NewFrameTxWithExtensions(
		extensions,
		uint256.MustFromBig(chainID),
		sender,
		nonce,
		txtypes.FrameFees{GasTipCap: tipCap, GasFeeCap: feeCap},
		[]*txtypes.Frame{contractProof, ecdsaProof, verify, transfer},
	)

	if err := frameTx.SignProof(1, senderKey); err != nil {
		return nil, nil, fmt.Errorf("signing secp256k1 proof: %w", err)
	}

	if err := frameTx.ValidatePayload(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx payload: %w", err)
	}

	if err := frameTx.VerifyProofs(); err != nil {
		return nil, nil, fmt.Errorf("verifying frame tx proofs: %w", err)
	}

	if err := frameTx.ValidateMempoolPrefix(); err != nil {
		return nil, nil, fmt.Errorf("validating frame tx mempool prefix: %w", err)
	}

	tx := txtypes.NewTx(frameTx)

	raw, err := tx.MarshalNetwork()
	if err != nil {
		return nil, nil, fmt.Errorf("encoding frame tx: %w", err)
	}

	return tx, raw, nil
}

// sendRawAndAwait submits a raw signed transaction from an unregistered throwaway key
// and awaits its confirmation through TxPool.WatchTransaction, falling back to a slow
// receipt check only if the pool is unavailable or misses an inclusion event.
func (s *Scenario) sendRawAndAwait(ctx context.Context, client *spamoor.Client, tx *txtypes.Transaction, raw []byte) (*txtypes.Receipt, error) {
	watchCtx, cancel := context.WithTimeout(ctx, txReceiptAwait)
	defer cancel()

	receiptCh := make(chan *txtypes.Receipt, 1)
	txHash := tx.Hash()

	var txpool *spamoor.TxPool
	if s.walletPool != nil {
		txpool = s.walletPool.GetTxPool()
	}

	if txpool != nil {
		txpool.WatchTransaction(watchCtx, txHash, func(_ *txtypes.Transaction, receipt *txtypes.Receipt) {
			if receipt == nil {
				return
			}

			select {
			case receiptCh <- receipt:
			default:
			}
		})
	}

	if err := client.SendRawTransaction(watchCtx, raw); err != nil {
		return nil, err
	}

	fallbackInterval := s.slotDuration()
	if txpool == nil {
		fallbackInterval = 2 * time.Second
	}

	ticker := time.NewTicker(fallbackInterval)
	defer ticker.Stop()

	for {
		select {
		case receipt := <-receiptCh:
			return receipt, nil
		case <-watchCtx.Done():
			return nil, fmt.Errorf("transaction %s not included: %w", txHash, watchCtx.Err())
		case <-ticker.C:
			receipt, err := client.GetTransactionReceipt(watchCtx, txHash)
			if err == nil && receipt != nil {
				return receipt, nil
			}
		}
	}
}
