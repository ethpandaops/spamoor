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
	p256VerifyGas        = 30_000
	frameSelfDelegateGas = 50_000
	frameRequireTagGas   = 50_000
	pureVerifierProofGas = 60_000
	frameTransferGas     = 30_000
	ecdsaRefusedTxGas    = 100_000
	ecdsaSelfTxMinGas    = 150_000
	eoaSweepGas          = 21_000
	setCodeEmptyMinGas   = 200_000
	setCodeCallMinGas    = 500_000
	txReceiptAwait       = 3 * time.Minute
)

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
// transaction from key.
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

	if err := client.SendRawTransaction(ctx, raw); err != nil {
		return nil, err
	}

	receipt, err := s.awaitReceipt(ctx, client, tx.Hash())
	if err != nil {
		return nil, err
	}

	if receipt.Status != txtypes.ReceiptStatusSuccessful {
		return receipt, fmt.Errorf("transaction %s failed in block %v", tx.Hash(), receipt.BlockNumber)
	}

	return receipt, s.awaitBlock(ctx, client, receipt.BlockNumber.Uint64())
}

// sweepEOABalance performs a best-effort ETH sweep from an undelegated throwaway EOA back
// to recipient so long-running scenarios do not leak wallet funds.
func (s *Scenario) sweepEOABalance(ctx context.Context, client *spamoor.Client, key *ecdsa.PrivateKey, recipient common.Address) {
	account := crypto.PubkeyToAddress(key.PublicKey)

	balance, err := client.GetBalanceAt(ctx, account)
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

	nonce, err := client.GetNonceAt(ctx, account, nil)
	if err != nil {
		return
	}

	value := new(big.Int).Sub(balance, cost)

	tx, raw, err := buildSignedECDSATx(s.walletPool.GetChainId(), key, nonce, recipient, value, nil, eoaSweepGas, feeCap, tipCap)
	if err != nil {
		return
	}

	if err := client.SendRawTransaction(ctx, raw); err != nil {
		s.logger.Debugf("sweep EOA %s failed: %v", account, err)
		return
	}

	_, _ = s.awaitReceipt(ctx, client, tx.Hash())
}

// buildRotateFrameTx builds a signed EIP-8141 frame transaction authenticated by a
// P-256 PROOF frame that:
//   - Frame 0 (PROOF): P256Verifier proof over the canonical signature hash
//   - Frame 1 (VERIFY): SelfVerifyFrame checking HASCLAIM(P256Verifier, slot 0, sig_hash)
//   - Frame 2 (SENDER): calls sender with SETSELFDELEGATE(newDelegate) (commits at end of frame 2)
//   - Frame 3 (SENDER): calls sender with requireTag(expectedTag) to prove frame 2's
//     deferred write already took effect before frame 3 executed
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
	rotate := txtypes.UserOpFrame(&sender, nil, setSelfDelegateCalldata(newDelegate), txtypes.FrameLimits{Execution: frameSelfDelegateGas})
	checkTag := txtypes.UserOpFrame(&sender, nil, requireTagCalldata(expectedTag), txtypes.FrameLimits{Execution: frameRequireTagGas})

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

func (s *Scenario) awaitReceipt(ctx context.Context, client *spamoor.Client, hash common.Hash) (*txtypes.Receipt, error) {
	waitCtx, cancel := context.WithTimeout(ctx, txReceiptAwait)
	defer cancel()

	for {
		receipt, err := client.GetTransactionReceipt(waitCtx, hash)
		if err == nil && receipt != nil {
			return receipt, nil
		}

		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("transaction %s not included: %w", hash, waitCtx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}
