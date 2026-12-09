# Giga Receipt Hash

**Depends on:** [Giga App Hash](../apphash_spec.md), schema version 2.

This document defines `receiptHash`, the field of `appHashData` in the
[App Hash specification](../apphash_spec.md#the-app-hash) that commits to the transaction receipts
produced by executing the block.

It defines what `receiptHash` is a hash of, how an individual receipt or log can be proven against
it, and a serialization of the receipt fields it commits to, for moving receipts between nodes. It
does not define how receipts are stored, pruned, or served over RPC; that remains the concern of the
existing receipt store (`sei-db/receipt_db/`). A field appears in this commitment if the receipt
store holds it and it cannot be derived from the block's other committed receipt fields, so a
block's receipts can be rebuilt from its receipt data alone; see
[Rationale](#rationale-non-normative) for the complete reasoning.

This document defines receipt hash version 2. Version 1 was briefly used on a public testnet that is
no longer active, and is not supported. The version is committed in `receiptHash` itself, so a future
change to anything here ships as a new version.

## Notation

In addition to the notation defined in the [App Hash specification](../apphash_spec.md#notation):

- `u8(x)` is `x` as a single unsigned byte.
- A *tag* is a single domain-separation byte prefixed onto data before it is hashed.

## `receiptHash`

```
receiptHash(N) = SHA-256("sei-receipts" ‖ u8(version) ‖ u64be(n) ‖ MTH([ receiptPreimage(r) for r in receipts(N) ]))
```

`MTH(D)` is the Merkle Tree Hash of a list of byte strings `D`: the root of a Merkle tree with one
leaf for each entry of `D`, defined in [Merkle tree construction](#merkle-tree-construction-mth).

`"sei-receipts"` is a domain separation tag: its 12 ASCII bytes, with no terminator or length prefix.
`version` is `2`, the receipt hash version this document defines. `n` is the number of receipts in
`receipts(N)`, committed so that a proof cannot claim a different count and index for the same root
(see [Rationale](#logcount)).

`receipts(N)` holds the receipts of block `N`'s transactions that consumed a nonce, in block order. A
transaction that execution rejected without running it (a spent or unreachable nonce, a sender that
cannot pay, or no block gas left) consumed no nonce and has no receipt here, so a transaction hash
appears in at most one receipt.

### `receiptPreimage`

Each receipt `r` in `receipts(N)` is a leaf of the receipts tree:

```
receiptPreimage(r)     = receiptFields(r) ‖ logsRoot(r)

receiptFields(r)       = u8(r.status) ‖ r.txHash ‖ varint(r.blockIndex) ‖ varint(r.gasUsed) ‖ varint(r.logCount)
                       ‖ u8(r.txType) ‖ r.from ‖ optAddress(r.to) ‖ optAddress(r.contractAddress)
                       ‖ varint(r.effectiveGasPrice) ‖ varint(len(r.vmError)) ‖ r.vmError

optAddress(a)          = u8(0)       if a is absent
                       = u8(1) ‖ a   otherwise
```

| Field               | Encoding                                                                                                                             |
|---------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| `status`            | `u8`; `0` = failed, `1` = success                                                                                                    |
| `txHash`            | raw bytes; the hash of the receipt's transaction                                                                                     |
| `blockIndex`        | `varint`; the transaction's position in block `N`'s transaction list, counting every transaction, rejected ones included             |
| `gasUsed`           | `varint`; gas used by this transaction alone, not cumulative across the block                                                        |
| `logCount`          | `varint`; `len(r.logs)` — see [Rationale](#logcount) for why this is committed here                                                  |
| `txType`            | `u8`; the transaction's EIP-2718 type, `0` for a legacy transaction                                                                  |
| `from`              | 20 raw bytes; the account that sent the transaction                                                                                  |
| `to`                | `optAddress`; the transaction's recipient, absent for a contract creation. The zero address is a recipient, distinct from absent     |
| `contractAddress`   | `optAddress`; the contract the transaction created, absent unless it created one                                                     |
| `effectiveGasPrice` | `varint`; the price per unit of gas the transaction paid, in wei                                                                     |
| `vmError`           | `varint` length, then that many bytes; the text of the error the EVM stopped the transaction with, empty when it stopped without one |
| `logsRoot`          | raw bytes, see below                                                                                                                 |

`blockIndex`, `gasUsed`, `logCount`, and `effectiveGasPrice` are LEB128, not fixed-width, matching
the same choice `blockHash` already makes for `totalGasWanted`/`totalGasEstimated`/`block_number` in
the App Hash specification: these figures are almost always far smaller than 2⁶⁴, so a realistic value fits in a few bytes instead of
a fixed-width field. `varint` is self-delimiting — every byte but the last has its continuation bit
set, and that last byte (continuation bit clear) is *included* in the value it terminates, not a
separator before the next field. So each varint runs through and including its first
clear-continuation-bit byte, and the next field starts at the byte immediately after that.
`receiptPreimage` is therefore not a fixed size: it is at least 93 bytes, and has no upper bound,
since `vmError` has no length limit. It is not itself a leaf hash — `MTH` applies the leaf tag
(`0x00`) when hashing it.

#### `logsRoot`

```
logsRoot(r) = MTH([ logLeaf(l) for l in r.logs, in emission order ])
```

A receipt that emits no logs has `logsRoot(r) = SHA-256()` — the `n = 0` case of `MTH`.
Verifying a single log against `logsRoot` in isolation (without the rest of the logs) requires an
authenticated `len(r.logs)`; that value is committed as `logCount` in `receiptPreimage`, not derived
here (see [Rationale](#logcount)).

#### `logLeaf`

```
logLeaf(l)  = l.address ‖ u8(l.topicCount) ‖ topics(l) ‖ l.data

topicCount  = len(l.topics), always 0-4 by EVM LOG0-LOG4 semantics
topics(l)   = pad(l, 0) ‖ pad(l, 1) ‖ pad(l, 2) ‖ pad(l, 3)
pad(l, i)   = l.topics[i]     if i < l.topicCount
            = 32 zero bytes   otherwise
```

| Offset | Size | Field | Encoding |
|---:|---:|---|---|
| 0 | 20 | `address` | raw bytes; the account that emitted the log |
| 20 | 1 | `topicCount` | `u8`; `0`–`4` |
| 21 | 128 | `topics` | 4 × 32 bytes; zero-padded past `topicCount` |
| 149 | variable | `data` | raw bytes; runs to the end of the leaf's input |

`logLeaf` is not itself a leaf hash — `MTH` applies the leaf tag (`0x00`) when hashing
it. `data` carries no explicit length field: it is the sole variable-length component and it is
positioned last, so its extent is unambiguous from the preimage alone (see
[Rationale](#e-no-length-field-for-data)). `topicCount` is the sole authority on how many of the
four `topics` slots are real; zero-padding beyond it is never content-guessed.

## Merkle tree construction (MTH)

The receipts tree and each logs tree are Merkle trees over an ordered list of byte-string entries
`D = [d_0, …, d_{n-1}]`. Their root, `MTH(D)`, is the Merkle Tree Hash of RFC 6962 §2.1. Its node
hashes are

```
leafHash(d)            = SHA-256(u8(0x00) ‖ d)
innerHash(left, right) = SHA-256(u8(0x01) ‖ left ‖ right)
```

The leading byte separates leaves from inner nodes, so that no leaf can be presented as an inner node
or the reverse.

The root `MTH(D)` is computed level by level:

1. If `n = 0`, `MTH(D)` is `SHA-256()`, the SHA-256 of the empty string.
2. Level 0 is `leafHash(d_0) … leafHash(d_{n-1})`.
3. The level above a level of `s > 1` nodes is formed by replacing each pair at positions `(0, 1)`,
   `(2, 3)`, … with `innerHash` of the pair, in order. When `s` is odd, the last node has no pair and
   is carried up to the level above unchanged: it is neither hashed nor duplicated. The level above
   has half as many nodes as `s`, rounded up.
4. Repeat step 3 until a level has one node. That node is `MTH(D)`.

When `n = 1`, `MTH(D)` is `leafHash(d_0)`.

*Non-normative:* the [BUD tree](../bud/bud_spec.md#bud-tree) uses the same construction, over
serialized budlets.

## Receipt serialization

A receipt is serialized as the fields `receiptHash` commits to, so that a node holding only a block's
serialized receipts can rebuild every `receiptPreimage`, recompute `receiptHash`, and check it against
the block's app hash:

```
serializeReceipt(r)  = u8(1) ‖ receiptFields(r) ‖ serializedLog(l) for l in r.logs, in emission order

serializedLog(l)     = l.address ‖ u8(l.topicCount) ‖ l.topics[0] ‖ … ‖ l.topics[topicCount-1] ‖ varint(len(l.data)) ‖ l.data
```

A block's receipts are serialized together as

```
serializeReceipts(R) = u8(1) ‖ varint(len(R)) ‖ varint(len(serializeReceipt(r))) ‖ serializeReceipt(r) for r in R, in block order
```

The leading byte of each is its serialization version, `1`; it is independent of the receipt hash
version. A serialized log carries only the topics its log has, and its data's length: the empty topic
slots of `logLeaf` are padding a verifier rebuilds, and the length lets logs follow one another.

A decoder rejects an unknown serialization version, a `varint` not written in its fewest bytes, a
`status` other than `0` or `1`, an `optAddress` whose first byte is not `0` or `1`, a `topicCount`
above 4, a `blockIndex` above 2³² − 1, and bytes left over after the last field. It checks every count
and length against the bytes that remain before it allocates for them.

## Test vectors

**Log 0** — `address` is 20 bytes of `0x11`, `topicCount` is 1, `topics[0]` is 32 bytes of `0x22`
(`topics[1..3]` zero), `data` is `beef`.

```
logLeaf(0) = 1111111111111111111111111111111111111111
             01
             2222222222222222222222222222222222222222222222222222222222222222
             0000000000000000000000000000000000000000000000000000000000000000
             0000000000000000000000000000000000000000000000000000000000000000
             0000000000000000000000000000000000000000000000000000000000000000
             beef
```

**Log 1** — `address` is 20 bytes of `0x33`, `topicCount` is 0, `data` is empty.

```
logLeaf(1) = 3333333333333333333333333333333333333333
             00
             0000000000000000000000000000000000000000000000000000000000000000
             0000000000000000000000000000000000000000000000000000000000000000
             0000000000000000000000000000000000000000000000000000000000000000
             0000000000000000000000000000000000000000000000000000000000000000
             
```

```
logsRoot({logLeaf(0), logLeaf(1)}) = c6ab01a590f123c121f3dad8fcc5e8a59ef73156492f384931e0158cd6d12e4e
logsRoot({})                       = e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
```

**Receipt 0** — `status` 1, `txHash` 32 bytes of `0xaa`, `blockIndex` 0 (`varint` = `00`),
`gasUsed` 21000 (`varint` = `88a401`), `logCount` 2 (`varint` = `02`), `txType` 2, `from` 20 bytes of
`0x44`, `to` 20 bytes of `0x55`, no `contractAddress`, `effectiveGasPrice` 1000000000
(`varint` = `8094ebdc03`), an empty `vmError`, and `logsRoot` as computed above from the two logs.

```
receiptPreimage(0) = 01 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 00 88a401 02
                     02 4444444444444444444444444444444444444444 01 5555555555555555555555555555555555555555 00 8094ebdc03 00
                     c6ab01a590f123c121f3dad8fcc5e8a59ef73156492f384931e0158cd6d12e4e
```

**Receipt 1** — `status` 0 (failed), `txHash` 32 bytes of `0xbb`, `blockIndex` 2 (`varint` = `02`;
the transaction at position 1 was rejected, so it has no receipt), `gasUsed` 250000
(`varint` = `90a10f`), `logCount` 0, `txType` 0, `from` 20 bytes of `0x66`, `to` 20 bytes of `0x55`,
no `contractAddress`, `effectiveGasPrice` 7, `vmError` `execution reverted` (18 bytes), and no logs.

```
receiptPreimage(1) = 00 bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 02 90a10f 00
                     00 6666666666666666666666666666666666666666 01 5555555555555555555555555555555555555555 00 07
                     12 657865637574696f6e207265766572746564
                     e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
```

**Receipt 2** — `status` 1, `txHash` 32 bytes of `0xcc`, `blockIndex` 3 (`varint` = `03`),
`gasUsed` 50000 (`varint` = `d08603`), `logCount` 1, `txType` 2, `from` 20 bytes of `0x44`, no `to`,
`contractAddress` 20 bytes of `0x77`, `effectiveGasPrice` 1000000000, an empty `vmError`, and Log 1 as
its only log, so `logsRoot` is the leaf hash of `logLeaf(1)`.

```
receiptPreimage(2) = 01 cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc 03 d08603 01
                     02 4444444444444444444444444444444444444444 00 01 7777777777777777777777777777777777777777 8094ebdc03 00
                     17cfcd0320b8675c9e08a6306059ce867f9e113f50c52f987a81cc2abdc4d71c
```

```
receiptHash({})                                                           = 9f16add2e709f5ab1f19738f6582eec8caf098a8621da124e611149602db86dd
receiptHash({receiptPreimage(0)})                                         = cbedc300d9a794f1b915d8e99b782724ea9ab57773c402b80416da6ded8c2321
receiptHash({receiptPreimage(0), receiptPreimage(1)})                     = d47aca6dbe8c552af7ef02c2ff2a5d514d57656bed30c2d8888e364935e115d0
receiptHash({receiptPreimage(0), receiptPreimage(1), receiptPreimage(2)}) = 8af51e1985dfc7a4bfbef097bfede10468569000e94f620049ada9fed6ed1786
```

### Serialization

The receipts above serialize as

```
serializeReceipt(0) = 01
                      01 aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 00 88a401 02
                      02 4444444444444444444444444444444444444444 01 5555555555555555555555555555555555555555 00 8094ebdc03 00
                      1111111111111111111111111111111111111111 01 2222222222222222222222222222222222222222222222222222222222222222 02 beef
                      3333333333333333333333333333333333333333 00 00

serializeReceipt(1) = 01
                      00 bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 02 90a10f 00
                      00 6666666666666666666666666666666666666666 01 5555555555555555555555555555555555555555 00 07
                      12 657865637574696f6e207265766572746564

serializeReceipt(2) = 01
                      01 cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc 03 d08603 01
                      02 4444444444444444444444444444444444444444 00 01 7777777777777777777777777777777777777777 8094ebdc03 00
                      3333333333333333333333333333333333333333 00 00
```

and together, the three entries being 166 (`varint` = `a601`), 102 (`66`) and 110 (`6e`) bytes long, as

```
serializeReceipts(receipts) = 01 03 a601 serializeReceipt(0) 66 serializeReceipt(1) 6e serializeReceipt(2)
```

Verified by [`TestReceiptHashSpecVector`](receipt_hash_spec_vector_test.go) (receipt hash) and
[`TestReceiptSerializationSpecVector`](receipt_hash_spec_vector_test.go) (serialization).

## Rationale (non-normative)

The remainder of this document is not part of the specification — it records why the scheme above
was chosen, for anyone evaluating or revising it later.

### Why these fields, and not others

A node must be able to rebuild block `N`'s receipts from block `N`'s receipt data alone, and check them
against the app hash, so that receipts can move between nodes across a trust boundary. A field
therefore belongs in the commitment if the receipt store holds it and it cannot be derived from the
block's other committed receipt fields. Data that crosses a trust boundary carries only fields
`receiptHash` commits to.

`txHash` and `blockIndex` identify the transaction a receipt belongs to. `receipts(N)` leaves out
rejected transactions, and which transactions were rejected is itself only known by executing, so
a receipt's position in the tree does not identify its transaction. `txHash` identifies it without
the block; `blockIndex` places it in the block's transaction list, which can hold the same
transaction more than once.

What the commitment leaves out is derivable from the fields it commits, or is not receipt data:

| Field                                     | Why it is left out                                                                                 |
|-------------------------------------------|----------------------------------------------------------------------------------------------------|
| cumulative gas used                       | the running sum of `gasUsed` in block order; a rejected transaction uses no gas and has no receipt |
| block number                              | `N`, the block whose app hash commits `receiptHash`                                                |
| log index                                 | the running count of logs across the block's receipts, in block order                              |
| `logs_bloom`                              | a pure function of the logs                                                                        |
| pre-execution failure, log synthetic flag | never set by Giga                                                                                  |
| base fee, rewards, reward percentiles     | block data the receipt store keeps for fee history, not receipt data                               |

`vmError` is committed as the text the EVM produced, so a change to that text, a dependency upgrade
included, changes `receiptHash`.

No version byte appears in either preimage: `receiptHash` commits the version once, so a
per-receipt version tag would be redundant. The serialization carries its own version byte, since it
is read without a `receiptHash` at hand. The stored receipt format keeps its own, separate versioning
(`receiptDataV1` in `sei-db/receipt_db/littidx/codec.go`) — a storage concern, decoupled from this
document.

### Receipts and logs trees use the same tags

Every tree in this document hashes with the same `0x00` and `0x01` tags. Separate tags would matter
only if a node of one tree could be presented as a node of another, and that cannot happen:
no node of a logs tree is a node of the receipts tree. The only link between them is that each
receipt's `logsRoot` is a field of its `receiptPreimage`, and that preimage is hashed, together with
its other fields, into a receipts-tree leaf.

### `logCount`

Yes for the logs tree, committed as `logCount` in `receiptPreimage` — reversing an earlier draft of
this document, which argued it wasn't needed. That argument conflated two separate justifications
for authenticating a Merkle tree's size, and only addressed one of them.

The one it addressed: RFC 6962 (Certificate Transparency) binds `(tree_size, root_hash)` via its
Signed Tree Head's *signature*, not by hashing size into the root. CT needs that pairing to catch a
log server showing different parties divergent histories over time (a "split view") — and this
document doesn't have that problem, since a given receipt's `logsRoot` is fixed and immutable the
instant it's produced.

The one it missed: an RFC 6962 Merkle audit path (§2.1.1) does not, by itself, authenticate the tree
size or leaf index it's checked against — those are told to the verifier as ordinary, unauthenticated
inputs. A party who already holds every log in a receipt (which a prover constructing a proof
generally does) can reuse real internal-node hashes from the true tree as "sibling" values and
present them against a *smaller, false* claimed size and a *different* claimed index. The
verification arithmetic can still land on the true `logsRoot`, with no hash collision required,
because nothing in that arithmetic checks that the claimed size is the *only* size consistent with
the root. That lets a prover misstate which position a log sits at, or how many logs a receipt
emitted — exactly the kind of claim this commitment exists to make unforgeable.

This is fixable either by committing the count directly, or by pointing to an already-authenticated
source of it elsewhere. Neither the receipts tree nor a logs tree has such a source, so each commits
its count directly. The receipts tree's count is `n` in `receiptHash`: `receipts(N)` leaves out
rejected transactions, so the block's transaction count that `blockHash` commits is not its size. A
logs tree's count is `logCount`, in `receiptPreimage`: nothing else commits how many logs a given
transaction emitted.

### Deviations from Ethereum, and why

Ethereum's receipt (`core/types.Receipt`) and its receipts-trie commitment are the natural reference
point. This design departs from it in five places.

#### (a) `gasUsed`, not a cumulative counter

Ethereum's receipt commits the running gas total across the whole block, so every receipt's
commitment depends on knowing the final gas totals of every transaction before it — a hard
sequential dependency; transaction *i*'s receipt cannot be hashed until `0..i-1` are fully ordered
and totaled. Per-transaction `gasUsed` has no such dependency: a receipt can be hashed the moment
its own transaction finishes executing, regardless of what happens before or after it in the block.
That serves parallel, multi-proposer block building directly — receipts can be produced and hashed
concurrently across execution lanes, or by multiple proposers assembling parts of a block at once,
with no serialization point waiting on final ordering. A verifier wanting the Ethereum-style running
total can still reconstruct it by summing `gasUsed` across receipts in transaction order; nothing is
lost, it is simply no longer a *blocking* dependency for commitment. `gasUsed` is varint-encoded
rather than fixed-width for the same reason it is varint-encoded in `blockHash`: it keeps every
receipt leaf closer to its true information content, which matters more here than it would on a
low-throughput chain.

#### (b) Drop `logs_bloom`

Nobody depends on a committed bloom value for correctness — it is a probabilistic filtering
convenience, not an execution outcome, and it is entirely reconstructible from the logs themselves.
An indexer that wants one can derive it in a single pass over data already committed via `logsRoot`;
there is no reason to pay for committing a field that is a pure, cheap function of data already
present.

#### (c) Logs as their own Merkle tree, not a flat hash or a bloom

The one place this design adds structure rather than removing it: a flat hash over all of a
receipt's logs can only prove "this is the exact right whole set," never one log in isolation.
Receipt (and log) data is meant to move between storage and DA planes that will not all hold the
full set, so individual log provability is the actual goal — hence a tree, not a hash.

#### (d) Fixed `topicCount` and always-four topic slots

EVM logs carry 0–4 topics by opcode semantics (`LOG0`–`LOG4`); Ethereum encodes them as a
variable-length list. Reserving all four slots unconditionally means topic *k* sits at the same
fixed byte offset in every log record, regardless of how many topics that particular log actually
used. That matters for downstream filtering: code scanning for a given event signature
(conventionally `topics[0]`) seeks directly to a known fixed offset across every record, instead of
first decoding a variable-length list to find where it starts.

#### (e) No length field for `data`

Ethereum's receipt-trie encoding (RLP) carries explicit lengths throughout, because RLP is a
general-purpose, randomly-decodable serialization. A hash preimage does not need that: `data` is the
sole variable-length component of `logLeaf` and it is positioned last, so there is no boundary
ambiguity to resolve by position alone. Hashing also always produces a fixed-size digest regardless
of input length, so the digest itself already reflects the data's extent — a verifier checking a
revealed log's data re-hashes whatever bytes are actually revealed and compares to the leaf hash;
there is no separate expected-length check to perform.

## References

- `giga/apphash/apphash_spec.md` — the parent App Hash specification this document fills in
- `giga/apphash/bud/bud_spec.md` — the BUD tree, which uses the same construction as `MTH`
- `sei-db/receipt_db/receipt_store.go`, `littidx/receipt_store.go`, `littidx/codec.go` — the existing,
  unmodified receipt store
- `proto/evm/receipt.proto`, `x/evm/types/receipt.pb.go` — the current stored receipt encoding,
  unaffected by this document
- RFC 6962 (Certificate Transparency) §2.1 — Merkle Tree Hash construction; §2.1.1 — Merkle Audit
  Path (does not itself authenticate tree size or leaf index); §3.2 — Signed Tree Head size/root
  binding
