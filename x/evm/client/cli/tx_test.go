package cli

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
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
		{"zero", ptr("0"), big.NewInt(0)},
		{"usei and wei", ptr("1000000000000123"), big.NewInt(1000000000000123)},
		{"above uint64", ptr("100000000000000000000"), new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil)},
		{"negative", ptr("-1"), nil},
		{"not a number", ptr("1sei"), nil},
		{"empty", ptr(""), nil},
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

func ptr(s string) *string { return &s }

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
