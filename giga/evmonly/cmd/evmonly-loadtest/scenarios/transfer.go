package scenarios

import (
	"context"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	loadoffline "github.com/sei-protocol/sei-load/generator/offline"
)

type TransferWorkload struct {
	cfg                  Config
	state                State
	scenario             loadoffline.Scenario
	conflictParticipants int
	accountCursor        atomic.Uint64
	poolSeeded           atomic.Bool
	pool                 []common.Address
}

func NewTransferWorkload(cfg Config, state State) (*TransferWorkload, error) {
	scenario, err := loadoffline.NewScenario(loadoffline.Transfer, offlineConfig(cfg))
	if err != nil {
		return nil, err
	}
	if err := scenario.SetupGenesis(state); err != nil {
		return nil, err
	}
	return &TransferWorkload{
		cfg:                  cfg,
		state:                state,
		scenario:             scenario,
		conflictParticipants: recipientConflictParticipants(cfg.TxsPerBlock, cfg.RecipientConflictRate),
	}, nil
}

func (w *TransferWorkload) BuildBlock(ctx context.Context, number abevm.EvmHeight) (evmonly.BlockRequest, error) {
	txs := make([]abevm.RawTx, w.cfg.TxsPerBlock)
	base := senderRangeBase(w.cfg, number, &w.accountCursor)
	for i := 0; i < w.cfg.TxsPerBlock; i++ {
		select {
		case <-ctx.Done():
			return evmonly.BlockRequest{}, ctx.Err()
		default:
		}
		accountIndex := base + uint64(i) //nolint:gosec // i is bounded by txsPerBlock.
		slot := w.cfg.senderFor(accountIndex)
		senderIndex, nonce := slot.account, slot.nonce
		if w.cfg.SameSender {
			senderIndex = uint64(number)
			nonce = uint64(i) //nolint:gosec // i is bounded by txsPerBlock.
		}
		recipient := w.Recipient(number, i, accountIndex)
		raw, sender, err := w.buildTransferTx(senderIndex, nonce, recipient)
		if err != nil {
			return evmonly.BlockRequest{}, err
		}
		if !w.poolSeeded.Load() {
			w.scenario.SeedSender(w.state, sender)
		}
		txs[i] = raw
	}
	return evmonly.BlockRequest{
		Context: BlockContext(w.cfg, number),
		Txs:     txs,
	}, nil
}

func (w *TransferWorkload) buildTransferTx(accountIndex, nonce uint64, recipient common.Address) ([]byte, common.Address, error) {
	key, err := DeterministicPrivateKey(accountIndex)
	if err != nil {
		return nil, common.Address{}, err
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	signed, err := w.scenario.BuildTransaction(key, nonce, recipient)
	if err != nil {
		return nil, common.Address{}, err
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		return nil, common.Address{}, err
	}
	return raw, sender, nil
}

func (w *TransferWorkload) Recipient(blockNumber abevm.EvmHeight, txIndex int, accountIndex uint64) common.Address {
	return workloadRecipient(w.cfg, w.pool, w.conflictParticipants, "sei-evmonly-loadtest-recipient", "sei-evmonly-loadtest-conflict-recipient", blockNumber, txIndex, accountIndex)
}

func offlineConfig(cfg Config) loadoffline.Config {
	return loadoffline.Config{
		ChainID:       cfg.ChainID.ToBig(),
		GasPrice:      cfg.GasPrice,
		SenderBalance: cfg.SenderBalance,
		TransferValue: cfg.TransferValue,
		GasLimit:      cfg.TxGasLimit,
		ERC20Contract: cfg.ERC20Contract,
	}
}

// SeedAccountPool satisfies PoolSeeder.
func (w *TransferWorkload) SeedAccountPool(ctx context.Context) error {
	pool, err := seedAccountPool(ctx, w.cfg, func(addr common.Address) { w.scenario.SeedSender(w.state, addr) })
	if err != nil {
		return err
	}
	w.pool = pool
	// Blocks are built after genesis is committed, and the state refuses writes by then. Every sender
	// they draw is already in it, so the per-transaction seed has nothing left to add.
	w.poolSeeded.Store(true)
	return nil
}
