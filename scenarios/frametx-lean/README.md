# Post-Quantum Frame Transactions (`frametx-lean`)

Send [EIP-8141](https://eips.ethereum.org/EIPS/eip-8141) frame transactions from accounts that
authenticate with 160-bit **leanSPHINCS**, the post-quantum signature scheme the protocol verifies
natively.

Every transaction leads with a `PROOF` frame for `LEANSPHINCS_VERIFIER` (`0x81a3`, 23,500 gas;
23,600 with entry access) carrying the 40-byte public key, 40 zero bytes standing for the wide
`SHAKE256/320` signature hash, and the 6,772-byte leanSPHINCS signature (6,854 bytes total). The
account's `VERIFY` frame never sees the signature: it assembles the 82-byte claim from slots 0 and
1, asks `HASCLAIM` whether that claim was proven, and approves.

```
frame 0  PROOF   target=0x81a3   data = 0x2828 || pk[40] || bytes40(0) || sig[6772]
frame 1  VERIFY  target=account  self_verify
frame 2… SENDER                  the frames of the selected shape
```

The frames after the proof are the shapes of the [`frametx`](../frametx/README.md) scenario, which
keeps sending the same shapes from plain wallets through the default code.

## Usage

```bash
spamoor frametx-lean [flags]
```

## Accounts

Each child wallet owns one account. The account's key and address are derived from the wallet, so a
rerun finds its accounts again. `--account-mode` selects how an account comes to run the account
code ([`account.geas`](account.geas)):

| Mode | How | What it exercises |
|---|---|---|
| `deploy` (default) | CREATE2 with initcode that stores the 40-byte key across slots 0 and 1 and returns the account code | EIP-8141 only |
| `migrate` | An EOA delegates to a migrator with EIP-7702 and calls itself; the migrator stores slots 0 and 1 and terminates with `SETSELFDELEGATE` (`0xa7`, 100 + 9,000 gas) to write `0xef0101 \|\| template` | EIP-7851 migration of an EOA to a post-quantum account |
| `initcode` | CREATE2 with initcode that stores slots 0 and 1 and terminates with `SETSELFDELEGATE` (`0xa7`, 100 gas in initcode, `EIPs#12947`) to deposit the 23-byte `0xef0101 \|\| template` indicator directly | EIP-7851 counterfactual post-quantum deployment |

A migrated EOA is derived from its owner wallet and is not one of the pool's wallets: once
`SETSELFDELEGATE` transitions its code to `0xef0101 || template`, its ECDSA key can no longer
send transactions.

The owner wallet funds its account with `--account-fund` ETH and tops it up when it drops below
`--account-refill`; the account pays for its own frame transactions. When the scenario ends, each
account returns its balance to its owner with one more frame transaction (`--sweep`), which leaves
only what that transaction's fee budget refunds. A balance that could not be returned stays in the
account for the next run with the same wallets.

## Cost

Under `EIPs#12973`, the floor prices the 6,772-byte protocol-verifier signature at 48 gas/byte and
the remaining frame bytes (including the 82-byte claim) at 64 gas/byte, so every transaction
accounts for roughly 345,000 gas whatever its frames do, and costs accordingly. Signing takes tens
of milliseconds per transaction, and deriving a key takes a moment once per account at startup.

An account has one transaction in flight at a time, so the wallet count bounds the transactions per
block.

## Configuration

### Base Settings (required)
- `--privkey` - Private key of the sending wallet
- `--rpchost` - RPC endpoint(s) to send transactions to

### Volume Control (either -c or -t required)
- `-c, --count` - Total number of transactions to send
- `-t, --throughput` - Transactions to send per slot (default: 5)
- `--max-pending` - Maximum number of pending transactions (default: one per account)

### Account Settings
- `--account-mode` - `deploy` (default), `migrate`, or `initcode`
- `--account-fund` - ETH an owner wallet sends to its account per top-up (default: 1)
- `--account-refill` - Account balance in ETH below which it is topped up (default: 0.25)
- `--sweep` - Return the accounts' balances to their owners when the scenario ends (default: true)

### Frame Settings
- `--shapes` - Weighted list of frame shapes, as in `frametx` (default: `self-verify,transfer`)
- `--envelope` - Protocol extension set: `auto` (default), `full`, `keyed`, `base`
- `--frames-per-tx` - Number of user operation frames for the `batch` shape (default: 4)
- `--user-op-gas` - Execution gas limit per user operation frame (default: 30000)
- `--verify-gas` - Execution gas limit for the account's validation frame (default: 25000)
- `--state-gas` - Additional state gas budget per user operation frame (default: 0)
- `--expiry-offset` - Seconds ahead of now for the `expiry` shape's deadline (default: 600)
- `--verify-frames` - Check per-frame receipt statuses against each shape (default: true)
- `--skip-mempool-check` - Skip the local public-mempool policy check before sending

### Transaction Settings
- `--basefee` - Max fee per gas in gwei (default: 20)
- `--tipfee` - Max tip per gas in gwei (default: 2)
- `--amount` - Transfer amount per value-bearing frame in gwei (default: 20)
- `--random-amount` - Use random amounts, with `--amount` as the limit (default: true)
- `--random-target` - Send to random, non-existent target addresses
- `--data` - Call data for user operation frames
- `--rebroadcast` - Enable the reliable rebroadcast system (default: 1)

### Wallet Management
- `--max-wallets` - Maximum number of child wallets, each owning one account

### Client Settings
- `--client-group` - Client group to use for sending transactions

### Debug Options
- `-v, --verbose` - Enable verbose output
- `--log-txs` - Log all submitted transactions
- `--timeout` - Scenario timeout, e.g. `1h` or `30m`

## Example

```bash
# 5 post-quantum transfers per slot from deployed accounts
spamoor frametx-lean -p "<PRIVKEY>" -h http://rpc-host:8545 -t 5

# the same from migrated EOAs
spamoor frametx-lean -p "<PRIVKEY>" -h http://rpc-host:8545 -t 5 --account-mode migrate

# the same using EIP-7851 initcode SETSELFDELEGATE
spamoor frametx-lean -p "<PRIVKEY>" -h http://rpc-host:8545 -t 5 --account-mode initcode
```

## The signature scheme

The signer is [`txtypes/leansphincs`](../../txtypes/leansphincs), an implementation of 160-bit
leanSPHINCS (`ethereum/lean-sphincs@27c690a4` / `leanEthereum/leanVM@bindings-v0.25.0`), tested
byte-for-byte against the crate's known-answer vectors. A standard key signs at most 130,687
requests; the scenario does not count them.
