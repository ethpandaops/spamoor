package frametxlean

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txbuilder"
	"github.com/ethpandaops/spamoor/txtypes"
	"github.com/ethpandaops/spamoor/txtypes/leansphincs"
)

// Domains separating what is derived from an owner wallet's private key: the
// leanSPHINCS seed, the CREATE2 salt of its account and the ECDSA key of the EOA it
// migrates.
var (
	keySeedDomain             = []byte("frametx-lean/key-seed/v1")
	accountSaltDomain         = []byte("frametx-lean/account/v1")
	initcodeAccountSaltDomain = []byte("frametx-lean/initcode-account/v1")
	migrantKeyDomain          = []byte("frametx-lean/migrant-eoa/v1")
)

const (
	// contractCallGas is added to a plain transfer's gas when the recipient is an
	// account: its code runs, and stops after comparing the caller.
	contractCallGas = 10_000
	// migrationGas is the gas limit of the transaction that migrates an EOA: the
	// EIP-7702 authorization, one new storage slot and SETSELFDELEGATE, with room for
	// the state gas of the delegation and the slot.
	migrationGas = 1_000_000

	// accountCheckAttempts and accountCheckInterval bound the wait for a node to see
	// the block that created an account.
	accountCheckAttempts = 15
	accountCheckInterval = 2 * time.Second
)

// account is one post-quantum account together with the child wallet that creates and
// funds it, and its leanSPHINCS key.
//
// The key and the account's address are deterministic in the owner wallet, so a
// restarted scenario finds its accounts again and has nothing to resume.
type account struct {
	logger logrus.FieldLogger

	// owner is the spamoor child wallet that creates and tops up the account.
	owner *spamoor.Wallet
	// wallet tracks the account itself (nonce, balance, confirmations) in the tx pool.
	// spamoor wallets need an ECDSA key, but the account is authenticated with
	// leanSPHINCS: the key here is the owner's, or the one a migrated EOA lost its use
	// of.
	wallet  *spamoor.Wallet
	address common.Address

	key *leansphincs.Key

	// slot holds the account's one place in the frame mempools, which admit a single
	// pending transaction per sender.
	slot chan struct{}
	// fundMu serialises top-ups of this account.
	fundMu sync.Mutex
}

func newAccount(logger logrus.FieldLogger, owner *spamoor.Wallet) *account {
	return &account{
		logger: logger.WithField("owner", owner.GetAddress().Hex()),
		owner:  owner,
		slot:   make(chan struct{}, 1),
	}
}

// publicKey returns the 40-byte leanSPHINCS public key (PK.seed || PK.root) stored
// across slots 0 and 1 and tested with HASCLAIM against LEANSPHINCS_VERIFIER (0x81a3).
func (a *account) publicKey() [leansphincs.PublicKeySize]byte {
	return a.key.PublicKey()
}

// deriveKey derives the account's leanSPHINCS key from its owner. It builds the key's
// top tree, which takes a moment.
func (a *account) deriveKey() error {
	seed := crypto.Keccak256(keySeedDomain, crypto.FromECDSA(a.owner.GetPrivateKey()))

	key, err := leansphincs.NewKey(seed)
	if err != nil {
		return err
	}

	a.key = key

	return nil
}

// prepare creates the account if it does not exist yet, checks that it holds this
// owner's key, registers its tracking wallet and funds it.
func (a *account) prepare(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int) error {
	var (
		trackerKey = a.owner.GetPrivateKey()
		err        error
	)

	switch s.options.AccountMode {
	case AccountModeMigrate:
		trackerKey, err = a.migrate(ctx, s, client, feeCap, tipCap)
	case AccountModeInitcode:
		err = a.deployInitcode(ctx, s, client, feeCap, tipCap)
	default:
		err = a.deploy(ctx, s, client, feeCap, tipCap)
	}

	if err != nil {
		return err
	}

	a.logger = a.logger.WithField("account", a.address.Hex())

	if err := a.check(ctx, s, client); err != nil {
		return err
	}

	a.wallet, err = s.trackWallet(trackerKey, a.address)
	if err != nil {
		return err
	}

	if err := a.wallet.UpdateWallet(ctx, client, true); err != nil {
		return fmt.Errorf("sync account: %w", err)
	}

	return a.topUp(ctx, s, client, feeCap, tipCap)
}

