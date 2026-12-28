#!/usr/bin/env sh

# Input parameters
NODE_ID=${ID:-0}
CLUSTER_SIZE=${CLUSTER_SIZE:-1}

echo "Preparing genesis file"

ACCOUNT_NAME="admin"
echo "Adding account $ACCOUNT_NAME"
if [ "$AUTOBAHN" = "true" ]; then
  # Account 10 of the test mnemonic, which autobahn_evm_alloc.sh funds in the
  # EVM genesis.
  printf "test test test test test test test test test test test junk\n12345678\n12345678\n" |
    seid keys add $ACCOUNT_NAME --recover --hd-path "m/44'/60'/0'/0/10" >/dev/null 2>&1
else
  printf "12345678\n12345678\ny\n" | seid keys add $ACCOUNT_NAME >/dev/null 2>&1
fi

override_genesis() {
  cat ~/.sei/config/genesis.json | jq "$1" > ~/.sei/config/tmp_genesis.json && mv ~/.sei/config/tmp_genesis.json ~/.sei/config/genesis.json;
}

override_genesis '.app_state["mint"]["params"]["mint_denom"]="usei"'
override_genesis '.app_state["staking"]["params"]["bond_denom"]="usei"'
override_genesis '.app_state["slashing"]["params"]["signed_blocks_window"]="10000"'
override_genesis '.app_state["slashing"]["params"]["min_signed_per_window"]="0.050000000000000000"'
override_genesis '.app_state["staking"]["params"]["max_validators"]="50"'
override_genesis '.consensus_params["block"]["max_gas"]="35000000"'
# Set MaxGasWanted to be 2x of MaxGas, similar to mainnet, in order to avoid false-positive gas related issue reports. 
override_genesis '.consensus_params["block"]["max_gas_wanted"]="70000000"'
override_genesis '.app_state["staking"]["params"]["unbonding_time"]="10s"'

if [ "$AUTOBAHN" = "true" ]; then
  # contracts/test/lib.js and integration_test/autobahn sign for this EVM chain ID.
  override_genesis '.autobahn.evm_chain_id="713700"'
fi

# Set a token release schedule for the genesis file
start_date="$(date +"%Y-%m-%d")"
end_date="$(date -d "+3 days" +"%Y-%m-%d")"
override_genesis ".app_state[\"mint\"][\"params\"][\"token_release_schedule\"]=[{\"start_date\": \"$start_date\", \"end_date\": \"$end_date\", \"token_release_amount\": \"999999999999\"}]"


# We already added node0's genesis account in configure_init, remove it here since we're going to re-add it in the "add genesis accounts" step
override_genesis '.app_state["auth"]["accounts"]=[]'
override_genesis '.app_state["bank"]["balances"]=[]'
override_genesis '.app_state["genutil"]["gen_txs"]=[]'
override_genesis '.app_state["bank"]["denom_metadata"]=[{"denom_units":[{"denom":"UATOM","exponent":6,"aliases":["UATOM"]}],"base":"uatom","display":"uatom","name":"UATOM","symbol":"UATOM"}]'

# gov parameters
override_genesis '.app_state["gov"]["deposit_params"]["min_deposit"][0]["denom"]="usei"'
override_genesis '.app_state["gov"]["deposit_params"]["min_expedited_deposit"][0]["denom"]="usei"'
override_genesis '.app_state["gov"]["deposit_params"]["max_deposit_period"]="100s"'
override_genesis '.app_state["gov"]["voting_params"]["voting_period"]="30s"'
override_genesis '.app_state["gov"]["voting_params"]["expedited_voting_period"]="15s"'
override_genesis '.app_state["gov"]["tally_params"]["quorum"]="0.5"'
override_genesis '.app_state["gov"]["tally_params"]["threshold"]="0.5"'
override_genesis '.app_state["gov"]["tally_params"]["expedited_quorum"]="0.9"'
override_genesis '.app_state["gov"]["tally_params"]["expedited_threshold"]="0.9"'

# add genesis accounts for each node
while read account; do
  echo "Adding: $account"
  seid add-genesis-account "$account" 1000000000000000000000usei,1000000000000000000000uusdc,1000000000000000000000uatom
done <build/generated/genesis_accounts.txt

# add funds to admin account
printf "12345678\n" | seid add-genesis-account admin 1000000000000000000000usei,1000000000000000000000uusdc,1000000000000000000000uatom

mkdir -p ~/exported_keys
cp -r build/generated/gentx/* ~/.sei/config/gentx
cp -r build/generated/exported_keys ~/exported_keys

# add validators to genesis
/usr/bin/add_validator_to_gensis.sh

# collect gentxs
echo "Collecting all gentx"
seid collect-gentxs >/dev/null 2>&1

if [ "$AUTOBAHN" = "true" ]; then
  # autobahn_evm_alloc.sh writes the genesis accounts; EVM_PREINSTALLS picks
  # the standard contracts added to them, defaulting to all of them.
  EVM_ALLOC_JSON="$HOME/.sei/config/evm_alloc.json"
  MERGED_ALLOC_JSON="$HOME/.sei/config/evm_alloc_merged.json"
  sh docker/localnode/scripts/autobahn_evm_alloc.sh "$EVM_ALLOC_JSON" ||
    { echo "ERROR: writing the EVM genesis alloc failed" >&2; exit 1; }
  if [ -n "$EVM_PREINSTALLS" ]; then
    set -- --evm-preinstalls "$EVM_PREINSTALLS"
  else
    set --
  fi
  seid tendermint gen-evm-alloc --evm-alloc "$EVM_ALLOC_JSON" "$@" --evm-chain-id 713700 --output "$MERGED_ALLOC_JSON" ||
    { echo "ERROR: gen-evm-alloc failed" >&2; exit 1; }
  set --
  for i in $(seq 0 $((CLUSTER_SIZE - 1))); do
    set -- "$@" "build/generated/node_${i}"
  done
  if [ -n "$EVM_GOVERNANCE_VOTING_PERIOD" ]; then
    set -- "$@" --evm-governance-voting-period "$EVM_GOVERNANCE_VOTING_PERIOD"
  fi
  if [ -n "$EVM_STAKING_SELF_DELEGATION_SEI" ]; then
    set -- "$@" --evm-staking-self-delegation-sei "$EVM_STAKING_SELF_DELEGATION_SEI"
  fi
  AUTOBAHN_GENESIS_JSON="$HOME/.sei/config/autobahn_genesis.json"
  seid tendermint gen-autobahn-genesis "$@" --output "$AUTOBAHN_GENESIS_JSON" ||
    { echo "ERROR: gen-autobahn-genesis failed" >&2; exit 1; }
  jq --slurpfile alloc "$MERGED_ALLOC_JSON" --slurpfile ab "$AUTOBAHN_GENESIS_JSON" \
    '.autobahn = ((.autobahn // {}) + $ab[0] + {evm_alloc: $alloc[0]})' \
    ~/.sei/config/genesis.json > ~/.sei/config/tmp_genesis.json &&
    mv ~/.sei/config/tmp_genesis.json ~/.sei/config/genesis.json ||
    { echo "ERROR: patching autobahn genesis fields into genesis.json failed" >&2; exit 1; }
  rm -f "$MERGED_ALLOC_JSON" "$AUTOBAHN_GENESIS_JSON"
fi

cp ~/.sei/config/genesis.json build/generated/genesis.json
echo "Genesis file has been created successfully"
