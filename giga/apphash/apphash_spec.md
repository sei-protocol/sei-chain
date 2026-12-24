# Giga App Hash

**Schema version:** 2.

This document defines the app hash that Giga validators compute for each executed block and agree on through
Autobahn. It specifies what goes into the app hash and how those inputs are combined.

## Notation

- `‖` is byte concatenation.
- `u64be(x)` is `x` as an 8-byte unsigned big-endian integer.
- `u32le(x)` is `x` as a 4-byte unsigned little-endian integer.
- `varint(x)` is the unsigned LEB128 encoding of `x`: little-endian base-128 digits, each in a byte whose high bit
  is set on every byte but the last. It is 1 to 10 bytes long, and `varint(0)` is the single byte `0x00`.
- `SHA-256` is FIPS 180-4 SHA-256, and `BLAKE3-256` is unkeyed BLAKE3 with a 32-byte output.
- A *hash* is exactly 32 bytes.

## The app hash

The app hash of block `N` is

```
appHash(N) = SHA-256("sei-apphash" ‖ serialize(appHashData(N)))
```

`"sei-apphash"` is a domain separation tag: its 11 ASCII bytes, with no terminator or length prefix. It is part of
the hash input only, not of the serialization.

`appHashData(N)` holds eight fields. Its serialization is the fields in the order below, with no padding,
separators, or length prefixes, for a fixed total of 177 bytes.

| Offset | Size | Field             | Encoding  |
|-------:|-----:|-------------------|-----------|
|      0 |    1 | `version`         | `u8`      |
|      1 |    8 | `chainID`         | `u64be`   |
|      9 |    8 | `blockHeight`     | `u64be`   |
|     17 |   32 | `blockHash`       | raw bytes |
|     49 |   32 | `stateHash`       | raw bytes |
|     81 |   32 | `budHash`         | raw bytes |
|    113 |   32 | `receiptHash`     | raw bytes |
|    145 |   32 | `previousAppHash` | raw bytes |

A decoder reads `version` from the first byte and rejects any version it does not support. It then rejects
any input that is not exactly the length that version defines, which is 177 bytes for version 2.

### Versioning

`version` identifies this specification. Once the design is formally accepted as final, `version` is bumped on
any change to the serialization and on any change to how any field is computed. Until then, a change does not
require a bump: code not yet released to mainnet may not be finalized, and may change without a new version. A
block's app hash is always computed under the version in effect at that block.

## Fields

### `version`

The schema version. This document defines version `2`. Version `1` was used on a public testnet before any
permanent network, and is not supported.

### `chainID`

The EVM chain ID of the chain the block belongs to.

### `blockHeight`

The Autobahn road height of the block: the `height` of its road block header. Execution runs each road block as
one EVM block, so this is also the EVM block number.

### `blockHash`

The hash Autobahn assigns to the block's road block header, and the block hash execution exposes to the EVM.

```
blockHash(N) = SHA-256(encodeHeader(header(N)))
```

The header is the `RoadBlockHeader` message of the
[Autobahn schema](../../sei-tendermint/internal/autobahn/autobahn.proto). It contains these fields, in the order
they are encoded:

| Field         | Encoding         | Meaning                                                                                                                              |
|---------------|------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| `timestamp`   | message          | Time of the road block, split into `seconds`, the Unix seconds, and `nanos`, the sub-second part in nanoseconds (`0 … 999,999,999`). |
| `lane_ranges` | repeated message | The lane blocks the road block commits, as one range per lane, defined below.                                                        |
| `epoch_index` | `varint(u64)`    | Epoch the road block belongs to.                                                                                                     |
| `height`      | `varint(u64)`    | Road height of the road block. It is `blockHeight`.                                                                                  |
| `parent_hash` | 32 bytes         | Hash of the previous road block header. Absent only in the header of the first road block of the chain.                              |
| `chain_id`    | `varint(u64)`    | EVM chain ID. It is `chainID`.                                                                                                       |

Each lane range contains these fields, in the order they are encoded:

| Field       | Encoding      | Meaning                                                                                              |
|-------------|---------------|------------------------------------------------------------------------------------------------------|
| `first`     | `varint(u64)` | Number, within the lane and from 0, of the first lane block in the range.                            |
| `next`      | `varint(u64)` | Number of the lane block after the last one in the range. It equals `first` when the range is empty. |
| `last_hash` | 32 bytes      | Hash of the header of the last lane block in the range, or 32 zero bytes when the range is empty.    |
| `validator` | 32 bytes      | Ed25519 public key of the validator that owns the lane.                                              |
| `joined`    | `varint(u64)` | Epoch in which that validator most recently joined the committee.                                    |