// deploy creates the account through the CREATE2 factory with its own copy of the
// account code.
func (a *account) deploy(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int) error {
	initcode, err := deployInitcode(a.publicKey())
	if err != nil {
		return err
	}

	salt := crypto.Keccak256Hash(accountSaltDomain, a.owner.GetAddress().Bytes())

	addr, tx, err := s.walletPool.GetDeploymentFactory().GetContractDeployment(ctx, initcode, salt, client, a.owner, feeCap, tipCap, false)
	if err != nil {
		return fmt.Errorf("prepare account deployment: %w", err)
	}

	a.address = addr

	if tx == nil {
		return nil
	}

	if err := s.sendAndCheck(ctx, a.owner, tx, client, "account deployment"); err != nil {
		return err
	}

	a.logger.WithField("account", addr.Hex()).Infof("deployed post-quantum account (%s)", s.options.AccountMode)

	return nil
}

// deployInitcode creates the account through the CREATE2 factory using EIP-7851
// SETSELFDELEGATE in initcode (EIPs#12947), depositing only the 23-byte 0xef0101
// delegation indicator pointing at s.template.
func (a *account) deployInitcode(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int) error {
	initcode, err := initcodeAccountInitcode(a.publicKey(), s.template)
	if err != nil {
		return err
	}

	salt := crypto.Keccak256Hash(initcodeAccountSaltDomain, a.owner.GetAddress().Bytes())

	addr, tx, err := s.walletPool.GetDeploymentFactory().GetContractDeployment(ctx, initcode, salt, client, a.owner, feeCap, tipCap, false)
	if err != nil {
		return fmt.Errorf("prepare initcode-delegated account deployment: %w", err)
	}

	a.address = addr

	if tx == nil {
		return nil
	}

	if err := s.sendAndCheck(ctx, a.owner, tx, client, "initcode-delegated account deployment"); err != nil {
		return err
	}

	a.logger.WithField("account", addr.Hex()).Infof("deployed post-quantum account (%s)", s.options.AccountMode)

	return nil
}

