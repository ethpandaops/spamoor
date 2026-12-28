# Frame Transaction Fuzzer (`frametx-fuzz`)

Fuzzes [EIP-8141](https://eips.ethereum.org/EIPS/eip-8141) frame transactions and everything
stacked on them — [EIP-8250](https://eips.ethereum.org/EIPS/eip-8250) keyed nonces,
[EIP-8272](https://eips.ethereum.org/EIPS/eip-8272) recent roots and
[EIP-7906](https://eips.ethereum.org/EIPS/eip-7906) ASSERT frames — by generating transactions
across every dimension they define and reporting what was reached.

This is the generated counterpart to `frametx`, which sends a fixed list of shapes and checks each
one against the statuses it expects. Where that scenario enumerates and asserts, this one draws from
a seeded generator and reports coverage.

## What it does, and what it deliberately does not

A frame transaction is not one call with parameters. It is a list of calls, a validation grammar in
front of that list, a canonical payload whose active protocol extensions depend on which EIPs the
chain runs, and a receipt reporting a result per frame. The scenario's job is to **reach every
combination of those**, not to decide what each one should produce.

That distinction is deliberate. Whether a frame should have failed, what an instruction should have
returned, whether a shape ought to propagate — each is a reading of a specification that is still
moving, and a fuzzer that bakes in its author's reading turns a client disagreement into a false
alarm about the client that disagreed. On a network of more than one node a genuine disagreement
splits the chain by itself, which is a far stronger signal than any comparison made here.

So the run reports **coverage**: which dimensions each generated transaction exercised, how many
landed, and what the chain said about the ones it refused. A dimension with a zero count is the
actionable result — it means the generator never got there.

```
frametx-fuzz coverage: 20 generated, 10 confirmed, 10 refused, 3 invalid sent (0 accepted),
covered [arbitrary-witness=6 batch=10 contract-sender=4 expiry-frame=3 frame:probe=13
introspection-reads=6 keyed-nonce-first-use=10 keyed-nonces=11 explicit-msg-proof=4
prefix:only_verify+pay=7 recent-roots=8 root-edge:same_slot=2 starved-frame=6 …]
```

Rejection reasons are recorded per shape and compared across the run with numbers stripped, so a
chain that starts refusing the same shape for a *different* reason is visible without anyone having
decided which reason is right.

## Reproducibility

Every transaction is drawn from a per-index generator seeded by `--payload-seed`, exactly as
`evm-fuzz` does. A run with no seed generates one and logs it.

Draws happen in a single pass that produces an abstract **recipe** containing no chain state: which
wallet sends it, what nonce it gets and where the probe contract lives are applied afterwards. If a
draw consulted chain state, the same seed would produce different transactions on a chain in a
different state and the reproduction line would be a lie.

A finding therefore reports both:

```
--payload-seed 0x… --tx-id-offset 1234 -c 1     # regenerate the recipe on any chain
--recipe '{"index":1234,…}'                      # replay this exact description
```

## Dimensions

`--axes` takes a weighted list, e.g. `--axes nonces:5,roots:2`. The default, `all`, enables every
axis with equal weight. An axis whose EIP the chain does not run is disabled automatically.

| Axis | What it varies |
|---|---|
| `prefix` | The recognized validation prefixes, and the optional leading expiry frame |
| `batches` | Atomic batch runs, holding and unrolling |
| `failures` | Frames built to fail: a revert, or a budget too small for the frame-entry charge |
| `signatures` | Explicit-message secp256k1 `PROOF` frames alongside the sender's own |
| `nonces` | EIP-8250 keyed nonce domains, including how many see their first use, and the single-use form |
| `roots` | EIP-8272 recent root verifier frames, including the window edges and the cases that must be refused |
| `assert` | EIP-7906 `ASSERT` frames, and the `TXTRACE`/`EVENTDATACOPY` sweep that only exists inside them |
| `probe` | Calls into the fixed probe contract, including the introspection sweep |
| `code` | Deploying fuzzed contracts from one frame and calling them from another, and the fuzzed sender and paymaster roles |
| `deploy` | The deploy-led validation prefixes, which create the sender's account in the transaction that uses it |

### Generated contracts

Frames that only address wallets never reach code, so none of the instructions EIP-8141
introduces would ever execute. Two contracts do that work.

**A fixed probe contract**, deployed once through the CREATE2 factory, whose calldata is a
script: revert, write storage, emit a log, burn gas, `APPROVE`, and execute each
introspection instruction. The read operations discard their results — the point is to
reach the instruction, not to decide what it should have returned. Opcode bytes are those the EIPs assign: EIP-8141's `TXPARAM`, `FRAMEDATALOAD`,
`FRAMEDATACOPY`, `FRAMEPARAM`, and `HASCLAIM` sit at `0xb0`-`0xb4`, and EIP-7906's
`TXTRACE` and `EVENTDATACOPY` sit at `0xb6`-`0xb7` (only defined inside an `ASSERT`
frame, which is where the probe runs them).

The same code plays paymaster and contract sender through an EIP-7702 delegation, because
EIP-8141's own answer (a deploy frame) costs ~224k gas against the 100k execution cap on
the whole validation prefix. Since a delegated wallet is no longer an account without
code, the pool is split: the last quarter carries the delegation, the rest keep exercising
the protocol's default code. Sponsorship spreads across all of them, since the mempool
caps how many pending transactions one non-canonical paymaster may sponsor.

**Fuzzed contracts**, generated per transaction by the same stack-aware generator
`evm-fuzz` uses, with the frame instructions added to its table. A fixed contract can only
execute the sequences someone wrote into it; the interesting space is the instructions in
combination — with each other, with ordinary EVM, and at depth inside nested calls.

One frame deploys through the factory and a later frame calls the result. Because the
CREATE2 address is a function of the code, it is known before the transaction is sent, so
a frame can name a contract the transaction has not created yet. Frames also call
contracts earlier transactions deployed, which the run keeps in a bounded registry.

**Fuzzed account contracts**, for the sender and paymaster roles themselves. Body frames
deploy them — generated code ending in an `APPROVE` that reads its scope from calldata,
though one in ten is generated without one so the role can fail outright — and later
transactions use them. A small ring keeps only the most recent, so the code behind those
roles keeps turning over instead of being a fixed set installed once.

Deployment carries value in the same frame: the CREATE2 factory forwards `CALLVALUE`, and
a paymaster is charged the transaction's maximum cost up front, so it has to hold one. A
separate funding transfer would not do, because transferring to the contract *calls* it and
its trailing `APPROVE` reverts outside a validation frame.

This is the only thing that puts generated code inside the validation prefix, where
EIP-8141's banned-opcode and storage rules apply and a public mempool node has to simulate
what it finds. A contract sender also carries **no signature at all** — its code approves,
so there is nothing to sign — and its nonce, which starts at one for a created contract, is
tracked through a keyless wallet registered with the transaction pool.

Both are drawn rarely: a fuzzed prologue often halts before reaching the `APPROVE`, and
such a transaction never lands, so the fixed contract plays both roles most of the time.

### Deploy-led prefixes

The `deploy` axis reaches EIP-8141's flagship shape: a validation prefix that *creates* the
sender. A deploy frame leads the prefix and calls the CREATE2 factory, and because a CREATE2
address is a function of the code, the contract it creates is `tx.sender` — the account is
deployed, validated and spent in one transaction, and the code that approves the transaction
did not exist when it was sent. It is also the only shape that puts a contract creation inside
the part of a transaction the public mempool simulates.

Both payers are drawn:

- `[deploy, self_verify]` — the account pays for itself, so an earlier transaction has to credit
  its address first. A frame riding along on ordinary transactions funds the next addresses,
  which is safe because CREATE2 refuses an address with code or a nonce but not one with a mere
  balance. After use, the account joins the same wipe queue the deployed account contracts use,
  so its leftover funding returns to a tracked wallet.
- `[deploy, only_verify, pay]` — a paymaster pays, so the account needs no balance at all and is
  minted on the spot. Its body carries no value, since the sender holds none.

> Earlier notes called this unreachable, on a measurement of ~224k execution for a CREATE2
> account deployment against a `MAX_VERIFY_GAS` of 100k. That is no longer where the cost
> lands: on the devnet a 99-byte account deployed from the prefix charges **~15k execution and
> ~151k state**, the code deposit having moved to the state dimension, which leaves the shape
> comfortably inside both caps.

> Client divergence, as measured on glamsterdam-devnet-8: geth and nethermind accept these
> transactions and execute them identically, while **ethrex rejects them at mempool admission**
> (`validation prefix frame reverted`) although it executes the same transactions correctly once
> another client includes them. A keyless contract sender *without* a deploy frame is accepted by
> ethrex, so the rejection is about the deploy frame, not contract senders. Sending to a client
> that refuses them shows up as a refusal in the coverage report rather than as an error.

> A second divergence, this one on the sponsored shape: geth refuses
> `[deploy, only_verify, pay]` with `insufficient funds for gas * price + value`, having checked
> the *sender's* balance even though the pay frame names a paymaster as the payer. The account
> a sponsored deploy creates holds nothing by design, so the shape is admitted nowhere at the
> moment and the run reports it as a refusal under `prefix:deploy+only_verify+pay`. The
> self-paying shape is unaffected.

> On hegota-devnet-1 the public mempool admits only a sender that approves execution and
> payment in one frame, so both sponsored shapes (`only_verify+pay` and
> `deploy+only_verify+pay`) are refused at admission and reported as refusals. `--axes` can
> lower or drop the `prefix` axis to spend fewer transactions on them.

## Invalid combinations

Malformed transactions are drawn from the same stream as well-formed ones rather than living in a
separate mode: the edge cases worth reaching are combinations, and a combination that happens to be
illegal is one of them. `--invalid-ratio` (default 0.05) sets how often a recipe carries a
deliberate violation — an unapproved verification frame, a batched prefix frame, a reserved mode, a
value outside SENDER mode, an out-of-range nonce key set, a truncated payload, a non-canonical
signature, and so on.

Those transactions are signed manually and fired with `eth_sendRawTransaction` from a burner wallet,
bypassing the managed pool: a transaction that never lands would otherwise stall its sender's nonce.
Structural violations are applied *before* signing so the signature covers them — applying one
afterwards would have every case refused for a bad signature instead of for the thing being
exercised.

What the chain did is recorded, not judged. An accepted violation is logged as an observation with
its reproduction line, because what a client must reject is part of what is still being settled.

The same applies to the awkward-but-legal cases the generator reaches on its own: recent root
verifier frames naming roots at the window edges, a slot that was never written, or the same root
twice, and key sets whose sequences have to be read from chain state before they can be used.

## Usage

```bash
spamoor frametx-fuzz -p "<PRIVKEY>" -h http://rpc-host:8545 -t 10
```

### Volume control (either -c or -t required)
- `-c, --count` — Total number of transactions to generate
- `-t, --throughput` — Transactions per slot
- `--max-pending` — Maximum number of pending transactions

### Fuzzing
- `--payload-seed` — Hex seed for reproducible generation (empty generates and logs one)
- `--tx-id-offset` — Start generating from a specific transaction id
- `--recipe` — Replay a single recipe, as reported with a finding
- `--axes` — Weighted list of dimensions (default: `all`)
- `--max-frames` — Maximum body frames per transaction (default: 6)
- `--invalid-ratio` — Share of the stream carrying a deliberate violation (default: 0.05)
- `--log-frames` — Log the per-frame result of every landed transaction
- `--max-code-size` — Maximum size of a generated contract's runtime code (default: 256)
- `--code-gas` — Base execution gas for frames that deploy or call generated code (also sizes the
  account code a deploy-led prefix creates)

### Frame settings
- `--envelope` — Pin the protocol extension set: `auto` (default), `base`, `keyed`, `full`
- `--assert-frames` — EIP-7906 `ASSERT` frames: `auto` (probe the chain), `on`, `off`
- `--user-op-gas`, `--verify-gas`, `--state-gas`, `--amount`, `--expiry-offset`, `--data`

### Wallets, fees and clients
- `--max-wallets`, `--basefee`, `--tipfee`, `--basefee-wei`, `--tipfee-wei`, `--rebroadcast`,
  `--client-group`, `--timeout`, `--log-txs`

## Throughput

The public mempool keeps **one pending frame transaction per sender**, so throughput is the wallet
count divided by confirmation latency rather than a function of pending depth. The scenario sizes
its pool at roughly twelve wallets per transaction per slot for that reason; a pool sized like an
ordinary scenario's starves the generator at a few transactions per block whatever `-t` says.

## Requirements

The chain must have an account at the EIP-8141 expiry verifier (`0x81413f0c…FfFf`). On a chain without
it the scenario warns and re-probes every 30 seconds instead of failing. The active protocol extensions
(EIP-8250 keyed nonces and EIP-8272 recent roots) are read from their contracts the same way, and
`--pre-amsterdam-fee-model` is incompatible: frame transactions need the EIP-8037 gas model.

The contracts are ordinary contracts and devnet genesis files carry them from block 0, before the fork
activates, so finding them does not mean frame transactions are accepted yet. Before probing
capabilities or generating anything, the scenario lands a baseline frame transaction from the prober
wallet, retrying every 12 seconds while the chain refuses it. Without that wait a spammer started
before the fork would probe `ASSERT` frames against a chain that refuses every frame transaction, conclude
it is unsupported for the whole run, and fill the coverage report with pre-fork refusals.

`--assert-frames auto` settles EIP-7906 support by sending one transaction with an `ASSERT` frame and one
without, from a dedicated prober wallet. A client that does not implement the feature may accept the
transaction into its mempool and never build a block with it, so a probe that is still missing five
blocks after submission counts as unsupported.
