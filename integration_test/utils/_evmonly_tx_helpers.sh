#!/bin/bash
#
# Tx helpers for the yaml tests of an EVM-only (Autobahn) cluster, the
# counterpart of _tx_helpers.sh for seid's gov, params and block commands,
# which use the EVM JSON-RPC of the node they run in.
#
# Source from a yaml cmd run in a sei-node-N container. The test keys are
# accounts of the test mnemonic, imported on first use into a test keyring:
# voter is account N, node N's evm_voter.

: "${EVMONLY_KEY_HOME:=/tmp/evmonly-test-keys}"
: "${EVMONLY_RPC:=http://localhost:8545}"
: "${PROPOSAL_WAIT_TIMEOUT:=180}"

_EVMONLY_MNEMONIC="test test test test test test test test test test test junk"

# gov.DepositEscrow, the account the gov precompile holds every deposit in
# until its proposal settles.
GOV_DEPOSIT_ESCROW=0x2aF06d22fcaBf33319B35c46c723Da1E04D21CEf

# _evmonly_key_index echoes the test mnemonic account of test key $1.
_evmonly_key_index() {
    case "$1" in
        voter) echo "${ID:?ID, the node id of this container, is not set}" ;;
        proposer) echo 7 ;;
        depositor) echo 8 ;;
        ticker) echo 9 ;;
        *) echo "unknown test key $1" >&2; return 1 ;;
    esac
}

# evmonly_key_address echoes the EVM address of test key $1.
evmonly_key_address() {
    local index; index=$(_evmonly_key_index "$1") || return 1
    cast wallet address --mnemonic "$_EVMONLY_MNEMONIC" --mnemonic-index "$index"
}

# _evmonly_ensure_key imports test key $1 into EVMONLY_KEY_HOME unless it is
# there. It refuses a voter key that is not the node's evm_voter, since a vote
# from any other account carries no voting power.
_evmonly_ensure_key() {
    local name="$1" index
    if seid keys show "$name" --keyring-backend test --home "$EVMONLY_KEY_HOME" >/dev/null 2>&1; then
        return 0
    fi
    index=$(_evmonly_key_index "$name") || return 1
    if [ "$name" = voter ]; then
        local want; want=$(cat "build/generated/node_${ID}/evm_voter.txt" 2>/dev/null)
        if [ "$(evmonly_key_address voter | tr '[:upper:]' '[:lower:]')" != "$(echo "$want" | tr '[:upper:]' '[:lower:]')" ]; then
            echo "test account $index is not node $ID's evm_voter '$want'; is EVM governance on?" >&2
            return 1
        fi
    fi
    echo "$_EVMONLY_MNEMONIC" | seid keys add "$name" --recover --hd-path "m/44'/60'/0'/0/$index" \
        --keyring-backend test --home "$EVMONLY_KEY_HOME" >/dev/null
}

# _evmonly_tx runs `seid tx <args...>` signed by test key $1 and echoes its
# result as JSON once the transaction is included.
_evmonly_tx() {
    local from_key="$1"; shift
    _evmonly_ensure_key "$from_key" || return 1
    seid tx "$@" --from "$from_key" --keyring-backend test --home "$EVMONLY_KEY_HOME" -y --output json
}

# Submit `tx <subcmd> <args...>` from test key $1, echo the code of the
# included transaction, 0 when it succeeded and 1 when it reverted, and return
# nonzero unless it is 0. A transaction seid does not send, such as one whose
# gas estimate fails, echoes nothing and leaves seid's error on stderr. The yaml
# runner does not fail a case on a nonzero return, so a case verifies the code.
# Usage: code=$(submit_tx_and_wait <from-key> <subcmd-and-args...>)
submit_tx_and_wait() {
    local code
    code=$(_evmonly_tx "$@" | jq -r '.code // 0')
    [ -n "$code" ] && echo "$code"
    [ "$code" = 0 ]
}

# Submit a gov proposal from test key $1 with `tx <subcmd> <args...>` and echo
# its id, which the result's submit_proposal event carries as V2's does.
# Usage: id=$(submit_gov_proposal <from-key> <subcmd-and-args...>)
submit_gov_proposal() {
    _evmonly_tx "$@" | jq -r '.logs[0].events[] | select(.type == "submit_proposal") | .attributes[] | select(.key == "proposal_id") | .value'
}

# _evmonly_height echoes the number of the latest block.
_evmonly_height() {
    local hex; hex=$(seid q block 2>/dev/null | jq -r '.number // empty' 2>/dev/null)
    [ -n "$hex" ] && echo $((hex))
}

# _evmonly_make_block sends a 1 wei transfer from the ticker key and waits up
# to 20s for the chain to pass the block it was sent at.
_evmonly_make_block() {
    local before
    _evmonly_ensure_key ticker || return 1
    before=$(_evmonly_height) || return 1
    seid tx evm send 0x0000000000000000000000000000000000000001 1 --from ticker \
        --keyring-backend test --home "$EVMONLY_KEY_HOME" >/dev/null 2>&1 || return 1
    for _ in $(seq 1 20); do
        [ "$(_evmonly_height)" -gt "$before" ] 2>/dev/null && return 0
        sleep 1
    done
    return 1
}

# Make a block each second until proposal $1 reaches status $2, and echo it.
# An EVM-only chain makes a block only for a transaction, and a proposal is
# tallied at the end of the first block past its voting period. Fails when the
# proposal settles with another status, or after PROPOSAL_WAIT_TIMEOUT seconds.
# Usage: status=$(wait_for_proposal_status <proposal-id> <status>)
wait_for_proposal_status() {
    local proposal_id="$1" target_status="$2" status=""
    local deadline=$(($(date +%s) + PROPOSAL_WAIT_TIMEOUT))
    while [ "$(date +%s)" -lt "$deadline" ]; do
        status=$(seid q gov proposal "$proposal_id" --output json 2>/dev/null | jq -r '.status // ""' 2>/dev/null)
        if [ "$status" = "$target_status" ]; then
            echo "$status"
            return 0
        fi
        case "$status" in
            PROPOSAL_STATUS_PASSED | PROPOSAL_STATUS_REJECTED | PROPOSAL_STATUS_FAILED)
                echo "proposal $proposal_id reached terminal status $status while waiting for $target_status" >&2
                return 1
                ;;
        esac
        _evmonly_make_block || true
        sleep 1
    done
    echo "timed out waiting for proposal $proposal_id to reach $target_status (last status=${status:-unknown})" >&2
    return 1
}

# Echo the wei balance of test key $1.
test_key_balance() {
    cast balance "$(evmonly_key_address "$1")" --rpc-url "$EVMONLY_RPC"
}

# Echo the wei balance of the gov precompile's deposit escrow.
gov_escrow_balance() {
    cast balance "$GOV_DEPOSIT_ESCROW" --rpc-url "$EVMONLY_RPC"
}

# Echo the unbonding time, in nanoseconds, the staking precompile applies.
# seid's staking queries have no EVM-only route, so it is read with cast.
staking_unbonding_time() {
    cast call 0x0000000000000000000000000000000000001005 'params()(uint64,uint32,uint32,uint256,uint256)' \
        --rpc-url "$EVMONLY_RPC" | head -1 | cut -d' ' -f1
}