// migrate turns an EOA into the account: the EOA delegates to the migrator with
// EIP-7702 and calls itself, which stores the key and transitions its delegation
// indicator to 0xef0101 || template via EIP-7851 SETSELFDELEGATE. It returns the EOA's
// ECDSA key, which is of no use on the chain once ECDSA is disabled.
func (a *account) migrate(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int) (*ecdsa.PrivateKey, error) {
	eoaKey, err := crypto.ToECDSA(crypto.Keccak256(migrantKeyDomain, crypto.FromECDSA(a.owner.GetPrivateKey())))
	if err != nil {
		return nil, fmt.Errorf("derive the EOA to migrate: %w", err)
	}

	a.address = crypto.PubkeyToAddress(eoaKey.PublicKey)

	code, err := client.GetCodeAt(ctx, a.address)
	if err != nil {
		return nil, fmt.Errorf("read code of %s: %w", a.address.Hex(), err)
	}

	// An earlier run migrated it already to our template. A leftover ECDSA-enabled
	// delegation (0xef0100) means migration did not complete and the EOA's key still
	// controls it, whereas an ECDSA-disabled delegation to a different target cannot be
	// re-migrated with ECDSA.
	wantCode := ecdsaDisabledDelegation(s.template)
	if bytes.Equal(code, wantCode) {
		return eoaKey, nil
	}

	if bytes.HasPrefix(code, ecdsaDisabledPrefix) {
		return nil, fmt.Errorf("account %s already has ECDSA-disabled delegation %x, expected %x", a.address.Hex(), code, wantCode)
	}

	if len(code) > 0 && !bytes.HasPrefix(code, txtypes.DelegationPrefix) {
		return nil, fmt.Errorf("account %s has unexpected contract code (%d bytes)", a.address.Hex(), len(code))
	}

	eoa, err := s.trackWallet(eoaKey, a.address)
	if err != nil {
		return nil, err
	}

	if err := eoa.UpdateWallet(ctx, client, true); err != nil {
		return nil, fmt.Errorf("sync EOA: %w", err)
	}

	// The EOA pays for its own migration.
	if eoa.GetBalance().Cmp(s.accountRefillWei) < 0 {
		if err := a.fund(ctx, s, client, feeCap, tipCap, eoa.GetBalance().Sign() == 0 && eoa.GetNonce() == 0); err != nil {
			return nil, err
		}

		if err := eoa.UpdateWallet(ctx, client, true); err != nil {
			return nil, fmt.Errorf("sync EOA: %w", err)
		}
	}

	// The sender is also the authority, so the authorization carries the nonce the
	// account has once the transaction's own nonce is consumed.
	auth, err := txtypes.SignAuthorization(txtypes.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(s.walletPool.GetChainId()),
		Address: s.migrator,
		Nonce:   eoa.GetNonce() + 1,
	}, eoaKey)
	if err != nil {
		return nil, fmt.Errorf("sign migration authorization: %w", err)
	}

	to := a.address

	txData, err := txbuilder.SetCodeTx(&txbuilder.TxMetadata{
		GasFeeCap: uint256.MustFromBig(feeCap),
		GasTipCap: uint256.MustFromBig(tipCap),
		Gas:       migrationGas,
		To:        &to,
		Value:     uint256.NewInt(0),
		Data:      migrateCalldata(a.publicKey(), s.template),
		AuthList:  []txtypes.SetCodeAuthorization{auth},
	})
	if err != nil {
		return nil, fmt.Errorf("build migration tx: %w", err)
	}

	tx, err := eoa.BuildSetCodeTx(txData)
	if err != nil {
		return nil, fmt.Errorf("sign migration tx: %w", err)
	}

	if err := s.sendAndCheck(ctx, eoa, tx, client, "EOA migration"); err != nil {
		return nil, err
	}

	a.logger.WithField("account", a.address.Hex()).Info("migrated EOA to a post-quantum account")

	return eoaKey, nil
}

// check verifies that the account has the expected code (deployed account bytecode or
// EIP-7851 0xef0101 delegation to the template) and stores this owner's key.
// The transaction that created the account may have confirmed on another node a moment
// ago, so a failing check is repeated for a while before it counts.
func (a *account) check(ctx context.Context, s *Scenario, client *spamoor.Client) error {
	var err error

	for range accountCheckAttempts {
		if err = a.checkOnce(ctx, s, client); err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(accountCheckInterval):
		}
	}

	return err
}

func (s *Scenario) expectedAccountCode() ([]byte, error) {
	if s.options.AccountMode == AccountModeMigrate || s.options.AccountMode == AccountModeInitcode {
		return ecdsaDisabledDelegation(s.template), nil
	}

	return accountRuntimeCode()
}

func (a *account) checkOnce(ctx context.Context, s *Scenario, client *spamoor.Client) error {
	wantCode, err := s.expectedAccountCode()
	if err != nil {
		return err
	}

	code, err := client.GetCodeAt(ctx, a.address)
	if err != nil {
		return fmt.Errorf("read code of %s: %w", a.address.Hex(), err)
	}

	if !bytes.Equal(code, wantCode) {
		return fmt.Errorf("account %s does not have expected code (got %d bytes, want %d bytes)", a.address.Hex(), len(code), len(wantCode))
	}

	want0, want1 := keySlots(a.publicKey())

	stored0, err := client.GetStorageAt(ctx, a.address, keySlot0)
	if err != nil {
		return fmt.Errorf("read key slot 0 of %s: %w", a.address.Hex(), err)
	}

	if stored0 != want0 {
		return fmt.Errorf("account %s holds key slot 0 = %s, want %s", a.address.Hex(), stored0.Hex(), want0.Hex())
	}

	stored1, err := client.GetStorageAt(ctx, a.address, keySlot1)
	if err != nil {
		return fmt.Errorf("read key slot 1 of %s: %w", a.address.Hex(), err)
	}

	if stored1 != want1 {
		return fmt.Errorf("account %s holds key slot 1 = %s, want %s", a.address.Hex(), stored1.Hex(), want1.Hex())
	}

	return nil
}

