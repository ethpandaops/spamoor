# PQ Registration Plugin

Sends [EIP-8483](https://eips.ethereum.org/EIPS/eip-8483) post-quantum registration requests to the validator and builder registration contracts. EIP-8483 is a draft, so this is a devnet-only plugin: it follows the contracts of [sys-asm#63](https://github.com/ethereum/sys-asm/pull/63) and has to change with them.

## Usage

```bash
spamoor --plugin ./plugins/pq-registration pq-registration [flags]
```

The scenario reads the fee from the contract, generates `--key-count` leanXMSS keys with valid proofs of possession, and sends them in turn. When it ends, it logs how many requests the contract queued and rejected. Transactions still pending when `--timeout` ends the run are not in those counts.

## Request kinds

`--kinds` is a weighted list. Each transaction takes the next kind of the resulting schedule.

| Kind | What it sends | What the contract does |
|---|---|---|
| `valid` | A key with a valid proof of possession | Verifies the proof and queues the request |
| `invalid-proof` | The same with the last byte of the proof changed | Does the whole verification, then reverts |
| `consolidation` | A source and a target validator, without a proof | Queues the request (validator contract only) |

The proof does not name the sender and the contract does not look for duplicates, so a key can be sent any number of times.

By default the BLS public keys are random and the consensus layer ignores the requests once it has looked them up. For requests it accepts, pass existing validators in `--pubkeys` and the key of their withdrawal address in `--wallet-privkeys`. **This replaces the validators' registrations with keys nobody can sign with.** Register their real keys again before the fork that switches to them.

## Configuration

### Volume
- `-c, --count` - Total number of transactions to send
- `-t, --throughput` - Transactions to send per slot (default: 10)
- `--max-pending` - Maximum number of pending transactions
- `--timeout` - Stop after this time (e.g. `30m`)

### Requests
- `--role` - Contract to send to: `validator` or `builder` (default: `validator`)
- `--kinds` - Weighted list of request kinds (default: `valid`)
- `--batch-size` - Requests per transaction, all of one kind. Above 1, a helper contract is deployed that makes one call per request and ignores the failed ones (default: 1)
- `--key-count` - Number of leanXMSS keys to generate at startup (default: 32)
- `--pubkeys` - Comma-separated BLS public keys to register for (default: random)
- `--sweep-threshold` - Sweep threshold of validator registrations, in ETH (default: 0)
- `--contract-address` - Contract address, when it is not the one in the EIP

### Transactions
- `--basefee`, `--tipfee` - Max fee and tip per gas in gwei (default: 20 and 2)
- `--basefee-wei`, `--tipfee-wei` - The same in wei
- `--gas-limit` - Gas limit per transaction (default: 1,000,000 per request)
- `--rebroadcast` - Enable reliable rebroadcast (default: 1)

### Wallets and clients
- `--max-wallets` - Maximum number of child wallets to use
- `--wallet-privkeys` - Comma-separated private keys to send from instead of generated wallets. They are funded like child wallets
- `--client-group` - Client group to send through

### Debug
- `--log-txs` - Log all submitted transactions
- `-v, --verbose` - Log the requests queued and the gas used by each transaction

## Examples

A mix of valid and rejected requests:
```bash
spamoor --plugin ./plugins/pq-registration pq-registration -p "<PRIVKEY>" -h http://rpc-host:8545 \
  -t 10 --kinds valid:6,invalid-proof:2,consolidation:2
```

More requests than the 1,024 a block takes from the queue. The fees are lower because of the RPC fee cap, see below:
```bash
spamoor --plugin ./plugins/pq-registration pq-registration -p "<PRIVKEY>" -h http://rpc-host:8545 \
  -t 40 --kinds consolidation --batch-size 100 --basefee 2 --tipfee 1
```

Builder registrations:
```bash
spamoor --plugin ./plugins/pq-registration pq-registration -p "<PRIVKEY>" -h http://rpc-host:8545 \
  -t 5 --role builder
```

## Troubleshooting

- **`no registration contract at ...`**: the contracts are not deployed on this chain, or have another address (`--contract-address`).
- **`tx fee ... exceeds the configured cap`**: gas limit times max fee is above the node's RPC cap, usually 1 ETH, which a batch of 50 reaches with the default fees. Lower `--basefee`, or `--gas-limit` if the queue's storage slots are already in use.
- **Slow startup**: plugins are interpreted, and signing a proof searches tens of thousands of hashes. A key takes about 2 seconds of one CPU core. Use a lower `--key-count`, since keys can be resent.
- **A warning that a transaction queued fewer requests than expected**: the transaction may have run out of gas. A request costs up to about 750,000 gas while it writes new queue slots, and much less once they are reused.
- **Requests are in the blocks but not in the beacon state**: the consensus layer ignores requests for unknown validators and requests that do not come from the validator's withdrawal address. See [Request kinds](#request-kinds).
