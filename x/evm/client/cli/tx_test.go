package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/precompiles"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/hd"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keyring"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

func TestGetChainId(t *testing.T) {

	tests := []struct {
		name       string
		chainIdHex string
		chainId    int64
		hasURL     bool
	}{
		{"mainnet chain id", "0x531", 1329, true},
		{"testnet chain id", "0x530", 1328, true},
		{"url error chain id", "", 0, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			//Setup RPC Server with result and get URL
			rpcServer := getRPCServer(t, test.chainIdHex)
			defer rpcServer.Close()

			if test.hasURL {
				chainId, err := getChainId(rpcServer.URL)
				require.NoError(t, err)
				require.Equal(t, *big.NewInt(test.chainId), *chainId)
			} else {
				_, err := getChainId("")
				require.Error(t, err)
			}
		})
	}
}

func TestGetNonce(t *testing.T) {
	//Test nonce is zero for a new wallet
	//Generate a new privateKey from secp256k1 and get public key
	privateKey, err := ecdsa.GenerateKey(crypto.S256(), rand.Reader)
	require.NoError(t, err)

	tests := []struct {
		name      string
		publicKey ecdsa.PublicKey
		nonceHex  string
		nonce     uint64
	}{
		{"new address", privateKey.PublicKey, "0x0", uint64(0)},
		{"active address", privateKey.PublicKey, "0x5", uint64(5)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			//Setup RPC Server with result and get URL
			rpcServer := getRPCServer(t, test.nonceHex)
			defer rpcServer.Close()

			nonce, err := getNonce(rpcServer.URL, test.publicKey)
			require.NoError(t, err)
			require.Equal(t, nonce, test.nonce)
		})
	}
}

func TestGetValue(t *testing.T) {
	commands := map[string]func() *cobra.Command{
		"call-contract":   CmdCallContract,
		"call-precompile": CmdCallPrecompile,
	}
	tests := []struct {
		name  string
		value *string
		want  *big.Int
	}{
		{"default", nil, big.NewInt(0)},
		{"zero", new("0"), big.NewInt(0)},
		{"usei and wei", new("1000000000000123"), big.NewInt(1000000000000123)},
		{"above uint64", new("100000000000000000000"), new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil)},
		{"negative", new("-1"), nil},
		{"not a number", new("1sei"), nil},
		{"empty", new(""), nil},
	}
	for cmdName, newCmd := range commands {
		for _, test := range tests {
			t.Run(cmdName+"/"+test.name, func(t *testing.T) {
				cmd := newCmd()
				if test.value != nil {
					require.NoError(t, cmd.Flags().Set(FlagValue, *test.value))
				}
				got, err := getValue(cmd)
				if test.want == nil {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 0, test.want.Cmp(got), "got %s", got)
			})
		}
	}
}

func TestCallCommandsSendValue(t *testing.T) {
	bank := precompiles.GetPrecompileInfo("bank")
	contract := common.HexToAddress("0x1000000000000000000000000000000000000001")
	tests := []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
		to     common.Address
	}{
		{"call-contract", CmdCallContract, []string{contract.Hex(), "00"}, contract},
		{"call-precompile", CmdCallPrecompile, []string{"bank", "sendNative", "sei1recipient"}, bank.Address},
	}
	values := []string{"0", "1000000000000123", "100000000000000000000"}
	for _, test := range tests {
		for _, value := range values {
			t.Run(test.name+"/"+value, func(t *testing.T) {
				rpcServer, sent := getSendTxRPCServer(t)
				defer rpcServer.Close()

				cmd := test.newCmd()
				cmd.SetContext(newTestClientContext(t, "sender"))
				cmd.SetArgs(append(test.args,
					"--from=sender",
					"--nonce=0",
					"--"+FlagRPC+"="+rpcServer.URL,
					"--"+FlagValue+"="+value,
				))
				require.NoError(t, cmd.Execute())

				tx := <-sent
				want, _ := new(big.Int).SetString(value, 10)
				require.Equal(t, 0, want.Cmp(tx.Value()), "sent value %s", tx.Value())
				require.Equal(t, test.to, *tx.To())
			})
		}
	}
}

// newTestClientContext returns a context that carries a client.Context with an
// in-memory keyring holding one secp256k1 key named from.
func newTestClientContext(t *testing.T, from string) context.Context {
	kr := keyring.NewInMemory()
	_, _, err := kr.NewMnemonic(from, keyring.English, sdk.FullFundraiserPath, "", hd.Secp256k1)
	require.NoError(t, err)
	clientCtx := client.Context{}.WithKeyring(kr)
	return context.WithValue(context.Background(), client.ClientContextKey, &clientCtx)
}

// getSendTxRPCServer returns an EVM RPC server that answers eth_chainId and
// delivers every transaction it receives through eth_sendRawTransaction on the
// returned channel.
func getSendTxRPCServer(t *testing.T) (*httptest.Server, <-chan *ethtypes.Transaction) {
	sent := make(chan *ethtypes.Transaction, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []string        `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		var result string
		switch req.Method {
		case "eth_chainId":
			result = "0x531"
		case "eth_sendRawTransaction":
			raw, err := hexutil.Decode(req.Params[0])
			require.NoError(t, err)
			tx := new(ethtypes.Transaction)
			require.NoError(t, tx.UnmarshalBinary(raw))
			sent <- tx
			result = tx.Hash().Hex()
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
		}

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		}))
	}))
	return server, sent
}

func getRPCServer(t *testing.T, result string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		//Standard method call response from POST request to RPC
		response := map[string]any{
			"jsonrpc": "2.0",
			"id":      "send-cli",
			"result":  result,
		}

		//Adjust to default GET response if not POST
		if r.Method != http.MethodPost {
			response = map[string]any{
				"sei": []map[string]any{
					{
						"id":    "evm:local",
						"alias": "sei",
						"state": "OK",
					},
				},
			}
		}

		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(response)
		require.NoError(t, err)
	}))
}
