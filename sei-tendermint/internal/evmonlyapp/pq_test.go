package evmonlyapp

import (
	"crypto/ecdsa"
	"math/big"
	"slices"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const pqTestGas = 21_000 + 100_000

// pqChain is a chain whose genesis holds the PQ registry.
type pqChain struct {
	t      *testing.T
	app    *evmOnlyApplication
	signer *abevm.Signer
	height int64
}

func newPQChain(t *testing.T, workers int) *pqChain {
	t.Helper()
	execution := gigaconfig.DefaultConfig.Execution
	execution.OCCWorkers = workers
	config, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storage := openEVMOnlyTestStorage(t, config)
	alloc := evmOnlyTestAlloc(1)
	alloc.Accounts[abevm.PQRegistry] = evmonly.GenesisAccount{Nonce: 1, Code: abevm.PQRegistryCode()}
	app, err := NewEVMOnlyApplication(evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(t, storage, nil, 1),
		execution, utils.None[precompiles.Registry](), alloc, utils.None[string]())
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	c := &pqChain{t: t, app: app.(*evmOnlyApplication)}
	c.signer = c.newSigner()
	c.signer.SetPQState(c.app.OpenPQState)
	return c
}

func (c *pqChain) newSigner() *abevm.Signer {
	return abevm.NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), 0, 4)
}

func (c *pqChain) parse(raw ...abevm.RawTx) []abevm.EvmTx {
	c.t.Helper()
	txs, dropped := c.signer.ParseValidTxs(raw)
	require.Empty(c.t, dropped)
	return txs
}

// block finalizes the next block with txs and returns the gas it used.
func (c *pqChain) block(txs []abevm.EvmTx) uint64 {
	c.t.Helper()
	c.height++
	req := evmOnlyTestBlock(c.app, c.height)
	req.Txs = txs
	resp, err := c.app.FinalizeBlock(c.t.Context(), req)
	require.NoError(c.t, err)
	require.NoError(c.t, c.app.AwaitCommits())
	return resp.GasUsed
}

func (c *pqChain) nonce(addr common.Address) uint64 {
	c.t.Helper()
	nonce, err := c.app.EvmNonceAt(addr, c.height)
	require.NoError(c.t, err)
	return nonce
}

func (c *pqChain) classical(key *ecdsa.PrivateKey, nonce uint64, to *common.Address, data []byte) abevm.RawTx {
	c.t.Helper()
	fee := big.NewInt(evmOnlyMinGasPrice)
	tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)),
		&ethtypes.DynamicFeeTx{ChainID: new(big.Int).SetUint64(evmOnlyTestChainID), Nonce: nonce, GasTipCap: fee, GasFeeCap: fee, Gas: 700_000, To: to, Data: data})
	require.NoError(c.t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(c.t, err)
	return raw
}

func pqKey(t *testing.T, seed byte) ([]byte, *mldsa44.PrivateKey) {
	t.Helper()
	pk, sk := mldsa44.NewKeyFromSeed(&[32]byte{seed})
	raw, err := pk.MarshalBinary()
	require.NoError(t, err)
	return raw, sk
}

func pqTransfers(sender common.Address, first uint64, count int) []*abevm.PQTx {
	txs := make([]*abevm.PQTx, count)
	for i := range txs {
		to := common.Address{0xaa, byte(i)}
		txs[i] = &abevm.PQTx{ChainID: new(big.Int).SetUint64(evmOnlyTestChainID), Nonce: first + uint64(i), //nolint:gosec // i is non-negative.
			GasTipCap: big.NewInt(evmOnlyMinGasPrice), GasFeeCap: big.NewInt(evmOnlyMinGasPrice), Gas: pqTestGas, To: &to, Value: big.NewInt(5), Sender: sender}
	}
	return txs
}

// batch returns the transactions of a signed batch as a block holds them.
func (c *pqChain) batch(sender common.Address, first uint64, count int, sk *mldsa44.PrivateKey) []abevm.RawTx {
	c.t.Helper()
	txs := pqTransfers(sender, first, count)
	_, err := abevm.SignPQBatch(txs, sk)
	require.NoError(c.t, err)
	raw := make([]abevm.RawTx, len(txs))
	for i, tx := range txs {
		raw[i] = tx.Encode()
	}
	return raw
}

func (c *pqChain) single(sender common.Address, nonce uint64, sk *mldsa44.PrivateKey) abevm.RawTx {
	c.t.Helper()
	raw, err := abevm.SignPQTx(pqTransfers(sender, nonce, 1)[0], sk)
	require.NoError(c.t, err)
	return raw
}