`validator` and `joined` together are `laneID`, the lane. They are encoded last. Lane ranges are encoded in
increasing order of `validator`, then of `joined`.

**Encoding.** Each field starts with a tag byte `(field_number << 3) | wire_type`, and fields are written in
field-number order. Wire type `0` is a `varint`. Wire type `2` is length-delimited: the tag is followed by
`varint(length)` and then that many bytes.

| Tag    | Computed as     | Fields                                                          |
|--------|-----------------|-----------------------------------------------------------------|
| `0x08` | `(1 << 3) \| 0` | `seconds`                                                       |
| `0x0a` | `(1 << 3) \| 2` | `timestamp`, `validator`, and the key inside `validator`        |
| `0x10` | `(2 << 3) \| 0` | `nanos`, `first`, `joined`                                      |
| `0x12` | `(2 << 3) \| 2` | each lane range                                                 |
| `0x18` | `(3 << 3) \| 0` | `epoch_index`, `next`                                           |
| `0x22` | `(4 << 3) \| 2` | `last_hash`                                                     |
| `0x28` | `(5 << 3) \| 0` | `height`                                                        |
| `0x2a` | `(5 << 3) \| 2` | `laneID`                                                        |
| `0x32` | `(6 << 3) \| 2` | `parent_hash`                                                   |
| `0x38` | `(7 << 3) \| 0` | `chain_id`                                                      |

`0x20` is the length 32, not a tag. The `0x22` after the first `0x0a` in `laneID` is the length 34, the size of
the key message, not the `last_hash` tag.

```
encodeHeader(h) = 0x0a ‖ varint(len(timestamp(h))) ‖ timestamp(h)
                ‖ 0x12 ‖ varint(len(laneRange(r))) ‖ laneRange(r)    for each r in h.lane_ranges, in order
                ‖ 0x18 ‖ varint(h.epoch_index)
                ‖ 0x28 ‖ varint(h.height)
                ‖ 0x32 ‖ 0x20 ‖ h.parent_hash                        if h.parent_hash is present
                ‖ 0x38 ‖ varint(h.chain_id)

timestamp(h)    = 0x08 ‖ varint(h.seconds) ‖ 0x10 ‖ varint(h.nanos)

laneRange(r)    = 0x10 ‖ varint(r.first)
                ‖ 0x18 ‖ varint(r.next)
                ‖ 0x22 ‖ 0x20 ‖ r.last_hash
                ‖ 0x2a ‖ varint(len(laneID(r))) ‖ laneID(r)

laneID(r)       = 0x0a ‖ 0x22 ‖ 0x0a ‖ 0x20 ‖ r.validator
                ‖ 0x10 ‖ varint(r.joined)
```

`len(laneID(r))` is `37 + len(varint(r.joined))`.

Every field that is present is encoded, including when its value is zero; a header with no lane ranges
contributes no `lane_ranges` bytes. `seconds` is encoded as `varint` of its 64-bit two's-complement value and
`nanos` as `varint` of its 32-bit two's-complement value, so a negative `seconds` encodes to 10 bytes.

`last_hash` commits to every lane block in its range: a lane block header holds the hash of the previous header
in its lane and the hash of its payload, which holds the transactions. Both are messages of the Autobahn schema,
hashed over the same encoding.

**Test vector.** `chain_id` is 1329, `epoch_index` is 7, `height` is 300, `parent_hash` is 32 bytes of `0x22`,
and the time is `2024-01-01T00:00:00Z` (`seconds` 1704067200, `nanos` 0). The first lane range has `validator`
32 bytes of `0x11`, `joined` 7, `first` 5, `next` 7, and `last_hash` 32 bytes of `0x33`. The second is empty and
has `validator` 32 bytes of `0x44`, `joined` 0, and `first` and `next` 300.

```
encodeHeader  = 0a08 088081c8ac06 1000
                124e 1005 1807
                     2220 3333333333333333333333333333333333333333333333333333333333333333
                     2a26 0a220a20 1111111111111111111111111111111111111111111111111111111111111111 1007
                1250 10ac02 18ac02
                     2220 0000000000000000000000000000000000000000000000000000000000000000
                     2a26 0a220a20 4444444444444444444444444444444444444444444444444444444444444444 1000
                1807
                28ac02
                3220 2222222222222222222222222222222222222222222222222222222222222222
                38b10a
blockHash     = cd802b1e376b6acd7891b2727ddaa64c8141662318508cdfaa49a8291032e8bd
```

