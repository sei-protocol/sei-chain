# Dynasty Proofs

**Dynasty proof version:** 1. **Validator set version:** 1.

This document defines dynasty proofs, which let a party that trusts the validator set of one Autobahn epoch learn
the validator set of a later epoch without following the chain in between. It defines:

- the validator set, one epoch's validators and their weights
- the validator set row, where the chain records the next epoch's validator set
- the dynasty proof, a chain of signed state proofs of that row

It builds on the [BUD specification](../bud/bud_spec.md), whose notation it uses, and on its signed state proof.

## Terms

- **epoch:** an Autobahn epoch, the span of blocks one validator set signs. The `epoch` field of a block's
  [app hash data](../apphash_spec.md) is the epoch the block belongs to.
- **validator set:** the validators of one epoch, each with a signature scheme, a public key and a weight.
- **anchor:** a validator set the verifier trusts without proof. In the worst case it is the genesis validator set.
- **epoch proof:** the signed state proof of the validator set row in the last block of an epoch.
- **dynasty proof:** a sequence of epoch proofs, each signed by a quorum of the validator set the one before it
  proves, the first signed by a quorum of the anchor.

## Validator set

### Purpose

The validators of one epoch, which sign the app votes of that epoch's blocks. A verifier that trusts a validator
set can authenticate a [signed state proof](../bud/bud_spec.md#signed-state-proof) of a block that set signed.

### Schema

**Version:** validator set version 1.

A validator set holds:

- `epoch`: the epoch whose blocks the validators sign
- `validators`: at least one validator, strictly ascending by public key

Each validator holds:

- `scheme`: the [signature scheme](../bud/bud_spec.md#signature-schemes) it signs under
- `publicKey`: its public key, of the length its scheme defines
- `weight`: its voting weight, at least 1

The weights sum to at most 2^64 − 1. The quorum of a validator set whose weights sum to `total` is
`total − ⌊(total − 1) / 3⌋`.

#### Serialization

A serialized validator set is the fields below, in order, with no padding or separators.

|     Size | Field        | Encoding                                                  |
|---------:|--------------|-----------------------------------------------------------|
|        1 | `version`    | `u8`, the validator set version, `1` for this document    |
|        8 | `epoch`      | `u64be`                                                   |
|        4 | `count`      | `u32be` of the number of validators                       |
| variable | `validators` | each validator's `u8(scheme) ‖ publicKey ‖ u64be(weight)` |

### Verification

A decoder reads `version` from the first byte and rejects any version it does not support. It then rejects, as an
error:

- input that ends before the end of a field
- a `count` of 0
- a validator of a scheme it does not support
- a validator of weight 0
- validators whose public keys are not strictly ascending, which includes a key appearing twice
- weights that sum to more than 2^64 − 1
- input that continues after the last validator

### Test vector

The validator set of epoch 5 whose members are the signers whose Ed25519 seeds are `SHA-256(u64be(1))`,
`SHA-256(u64be(2))` and `SHA-256(u64be(3))`, of weights 10, 20 and 30. Ordered by public key, they are signers 3, 2
and 1.

| Signer | `publicKey`                                                        | `weight` |
|-------:|--------------------------------------------------------------------|---------:|
|      3 | `694312c4794c6a4fda739ca7d77fc4a654d96cbd73ee27cd0a0ab5321f6d3bf4` |       30 |
|      2 | `f25f8ba923d2406fdcaeef5f57abd67cdae3be33585ffba59d148c12aa35b51e` |       20 |
|      1 | `f26e009336669279bd6e14130e7bf8d2c36ed0d82937e604dce2141c8562474b` |       10 |

The serialized set, one field per line, in hex:

```
version     01
epoch       0000000000000005
count       00000003
validators  00 694312c4794c6a4fda739ca7d77fc4a654d96cbd73ee27cd0a0ab5321f6d3bf4 000000000000001e
            00 f25f8ba923d2406fdcaeef5f57abd67cdae3be33585ffba59d148c12aa35b51e 0000000000000014
            00 f26e009336669279bd6e14130e7bf8d2c36ed0d82937e604dce2141c8562474b 000000000000000a
```

Its weights sum to 60, and its quorum is 41.

Verified by [`TestSpecValidatorSetVector`](dynasty_spec_vector_test.go).

## Validator set row

### Purpose

The live state database row in which the chain records, on the last block of each epoch, the validator set of the
next epoch. Its budlet in that block is what an epoch proof proves.

### Schema

The row is a misc row of the live state database. Its key is the ASCII bytes `autobahn/next_validator_set`. Its
payload is the misc value version `0x00` followed by the serialized validator set.

The last block of epoch `e` writes the validator set of epoch `e + 1` to the row.

### Test vector

The row's key, in hex:

```
6175746f6261686e2f6e6578745f76616c696461746f725f736574
```

When the row holds the validator set test vector, its payload is `00` followed by that set's serialization, and the
payload's value hash is

```
74d401732486a11962e7f6d72d2effb4a6678ada9bd1c0642af8d8c53e0529fb
```

Verified by [`TestSpecValidatorSetVector`](dynasty_spec_vector_test.go).

## Dynasty proof

### Purpose

A dynasty proof proves the validator set of its end epoch to a verifier that trusts the validator set of its start
epoch, the anchor. Each entry is an epoch proof. The first entry is signed by a quorum of the anchor, and each later
entry by a quorum of the validator set the entry before it proves. The last entry proves the end epoch's set.

An entry need not be the epoch proof of the epoch right after the set that verifies it. While a validator set still
holds a quorum of the signers of a later epoch proof, a dynasty proof may skip the epoch proofs in between.

### Schema

**Versions:** dynasty proof version 1, signed state proof version 1, validator set version 1.

A dynasty proof holds:

- `chainID`: the EVM chain ID of the chain the proof is about
- `startEpoch`: the epoch of the anchor
- `endEpoch`: the epoch of the validator set the proof proves, above `startEpoch`
- `entries`: at least one signed state proof, in the order they are verified

The header fields restate what the entries prove, so that a verifier can reject a proof for the wrong chain or the
wrong epochs before verifying any entry. The verifier checks them against the entries.

#### Serialization

A serialized dynasty proof is the fields below, in order, with no padding or separators.

|     Size | Field        | Encoding                                               |
|---------:|--------------|--------------------------------------------------------|
|        1 | `version`    | `u8`, the dynasty proof version, `1` for this document |
|        8 | `chainID`    | `u64be`                                                |
|        8 | `startEpoch` | `u64be`                                                |
|        8 | `endEpoch`   | `u64be`                                                |
|        4 | `count`      | `u32be` of the number of entries                       |
| variable | `entries`    | each entry's `u32be(len(entry)) ‖ entry`               |

`entry` is the entry's signed state proof serialization.

### Verification

A decoder reads `version` from the first byte and rejects any version it does not support. It then rejects, as an
error:

- input that ends before the end of `count`, before an entry length, or before the end of an entry
- an entry the signed state proof decoder rejects
- input that continues after the last entry
- a `count` of 0
- a `startEpoch` not below `endEpoch`

A verifier that follows the chain `chainID'` and trusts the anchor `A` sets `V = A` and rejects the proof unless:

- `chainID = chainID'`
- the epoch of `A` is `startEpoch`
- for each entry, in order:
  - the `chainID` of its app hash data is `chainID'`
  - the entry verifies as a [signed state proof](../bud/bud_spec.md#signed-state-proof) against `V`
  - the key of its budlet is the validator set row's key
  - its budlet carries `value` raw
  - `value` is the misc value version `0x00` followed by a validator set the validator set decoder accepts
  - the epoch of that validator set is the `epoch` of the entry's app hash data plus 1
- after each entry, `V` becomes the validator set it proves
- after the last entry, the epoch of `V` is `endEpoch`

The proof proves that `V` is the validator set of `endEpoch`.

A signature from a key that is not a member of `V` fails the entry, even when the other signatures reach the
quorum. A builder includes only the signatures of members.

### Construction

A builder stores every epoch proof with every signature it collected. Asked for the dynasty proof from an anchor of
epoch `s` to the validator set of epoch `t`, it starts with `V` the anchor and `e = s`, and while `e < t`:

1. The proof of epoch `e` must reach the quorum of `V`, counting only signers that are members of `V` under the
   scheme `V` holds them under.
2. Let `l` be the last epoch below `t` such that the proofs of every epoch from `e` through `l` reach the quorum of
   `V`.
3. Append the proof of epoch `l`, keeping only the signatures of members of `V`.
4. `V` becomes the validator set the proof of epoch `l` proves, and `e ← l + 1`.

The last entry is always the proof of epoch `t − 1`. Any sequence of entries that satisfies the verification rules is
a valid dynasty proof, whether or not it was built this way.

### Test vectors

Dynasty proofs over simulated validator histories are in `testdata/golden/dynasty-proof-v1.json`, each with its
anchor and the validator set it proves, verified by [`TestDynastyGolden`](dynasty_golden_test.go).
