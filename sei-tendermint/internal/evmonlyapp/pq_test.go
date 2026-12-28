package evmonlyapp

import (
	"crypto/ecdsa"
	"math/big"
	"slices"
	"testing"

	"github.com/cloudflare/circl/sign"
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
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const pqTestGas = 21_000 + 250_000

// pqTestAccounts is how many accounts a pqChain has at genesis.
const pqTestAccounts = 3

// pqChain is a PQ chain whose accounts use scheme. The accounts of the PQ keys of seeds 1 to pqTestAccounts exist, at nonce 1.
type pqChain struct {
	t      *testing.T
	scheme *pqsig.Scheme
	app    *evmOnlyApplication
	signer *abevm.Signer
	height int64
}

func newPQChain(t *testing.T, scheme *pqsig.Scheme, workers int) *pqChain {
	t.Helper()
	c := &pqChain{t: t, scheme: scheme}
	execution := gigaconfig.DefaultConfig.Execution
	execution.OCCWorkers = workers
	config, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	storage := openEVMOnlyTestStorage(t, config)
	alloc := evmOnlyTestAlloc(1)
	bindings := map[common.Hash]common.Hash{}
	for seed := range byte(pqTestAccounts) {
		pub, _ := c.key(seed + 1)
		address, _ := c.account(seed + 1)
		id, code := abevm.PQGenesisKey(pub)
		alloc.Accounts[id] = evmonly.GenesisAccount{Nonce: 1, Code: code}
		alloc.Accounts[address] = evmonly.GenesisAccount{Nonce: 1, Balance: new(uint256.Int).Lsh(uint256.NewInt(1), 100)}
		bindings[abevm.PQKeySlot(address)] = common.BytesToHash(id[:])
	}
	alloc.Accounts[abevm.PQRegistry] = evmonly.GenesisAccount{Nonce: 1, Code: abevm.PQRegistryCode(), Storage: bindings}
	app, err := NewEVMOnlyApplication(evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(t, storage, nil, 1),
		execution, utils.None[precompiles.Registry](), alloc, utils.None[string]())
	require.NoError(t, err)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	c.app = app.(*evmOnlyApplication)
	c.signer = c.newSigner()
	c.signer.SetPQState(c.app.OpenPQState)
	c.block(nil) // commits genesis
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

func pqKey(t *testing.T, scheme *pqsig.Scheme, seed byte) ([]byte, sign.PrivateKey) {
	t.Helper()
	encodedSeed := [32]byte{seed}
	pk, sk := scheme.DeriveKey(encodedSeed[:])
	raw, err := pk.MarshalBinary()
	require.NoError(t, err)
	return raw, sk
}

// key returns the PQ key of seed.
func (c *pqChain) key(seed byte) ([]byte, sign.PrivateKey) {
	c.t.Helper()
	return pqKey(c.t, c.scheme, seed)
}

// account returns the address and the key of the account of seed's PQ key.
func (c *pqChain) account(seed byte) (common.Address, sign.PrivateKey) {
	c.t.Helper()
	pub, sk := c.key(seed)
	address, err := abevm.PQAddress(pub)
	require.NoError(c.t, err)
	return address, sk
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
func (c *pqChain) batch(sender common.Address, first uint64, count int, sk sign.PrivateKey) []abevm.RawTx {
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

func (c *pqChain) single(sender common.Address, nonce uint64, sk sign.PrivateKey) abevm.RawTx {
	c.t.Helper()
	raw, err := abevm.SignPQTx(pqTransfers(sender, nonce, 1)[0], sk)
	require.NoError(c.t, err)
	return raw
}

func forEachPQChain(t *testing.T, run func(t *testing.T, c *pqChain)) {
	t.Helper()
	for _, scheme := range pqsig.Schemes {
		for name, workers := range map[string]int{"sequential": 1, "parallel": 4} {
			t.Run(scheme.Name()+"/"+name, func(t *testing.T) { run(t, newPQChain(t, scheme, workers)) })
		}
	}
}

func TestPQBatchEndToEnd(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		sender, sk := c.account(1)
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
		t.Log("batch gas per tx", gas/16)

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
		sender, sk := c.account(1)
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
		victim, _ := c.account(1)
		attacker, attackerSK := c.account(2)

		// Signed by the attacker's key, alone and as a batch.
		_, err := c.signer.ParseSubmission(c.single(victim, 1, attackerSK))
		require.ErrorIs(t, err, abevm.ErrTxRejected)
		c.block(c.parse(c.single(victim, 1, attackerSK)))
		c.block(c.parse(c.batch(victim, 1, 3, attackerSK)...))
		require.Equal(t, uint64(1), c.nonce(victim))

		// A forged copy of a valid batch's first transaction does not stop the batch.
		good := c.batch(attacker, 1, 3, attackerSK)
		_, otherSK := c.key(3)
		forged := c.batch(attacker, 1, 3, otherSK)
		c.block(c.parse(forged[0], good[0], good[1], good[2]))
		require.Equal(t, uint64(4), c.nonce(attacker))
	})
}

func TestPQChainRefusesECDSA(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		key := newEVMOnlyTestKey()
		sender, to := crypto.PubkeyToAddress(key.PublicKey), common.Address{0xcc}
		transfer := c.parse(c.classical(key, 0, &to, nil))
		_, err := c.app.CheckTx(transfer[0])
		require.Error(t, err)
		require.Zero(t, c.block(transfer))
		require.Zero(t, c.nonce(sender))

		auth, err := ethtypes.SignSetCode(key, ethtypes.SetCodeAuthorization{ChainID: *uint256.NewInt(evmOnlyTestChainID), Address: common.Address{0xde}, Nonce: 1})
		require.NoError(t, err)
		fee := uint256.NewInt(evmOnlyMinGasPrice)
		tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), &ethtypes.SetCodeTx{
			ChainID: uint256.NewInt(evmOnlyTestChainID), GasTipCap: fee, GasFeeCap: fee, Gas: 200_000, To: to, AuthList: []ethtypes.SetCodeAuthorization{auth}})
		require.NoError(t, err)
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		require.Zero(t, c.block(c.parse(raw)))
		code, err := c.app.EvmCodeAt(sender, c.height)
		require.NoError(t, err)
		require.Empty(t, code)
	})
}

