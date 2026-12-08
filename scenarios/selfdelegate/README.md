# Code-Controlled EOA Delegation (EIP-7851 and EIP-8151)

Exercise the `hegota-devnet-0` EOA migration EIPs and verify the state each case leaves behind:

- [EIP-7851](https://eips.ethereum.org/EIPS/eip-7851) `SETSELFDELEGATE` (provisional opcode `0xa7`,
  static gas `9500`): allows an EIP-7702 delegated EOA to transition from ECDSA-enabled delegation
  (`0xef0100 || delegate`) to ECDSA-disabled delegation (`0xef0101 || delegate`) and rotate its
  delegate from code while permanently disabling ECDSA authority.
- [EIP-8151](https://eips.ethereum.org/EIPS/eip-8151): restricts `ecRecover` (`0x01`) to accounts
  with empty raw code or an ECDSA-enabled EIP-7702 delegation indicator (`0xef0100 || delegate`),
  adds EIP-8038 code-check gas on recovery success, and halts pure-context `STATICCALL` to
  `ecRecover` inside EIP-8141 `PROOF` frames.

## Usage

```bash
spamoor selfdelegate [flags]
```

Note: `frame-rotate` and `pure-ecrecover-halt` require EIP-8141 frame transactions and will wait for
frame support on startup. On a chain that activates EIP-7851 and EIP-8151 without EIP-8141, select
only the non-frame cases:

```bash
spamoor selfdelegate --cases lifecycle,deferred-and-last-wins,self-retire-ecdsa,ecrecover-restriction [flags]
```

## What it does

On start it deploys two tagged delegate helper contracts (`delegateA` returning tag `1` and
`delegateB` returning tag `2`), an `ecRecover` gas/output probe contract, and (when frame cases are
enabled) two minimal EIP-8141 `PROOF` frame contract verifiers calling `ecRecover` (`0x01`) and
`IDENTITY` (`0x04`). It also bootstraps a read-only probe EOA via EIP-7702 so it can poll for
`SETSELFDELEGATE` activation via `eth_call` before starting the scenario.

Once active, it runs one-time precondition checks:

| Check | Expected |
|---|---|
| `SETSELFDELEGATE` on a regular contract | exceptional halt |
| `SETSELFDELEGATE` storage-free helper on delegated account | pushes `1` |
| `SETSELFDELEGATE` inside `STATICCALL` on a delegated account (no `SSTORE`) | exceptional halt |
| `SETSELFDELEGATE(address(0))` on a delegated account | pushes `0`, no state change |
| Dirty high 96 bits (`0xff..ff \|\| delegateB` and `0xff..ff \|\| 0`) | masked to low 160 bits (`1` and `0`) |
| `SETSELFDELEGATE` inside creation initcode (account under construction) | exceptional halt |
| `SETSELFDELEGATE` regular execution gas delta | `9500` gas (`9507` including bracket overhead) |
| Deferred visibility (`EXTCODECOPY` and re-entrant call mid-call) | still observes old delegation indicator and old delegate tag |
| `ecRecover` with `3000` gas on valid signature | halts out of gas |
| `ecRecover` with `10000` gas on valid empty-EOA signature | succeeds and returns the address |
| `ecRecover` with `3000` gas on invalid signature | succeeds with empty output |

Each case then runs as one unit of throughput, verifies post-transaction state from the node that
confirmed its transactions, and sweeps leftover funds back to the child wallet:

| Case | What it checks |
|---|---|
| `lifecycle` | EIP-7702 bootstrap (`0xef0100`), zero-address no-op, reverted sub-frame rollback (confirming `SETSELFDELEGATE` returned `1` before reverting), transition `delegateA -> delegateB` to `0xef0101` with non-vacuous on-chain deferred visibility checks, `ecRecover` rejection, ECDSA transaction refusal, skipped EIP-7702 re-authorization, and post-retirement code-controlled delegate rotation (`delegateB -> delegateA`) |
| `deferred-and-last-wins` | Same-transaction EIP-7702 bootstrap plus `SETSELFDELEGATE`, last-pending-write-wins replacement, and `SETSELFDELEGATE(0)` preserving an earlier pending write |
| `self-retire-ecdsa` | Delegated EOA sends its own final ECDSA-authenticated transaction to itself to disable ECDSA, followed by refusal of subsequent ECDSA transactions |
| `ecrecover-restriction` | EIP-8151 `ecRecover` gas (`3000` vs `10000`) and return behavior across empty, `0xef0100`, and `0xef0101` states |
| `frame-rotate` | P-256 authenticated EIP-8141 frame transaction rotating a `0xef0101` account in frame 2 and verifying per-frame receipts and frame 3 running `delegateB` immediately after frame 2 |
| `pure-ecrecover-halt` | EIP-8141 `PROOF` frame contract verifier `STATICCALL` to `IDENTITY` (`0x04`) succeeds while `STATICCALL` to `ecRecover` (`0x01`) halts in pure context and is rejected |

## Configuration

### Base Settings (required)
- `--privkey`: Private key of the sending wallet
- `--rpchost`: RPC endpoint(s) to send transactions to

### Volume Control (either `-c` or `-t` required)
- `-c, --count`: Total number of cases to run
- `-t, --throughput`: Cases to start per slot (default: `2`)
- `--max-pending`: Maximum number of cases in flight

### Case Settings
- `--cases`: Comma-separated cases to run, or `all` (default)
- `--opcode`: `SETSELFDELEGATE` opcode byte in hex or decimal (default: `0xa7`, provisional until ACDE #251)
- `--fund-amount`: Gwei funded to each test EOA for self-signed and frame transactions, swept back on completion (default: `10000000`)

### Transaction Settings
- `--basefee` / `--basefee-wei`: Max fee per gas
- `--tipfee` / `--tipfee-wei`: Max tip per gas
- `--client-group`: Client group to send through
- `--log-txs`: Log every case result
- `--timeout`: Stop after this duration
