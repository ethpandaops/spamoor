# Code-Controlled EOA Delegation (EIP-7851 and EIP-8151)

Exercise the `hegota-devnet-0` EOA migration EIPs and verify the state each case leaves behind:

- [EIP-7851](https://eips.ethereum.org/EIPS/eip-7851) `SETSELFDELEGATE` (opcode `0xa7`,
  static gas `9500`): allows an EIP-7702 delegated EOA to transition from ECDSA-enabled delegation
  (`0xef0100 || delegate`) to ECDSA-disabled delegation (`0xef0101 || delegate`) and rotate its
  delegate from code while permanently disabling ECDSA authority.
- [EIP-8151](https://eips.ethereum.org/EIPS/eip-8151): restricts `ecRecover` (`0x01`) to accounts
  with empty raw code or an ECDSA-enabled EIP-7702 delegation indicator (`0xef0100 || delegate`),
  supports per-tuple transient storage vouching via EIP-1153 `TSTORE`
  (`slot = keccak256(keccak256("EIP-8151 vouch") || hash || v || r || s)`),
  adds EIP-8038 cold/warm account code-check gas (`6100` cold / `3200` warm) on recovery success,
  and halts pure-context `STATICCALL` to `ecRecover` inside EIP-8141 `PROOF` frames.

## Usage

```bash
spamoor selfdelegate [flags]
```

Note: `ecrecover-vouch` is opt-in and excluded from `--cases all` while client branches roll out
EIP-8151 transient storage vouching. Enable it explicitly with `--cases ecrecover-vouch` or
`--cases all,ecrecover-vouch`.

Note: `frame-rotate` and `pure-ecrecover-halt` require EIP-8141 frame transactions (and the
Amsterdam EIP-8037 gas model) and will wait for frame support on startup. On a chain that activates
EIP-7851 and EIP-8151 without EIP-8141, select only the non-frame cases:

```bash
spamoor selfdelegate --cases lifecycle,deferred-and-last-wins,self-retire-ecdsa,ecrecover-restriction [flags]
```

## What it does

On start it deploys fixture contracts idempotently through the CREATE2 factory (so daemon restarts
reuse existing deployments): two tagged delegate helper contracts (`delegateA` returning tag `1` and
`delegateB` returning tag `2`), an `ecRecover` cold/warm gas probe contract, and (when frame cases
are enabled) two minimal EIP-8141 `PROOF` frame contract verifiers calling `ecRecover` (`0x01`) and
`IDENTITY` (`0x04`). It also bootstraps (or reuses) a deterministic read-only probe EOA via EIP-7702
so it can poll for `SETSELFDELEGATE` activation via `eth_call` before starting the scenario.

Once active, it runs one-time precondition checks:

| Check | Expected |
|---|---|
| `SETSELFDELEGATE` on a regular contract | exceptional halt |
| `SETSELFDELEGATE` storage-free helper on delegated account | pushes `1` |
| `SETSELFDELEGATE` inside `STATICCALL` on a delegated account (no `SSTORE`) | exceptional halt |
| `DELEGATECALL` into helper running `SETSELFDELEGATE` | pushes `1` on delegated EOA; halts (`0`) on regular contract |
| `SETSELFDELEGATE(address(0))` on a delegated account | pushes `0`, no state change |
| Dirty high 96 bits (`0xff..ff \|\| delegateB` and `0xff..ff \|\| 0`) | masked to low 160 bits (`1` and `0`) |
| `SETSELFDELEGATE` inside creation initcode (account under construction) | exceptional halt |
| `SETSELFDELEGATE` regular execution gas delta | `9500` gas (`9507` including bracket overhead) |
| Deferred visibility (`EXTCODECOPY`, `EXTCODESIZE`, `EXTCODEHASH`, and re-entrant call mid-call) | still observes old delegation indicator, size `23`, old code hash, and old delegate tag |
| Cold `ecRecover` with `6099` / `6100` gas on valid empty-EOA signature | `6099` halts OOG; `6100` returns the address |
| Warm `ecRecover` with `3199` / `3200` gas on valid empty-EOA signature | `3199` halts OOG; `3200` returns the address |
| `ecRecover` with `3000` gas on invalid signature | succeeds with empty output |

Each case then runs as one unit of throughput on a serialized child wallet, waits for the case's
selected client to reach the transaction's inclusion block (`awaitBlock`) before verifying
post-transaction state, and sweeps leftover funds back to the child wallet (using a bounded cleanup
context so shutdown does not strand ETH):

| Case | What it checks |
|---|---|
| `lifecycle` | EIP-7702 bootstrap (`0xef0100`), zero-address no-op, reverted sub-frame rollback (confirming `SETSELFDELEGATE` returned `1` before reverting), transition `delegateA -> delegateB` to `0xef0101` with non-vacuous on-chain deferred `EXTCODECOPY`/`EXTCODESIZE`/`EXTCODEHASH`/re-entrant checks, post-commit code inspection, `ecRecover` rejection, ECDSA transaction refusal, skipped EIP-7702 re-authorization leaving account nonce unchanged, and post-retirement code-controlled delegate rotation (`delegateB -> delegateA`) |
| `deferred-and-last-wins` | Same-transaction EIP-7702 bootstrap plus `SETSELFDELEGATE`, last-pending-write-wins replacement, `SETSELFDELEGATE(0)` preserving an earlier pending write, and post-commit `EXTCODESIZE`/`EXTCODEHASH`/`EXTCODECOPY` inspection |
| `self-retire-ecdsa` | Delegated EOA sends its own final ECDSA-authenticated transaction to itself to disable ECDSA, followed by refusal of subsequent ECDSA transactions |
| `ecrecover-restriction` | Exact EIP-8151 + EIP-8038 cold (`6099` OOG / `6100` OK) and warm (`3199` OOG / `3200` OK) `ecRecover` gas and return behavior across empty, `0xef0100`, and `0xef0101` states |
| `frame-rotate` | P-256 authenticated EIP-8141 frame transaction rotating a `0xef0101` account in frame 2, verifying frame 3 runs `delegateB` immediately after frame 2 via both on-chain storage (`slot 6`) and per-frame receipts, plus verifying `SETSELFDELEGATE` inside a read-only `VERIFY` frame is rejected |
| `pure-ecrecover-halt` | EIP-8141 `PROOF` frame contract verifier `STATICCALL` to `IDENTITY` (`0x04`) succeeds while `STATICCALL` to `ecRecover` (`0x01`) halts in pure context and is rejected |
| `ecrecover-vouch` (opt-in) | EIP-8151 transient storage vouching on a `0xef0101` account: `ecRecover` returns empty before vouching, recovers the account address while `TSTORE(keccak256(VOUCH_PREFIX \|\| hash \|\| v \|\| r \|\| s), 1)` is active, still returns empty for an unvouched signature of the same key, returns empty after `TSTORE(slot, 0)`, and expires across transaction boundaries |

## Configuration

### Base Settings (required)
- `--privkey`: Private key of the sending wallet
- `--rpchost`: RPC endpoint(s) to send transactions to

### Volume Control (either `-c` or `-t` required)
- `-c, --count`: Total number of cases to run
- `-t, --throughput`: Cases to start per slot (default: `2`)
- `--max-pending`: Maximum number of cases in flight (default: capped at child wallet count)

### Case Settings
- `--cases`: Comma-separated cases to run, or `all` (default; excludes opt-in `ecrecover-vouch`, which can be enabled via `--cases ecrecover-vouch` or `--cases all,ecrecover-vouch`)
- `--opcode`: `SETSELFDELEGATE` opcode byte in hex or decimal (default: `0xa7`, EIP-7851 opcode; configurable for devnet overrides)
- `--envelope`: Frame transaction envelope shape for frame cases: `auto` (default), `full`, `keyed`, or `base`
- `--fund-amount`: Gwei funded to each test EOA for self-signed and frame transactions, swept back on completion (default: `10000000`)

### Transaction & Wallet Settings
- `--max-wallets`: Maximum number of child wallets to use (default: auto-sized from `--count` or `--throughput`)
- `--rebroadcast`: Enable reliable rebroadcast system (default: `1`)
- `--basefee` / `--basefee-wei`: Max fee per gas (default: `20` gwei)
- `--tipfee` / `--tipfee-wei`: Max tip per gas (default: `2` gwei)
- `--client-group`: Client group to send through
- `--log-txs`: Log every case result
- `--timeout`: Stop after this duration (e.g. `1h`, `30m`)

## YAML Configuration Example

Use with `spamoor run config.yaml` or in the `spamoor-daemon` web UI:

```yaml
- scenario: selfdelegate
  name: "EIP-7851/8151 Self-Delegate Suite"
  config:
    total_count: 0
    throughput: 2
    max_pending: 6
    max_wallets: 6
    rebroadcast: 1
    base_fee: 20
    tip_fee: 2
    client_group: ""
    log_txs: true
    cases: "all"
    opcode: "0xa7"
    envelope: "auto"
    fund_amount: 10000000
```

## Troubleshooting

- **"frame transactions need the Amsterdam (EIP-8037) gas model, but --pre-amsterdam-fee-model is set"**:
  Frame cases (`frame-rotate`, `pure-ecrecover-halt`) require Amsterdam gas accounting. Remove
  `--pre-amsterdam-fee-model`, or restrict `--cases` to the non-frame cases
  (`lifecycle,deferred-and-last-wins,self-retire-ecdsa,ecrecover-restriction`).
- **"SETSELFDELEGATE (0xa7) is not active yet, waiting for the fork"**:
  The target chain has not activated EIP-7851 yet, or uses a different opcode byte. The scenario
  re-checks once per slot duration and begins automatically once active. If the chain assigns a
  different byte, pass `--opcode 0x...`.
- **Frame cases fail to decode or are rejected on envelope mismatch**:
  By default `--envelope auto` detects whether EIP-8250 keyed nonces are active by probing the
  `NONCE_MANAGER` predeploy. If a chain deploys `NONCE_MANAGER` without activating EIP-8250 (or
  vice versa), pin `--envelope base` or `--envelope keyed` explicitly.
- **Cold/warm `ecRecover` boundary checks fail (`6099`/`6100` or `3199`/`3200`)**:
  Verify the client implements both EIP-8151's post-recovery code check and EIP-8038's state access
  gas schedule (`3000 + 3100 = 6100` cold, `3000 + 200 = 3200` warm).
- **Cases log `did not complete` on transient RPC errors**:
  Transport failures and context cancellations abort the affected case rather than counting as a
  protocol-rejection pass. Use `--log-txs` or `-v` to inspect per-case RPC diagnostics and verify
  endpoint health.