func TestPQAccountCreation(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		sender, sk := c.account(1)
		created, createdSK := c.account(9)
		pub, _ := c.key(9)
		nonce := uint64(1)
		// call sends the registry data and value, and returns what the transaction cost.
		call := func(data []byte, value int64) uint64 {
			tx := pqTransfers(sender, nonce, 1)[0]
			tx.To, tx.Data, tx.Value, tx.Gas = &abevm.PQRegistry, data, big.NewInt(value), 1_100_000
			raw, err := abevm.SignPQTx(tx, sk)
			require.NoError(t, err)
			gas := c.block(c.parse(raw))
			nonce++
			require.Equal(t, nonce, c.nonce(sender))
			return gas
		}
		keyOf := func(account common.Address) common.Hash {
			view, release := c.app.OpenPQState()
			defer release()
			return view.GetState(abevm.PQRegistry, abevm.PQKeySlot(account))
		}
		balance := func(account common.Address) *big.Int {
			b, err := c.app.EvmBalanceAt(account, c.height)
			require.NoError(t, err)
			return b.ToBig()
		}

		before := balance(created)
		value := int64(1_000_000 * evmOnlyMinGasPrice)
		require.Less(t, call(append([]byte{c.scheme.ID}, pub...), value), uint64(1_100_000))
		require.NotZero(t, keyOf(created))
		require.Equal(t, big.NewInt(value), new(big.Int).Sub(balance(created), before))
		c.block(c.parse(c.single(created, 0, createdSK)))
		require.Equal(t, uint64(1), c.nonce(created))

		key, held := keyOf(created), balance(abevm.PQRegistry)
		call(append([]byte{c.scheme.ID}, pub...), 5)
		require.Equal(t, key, keyOf(created), "an account that exists keeps its key")
		other, _ := c.key(10)
		call(append([]byte{2}, other...), 5)
		call(append([]byte{c.scheme.ID}, other[1:]...)[:len(other)-1], 5)
		call(nil, 5)
		otherAddress, _ := c.account(10)
		require.Zero(t, keyOf(otherAddress))
		require.Equal(t, held, balance(abevm.PQRegistry), "refused calls return their value")
	})
}

// What a block executes depends on its parent's state, not on the state a node had when it parsed the block.
func TestPQAuthorizationIgnoresWhenTheBlockWasParsed(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		creator, creatorSK := c.account(1)
		oldPub, oldSK := c.key(7)
		newPub, newSK := c.key(8)
		sender, _ := c.account(7)

		// Parsed before the account exists.
		early := c.parse(c.batch(sender, 0, 4, oldSK)...)
		create := pqTransfers(creator, 1, 1)[0]
		create.To, create.Data, create.Value, create.Gas = &abevm.PQRegistry, append([]byte{c.scheme.ID}, oldPub...), big.NewInt(1e18), 1_100_000
		created, err := abevm.SignPQTx(create, creatorSK)
		require.NoError(t, err)
		c.block(c.parse(created))
		c.block(early)
		require.Equal(t, uint64(4), c.nonce(sender))

		// Parsed, and valid, before its key was replaced.
		stale := c.parse(c.single(sender, 5, oldSK))
		fresh := c.parse(c.single(sender, 5, newSK))
		rotate := pqTransfers(sender, 4, 1)[0]
		rotate.To, rotate.Data, rotate.Value, rotate.Gas = &abevm.PQRegistry, newPub, new(big.Int), 1_100_000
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

func TestPQAccountChangesScheme(t *testing.T) {
	forEachPQChain(t, func(t *testing.T, c *pqChain) {
		other := pqsig.MLDSA65
		if c.scheme == other {
			other = pqsig.MLDSA44
		}
		sender, oldSK := c.account(1)
		newPub, newSK := pqKey(t, other, 1)
		registry := func(nonce uint64, data []byte, sk sign.PrivateKey) {
			tx := pqTransfers(sender, nonce, 1)[0]
			tx.To, tx.Data, tx.Value, tx.Gas = &abevm.PQRegistry, data, new(big.Int), 1_100_000
			raw, err := abevm.SignPQTx(tx, sk)
			require.NoError(t, err)
			c.block(c.parse(raw))
			require.Equal(t, nonce+1, c.nonce(sender))
		}

		// A key under the other scheme's ID creates no account.
		mislabelled, _ := c.key(11)
		registry(1, append([]byte{other.ID}, mislabelled...), oldSK)
		address, _ := c.account(11)
		view, release := c.app.OpenPQState()
		require.Zero(t, view.GetState(abevm.PQRegistry, abevm.PQKeySlot(address)))
		release()

		c.block(c.parse(c.single(sender, 2, newSK)))
		require.Equal(t, uint64(2), c.nonce(sender), "a key of the other scheme before it is bound")
		registry(2, newPub, oldSK)
		c.block(c.parse(c.batch(sender, 3, 4, oldSK)...))
		require.Equal(t, uint64(3), c.nonce(sender), "the replaced key no longer signs")
		c.block(c.parse(c.batch(sender, 3, 4, newSK)...))
		require.Equal(t, uint64(7), c.nonce(sender))
	})
}
