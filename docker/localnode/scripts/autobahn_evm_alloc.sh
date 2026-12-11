#!/usr/bin/env sh
# Writes the Autobahn genesis evm_alloc JSON to $1, for gen-autobahn-config's
# --evm-alloc. Every node of a cluster writes the same file.
#
# It is the file EVM_ALLOC_FILE names when set, otherwise EVM_ALLOC. Without
# either, it gives 1,000,000,000 SEI to each of the first 11 accounts of the
# test mnemonic, whose last one is the Autobahn admin key (step2_genesis.sh),
# to the seilocal accounts of contracts/hardhat.config.js, and to the
# TestAutobahnStartup sender (integration_test/runner).
set -e

OUT=${1:?usage: autobahn_evm_alloc.sh <output file>}

if [ -n "$EVM_ALLOC_FILE" ]; then
  cp "$EVM_ALLOC_FILE" "$OUT"
  exit 0
fi
if [ -n "$EVM_ALLOC" ]; then
  printf '%s' "$EVM_ALLOC" > "$OUT"
  exit 0
fi

BALANCE=0x33b2e3c9fd0803ce8000000
SEP=""
{
  printf '{'
  for address in \
    0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266 0x70997970C51812dc3A010C7d01b50e0d17dc79C8 \
    0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC 0x90F79bf6EB2c4f870365E785982E1f101E93b906 \
    0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65 0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc \
    0x976EA74026E726554dB657fA54763abd0C3a0aa9 0x14dC79964da2C08b23698B3D3cc7Ca32193d9955 \
    0x23618e81E3f5cdF7f54C3d65f7FBc0aBf5B21E8f 0xa0Ee7A142d267C1f36714E4a8F75612F20a79720 \
    0xBcd4042DE499D14e55001CcbB24a551F3b954096 \
    0xF87A299e6bC7bEba58dbBe5a5Aa21d49bCD16D52 0x817E1414b633948e50101Df0b722DeA5f8C29109 \
    0x08366467d4463b3Ba5cc37d9F687F7A1Ad25EfEB; do
    printf '%s"%s":"%s"' "$SEP" "$address" "$BALANCE"
    SEP=","
  done
  printf '}'
} > "$OUT"