func forEachPQChain(t *testing.T, run func(t *testing.T, c *pqChain)) {
	t.Helper()
	for name, workers := range map[string]int{"sequential": 1, "parallel": 4} {
		t.Run(name, func(t *testing.T) { run(t, newPQChain(t, workers)) })
	}
}

func TestPQBatchEndToEnd(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		key := newEVMOnlyTestKey()
		sender := crypto.PubkeyToAddress(key.PublicKey)
		pub, sk := pqKey(t, 7)
		registerGas := c.block(c.parse(c.classical(key, 0, &abevm.PQRegistry, pub)))
		require.Less(t, registerGas, uint64(500_000))

		txs := pqTransfers(sender, 1, 16)
		envelope, err := abevm.SignPQBatch(txs, sk)
		require.NoError(t, err)
		submitted, err := c.signer.ParseSubmission(envelope)
		require.NoError(t, err)
		require.Len(t, submitted, 16)
		raw := make([]abevm.RawTx, len(submitted))
		for i, tx := range submitted {
			_, err := c.app.CheckTx(tx.EvmTx())
			require.NoError(t, err)
			raw[i] = tx.Raw()
		}
		before, err := c.app.EvmBalanceAt(sender, c.height)
		require.NoError(t, err)
		gas := c.block(c.parse(raw...))
		after, err := c.app.EvmBalanceAt(sender, c.height)
		require.NoError(t, err)
		require.Equal(t, uint64(17), c.nonce(sender))
		spent := new(big.Int).Sub(before.ToBig(), after.ToBig())
		require.Equal(t, new(big.Int).Add(new(big.Int).Mul(new(big.Int).SetUint64(gas), big.NewInt(evmOnlyMinGasPrice)), big.NewInt(16*5)), spent)
		t.Log("register gas", registerGas, "batch gas per tx", gas/16)

		_, err = c.signer.ParseSubmission(raw[0])
		require.ErrorIs(t, err, abevm.ErrTxRejected, "a batch's first transaction alone")
		_, err = c.signer.ParseSubmission(raw[1])
		require.ErrorIs(t, err, abevm.ErrTxRejected, "a later batch transaction alone")
		_, dropped := c.signer.ParseValidTxs(raw[1:])
		require.Len(t, dropped, 15, "a block without the batch's signature")
	})
}

// SIP-8 runs a batch only when the block's canonical order holds all of it.
func TestPQPartialBatchesDoNotExecute(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		key := newEVMOnlyTestKey()
		sender := crypto.PubkeyToAddress(key.PublicKey)
		pub, sk := pqKey(t, 7)
		c.block(c.parse(c.classical(key, 0, &abevm.PQRegistry, pub)))

		for missing := range 4 {
			batch := c.batch(sender, 1, 4, sk)
			txs, dropped := c.signer.ParseValidTxs(slices.Delete(batch, missing, missing+1))
			require.Empty(t, txs)
			require.Len(t, dropped, 3)
		}

		// A better paid transaction takes the nonce of the batch's second.
		rival := pqTransfers(sender, 2, 1)[0]
		rival.GasTipCap = big.NewInt(3 * evmOnlyMinGasPrice)
		rival.GasFeeCap = rival.GasTipCap
		raw, err := abevm.SignPQTx(rival, sk)
		require.NoError(t, err)
		c.block(c.parse(append(c.batch(sender, 1, 3, sk), raw)...))
		require.Equal(t, uint64(1), c.nonce(sender))

		c.block(c.parse(c.single(sender, 1, sk)))
		c.block(c.parse(c.batch(sender, 1, 3, sk)...))
		require.Equal(t, uint64(2), c.nonce(sender), "a batch from below the sender's nonce")
		c.block(c.parse(c.batch(sender, 2, 3, sk)...))
		require.Equal(t, uint64(5), c.nonce(sender))
	})
}

func TestPQForgeriesDoNotExecute(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		victimKey, attackerKey := newEVMOnlyTestKey(), newEVMOnlyTestKey()
		victim, attacker := crypto.PubkeyToAddress(victimKey.PublicKey), crypto.PubkeyToAddress(attackerKey.PublicKey)
		victimPub, _ := pqKey(t, 1)
		attackerPub, attackerSK := pqKey(t, 2)
		c.block(c.parse(c.classical(victimKey, 0, &abevm.PQRegistry, victimPub), c.classical(attackerKey, 0, &abevm.PQRegistry, attackerPub)))

		// Signed by the attacker's key, alone and as a batch.
		_, err := c.signer.ParseSubmission(c.single(victim, 1, attackerSK))
		require.ErrorIs(t, err, abevm.ErrTxRejected)
		c.block(c.parse(c.single(victim, 1, attackerSK)))
		c.block(c.parse(c.batch(victim, 1, 3, attackerSK)...))
		require.Equal(t, uint64(1), c.nonce(victim))

		// A forged copy of a valid batch's first transaction does not stop the batch.
		good := c.batch(attacker, 1, 3, attackerSK)
		_, otherSK := pqKey(t, 3)
		forged := c.batch(attacker, 1, 3, otherSK)
		c.block(c.parse(forged[0], good[0], good[1], good[2]))
		require.Equal(t, uint64(4), c.nonce(attacker))
	})
}