// topUp funds the account from its owner when it is below the refill threshold. The
// tracked balance does not follow what frame transactions cost, so it is read from the
// chain before deciding.
func (a *account) topUp(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int) error {
	a.fundMu.Lock()
	defer a.fundMu.Unlock()

	balance, err := client.GetBalanceAt(ctx, a.address)
	if err != nil {
		return fmt.Errorf("read balance of %s: %w", a.address.Hex(), err)
	}

	a.wallet.SetBalance(balance)

	if balance.Cmp(s.accountRefillWei) >= 0 {
		return nil
	}

	if err := a.fund(ctx, s, client, feeCap, tipCap, false); err != nil {
		return err
	}

	a.wallet.SetBalance(new(big.Int).Add(balance, s.accountFundWei))

	return nil
}

// fund sends the funding amount from the owner to the account. isEmpty says that the
// account does not exist yet, which a transfer pays state gas for.
func (a *account) fund(ctx context.Context, s *Scenario, client *spamoor.Client, feeCap, tipCap *big.Int, isEmpty bool) error {
	to := a.address

	txData, err := txbuilder.DynFeeTx(&txbuilder.TxMetadata{
		GasFeeCap: uint256.MustFromBig(feeCap),
		GasTipCap: uint256.MustFromBig(tipCap),
		Gas:       s.walletPool.FundingGasFor(isEmpty) + contractCallGas,
		To:        &to,
		Value:     uint256.MustFromBig(s.accountFundWei),
	})
	if err != nil {
		return fmt.Errorf("build funding tx: %w", err)
	}

	tx, err := a.owner.BuildDynamicFeeTx(txData)
	if err != nil {
		return fmt.Errorf("sign funding tx: %w", err)
	}

	if err := s.sendAndCheck(ctx, a.owner, tx, client, "account funding"); err != nil {
		return err
	}

	a.logger.Debugf("funded account with %s wei", s.accountFundWei.String())

	return nil
}

// trackWallet registers a wallet for an address the scenario sends from, so the tx pool
// tracks its nonce and confirmations.
func (s *Scenario) trackWallet(key *ecdsa.PrivateKey, address common.Address) (*spamoor.Wallet, error) {
	tracker := spamoor.NewWallet(key, address)
	tracker.SetChainId(s.walletPool.GetChainId())

	wallet := s.walletPool.GetTxPool().RegisterWallet(tracker, s.walletPool.GetContext())
	if wallet == nil {
		return nil, fmt.Errorf("register wallet %s: scenario context is done", address.Hex())
	}

	return wallet, nil
}

// sendAndCheck sends a setup transaction and waits for it to succeed.
func (s *Scenario) sendAndCheck(ctx context.Context, wallet *spamoor.Wallet, tx *txtypes.Transaction, client *spamoor.Client, what string) error {
	receipt, err := s.walletPool.GetTxPool().SendAndAwaitTransaction(ctx, wallet, tx, &spamoor.SendTransactionOptions{
		Client:      client,
		ClientGroup: s.options.ClientGroup,
		Rebroadcast: true,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if receipt == nil || receipt.Status != txtypes.ReceiptStatusSuccessful {
		return fmt.Errorf("%s reverted (tx %s)", what, tx.Hash().Hex())
	}

	return nil
}