Verified by [`TestRoadBlockHeaderSpecVector`](../../sei-tendermint/autobahn/types/road_block_test.go).

### `stateHash`

A commitment to the full live EVM state after executing the block. It is the BLAKE3-256 checksum of a lattice
hash over every entry in the FlatKV live state database.

**The lattice.** A lattice value `L` is a vector of 1024 unsigned 16-bit limbs `L[0] … L[1023]`. Lattice values
are added and subtracted limb by limb, modulo 2^16. The zero vector is the identity.

**Leaves.** A key-value entry `(k, v)` with non-empty `k` and non-empty `v` maps to the lattice value

```
leaf(k, v)[i] = u16le(X[2i], X[2i+1])     for i in 0 … 1023
X             = the first 2048 bytes of the BLAKE3 extendable output of
                u32le(len(k)) ‖ k ‖ u32le(len(v)) ‖ v
```

where `u16le(a, b) = a + 256·b`. An entry with an empty key or an empty value contributes nothing.

**The global lattice value.** `G(N)` is the sum of `leaf(k, v)` over every entry `(k, v)` held after block `N`
in FlatKV's four data stores: `account`, `code`, `storage`, and `misc`. Keys beginning with the ASCII prefix
`_meta/` are store metadata and are excluded. Because the sum is commutative, it does not depend on which store
holds an entry or on the order in which entries are summed.

**Checksum.**

```
stateHash(N) = BLAKE3-256(G(N)[0] as u16le ‖ G(N)[1] as u16le ‖ … ‖ G(N)[1023] as u16le)
```

that is, BLAKE3-256 over the 2048-byte little-endian serialization of `G(N)`. For the empty state, `G` is the zero
vector and `stateHash` is BLAKE3-256 of 2048 zero bytes.

**Keys and values.** `k` and `v` are FlatKV's physical key and stored value encodings. These encodings are part
of the consensus definition, and a change to either is a change to `stateHash`. Every stored value includes the
height of the block that last wrote it, so writing a value changes `stateHash` even when the written contents
equal the previous contents. `stateHash` therefore commits to which entries each block wrote, not only to the
resulting state.

*Non-normative:* implementations need not recompute the sum. They can carry `G(N-1)` forward and, for each
entry the block writes, subtract the leaf of its previous value (if any) and add the leaf of its new value
(unless it was deleted).

### `budHash`

The BUD hash of the block: a commitment to the key-value changes produced by executing it. It is
defined by the [BUD specification](bud/bud_spec.md), which also defines the BUD proofs and BUD
state proofs built against it.

### `receiptHash`

The receipt hash of the block: a commitment to the transaction receipts produced by executing it. It is defined
by the [Giga Receipt Hash specification](receipthash/receipt_hash_spec.md).

### `previousAppHash`

The app hash of block `blockHeight - 1`. This chains every app hash to the full history before it.

The giga activation height is the first block whose app hash is computed under this scheme. For that block,
`previousAppHash` is 32 zero bytes. Every other height the scheme depends on is derived from it.

## Test vector

| Field             | Value                               |
|-------------------|-------------------------------------|
| `version`         | `2`                                 |
| `chainID`         | `0x1112131415161718`                |
| `blockHeight`     | `0x0102030405060708`                |
| `blockHash`       | 32 bytes of `0xa1`                  |
| `stateHash`       | 32 bytes of `0xb2`                  |
| `budHash`         | 32 bytes of `0xc3`                  |
| `receiptHash`     | 32 bytes of `0xd4`                  |
| `previousAppHash` | 32 bytes of `0xe5`                  |

Serialization (177 bytes, hex, wrapped for readability):

```
02
1112131415161718
0102030405060708
a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1
b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2
c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3
d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4
e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5
```

App hash, i.e. SHA-256 of `"sei-apphash"` followed by the serialization:

```
7c3fa46d663fba4e7de80b648d7829533f5daa67fb4330a29799d8625aaf2ca9
```

Verified by [`TestSerializeLayout`](app_hash_test.go) (serialization) and
[`TestHashGoldenVector`](app_hash_test.go) (app hash).