// An account with a PQ key can no longer be spent from with ECDSA, which a quantum computer breaks.
func TestPQKeyRetiresECDSA(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		key, otherKey := newEVMOnlyTestKey(), newEVMOnlyTestKey()
		sender := crypto.PubkeyToAddress(key.PublicKey)
		pub, sk := pqKey(t, 7)
		c.block(c.parse(c.classical(key, 0, &abevm.PQRegistry, pub)))

		to := common.Address{0xcc}
		stolen := c.parse(c.classical(key, 1, &to, nil))
		_, err := c.app.CheckTx(stolen[0])
		require.Error(t, err)
		c.block(stolen)
		require.Equal(t, uint64(1), c.nonce(sender))

		// Nor can an ECDSA-signed EIP-7702 delegation give its account away.
		delegate := func(key, authority *ecdsa.PrivateKey, nonce, authNonce uint64) []abevm.EvmTx {
			auth, err := ethtypes.SignSetCode(authority, ethtypes.SetCodeAuthorization{ChainID: *uint256.NewInt(evmOnlyTestChainID), Address: common.Address{0xde}, Nonce: authNonce})
			require.NoError(t, err)
			fee := uint256.NewInt(evmOnlyMinGasPrice)
			tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), &ethtypes.SetCodeTx{
				ChainID: uint256.NewInt(evmOnlyTestChainID), Nonce: nonce, GasTipCap: fee, GasFeeCap: fee, Gas: 200_000, To: to, AuthList: []ethtypes.SetCodeAuthorization{auth}})
			require.NoError(t, err)
			raw, err := tx.MarshalBinary()
			require.NoError(t, err)
			return c.parse(raw)
		}
		c.block(delegate(otherKey, key, 0, 1))
		code, err := c.app.EvmCodeAt(sender, c.height)
		require.NoError(t, err)
		require.Empty(t, code)
		unbound := newEVMOnlyTestKey()
		c.block(delegate(otherKey, unbound, 0, 0))
		code, err = c.app.EvmCodeAt(crypto.PubkeyToAddress(unbound.PublicKey), c.height)
		require.NoError(t, err)
		require.NotEmpty(t, code, "an account without a PQ key can still delegate")

		c.block(c.parse(c.single(sender, 1, sk)))
		require.Equal(t, uint64(2), c.nonce(sender))
	})
}

// What a block executes depends on its parent's state, not on the state a node had when it parsed the block.
func TestPQAuthorizationIgnoresWhenTheBlockWasParsed(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		key := newEVMOnlyTestKey()
		sender := crypto.PubkeyToAddress(key.PublicKey)
		oldPub, oldSK := pqKey(t, 7)
		newPub, newSK := pqKey(t, 8)

		// Parsed before the key it needs exists.
		early := c.parse(c.batch(sender, 1, 3, oldSK)...)
		c.block(c.parse(c.classical(key, 0, &abevm.PQRegistry, oldPub)))
		c.block(early)
		require.Equal(t, uint64(4), c.nonce(sender))

		// Parsed, and valid, before its key was replaced.
		stale := c.parse(c.single(sender, 5, oldSK))
		fresh := c.parse(c.single(sender, 5, newSK))
		rotate := pqTransfers(sender, 4, 1)[0]
		rotate.To, rotate.Data, rotate.Value, rotate.Gas = &abevm.PQRegistry, newPub, new(big.Int), 700_000
		raw, err := abevm.SignPQTx(rotate, oldSK)
		require.NoError(t, err)
		c.block(c.parse(raw))
		require.Equal(t, uint64(5), c.nonce(sender))
		c.block(stale)
		require.Equal(t, uint64(5), c.nonce(sender), "the replaced key no longer signs")
		c.block(fresh)
		require.Equal(t, uint64(6), c.nonce(sender))

		// A signer that never checks ahead gives the same result.
		unchecked, dropped := c.newSigner().ParseValidTxs(c.batch(sender, 6, 2, newSK))
		require.Empty(t, dropped)
		c.block(unchecked)
		require.Equal(t, uint64(8), c.nonce(sender))
	})
}
