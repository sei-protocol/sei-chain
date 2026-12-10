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

type ERC20TransferWorkload struct {
	cfg                  Config
	state                State
	scenario             loadoffline.Scenario
	conflictParticipants int
	accountCursor        atomic.Uint64
	poolSeeded           atomic.Bool
	pool                 []common.Address
}

func NewERC20TransferWorkload(cfg Config, state State) (*ERC20TransferWorkload, error) {
	scenario, err := loadoffline.NewScenario(loadoffline.ERC20Transfer, offlineConfig(cfg))
	if err != nil {
		return nil, err
	}
	if err := scenario.SetupGenesis(state); err != nil {
		return nil, err
	}
	return &ERC20TransferWorkload{
		cfg:                  cfg,
		state:                state,
		scenario:             scenario,
		conflictParticipants: recipientConflictParticipants(cfg.TxsPerBlock, cfg.RecipientConflictRate),
	}, nil
}

func (w *ERC20TransferWorkload) BuildBlock(ctx context.Context, number abevm.EvmHeight) (evmonly.BlockRequest, error) {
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
		recipient := w.Recipient(number, i, accountIndex)
		raw, sender, err := w.buildTransferTx(slot, recipient)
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

func (w *ERC20TransferWorkload) buildTransferTx(slot senderSlot, recipient common.Address) ([]byte, common.Address, error) {
	key, err := DeterministicPrivateKey(slot.account)
	if err != nil {
		return nil, common.Address{}, err
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	signed, err := w.scenario.BuildTransaction(key, slot.nonce, recipient)
	if err != nil {
		return nil, common.Address{}, err
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		return nil, common.Address{}, err
	}
	return raw, sender, nil
}

func (w *ERC20TransferWorkload) Recipient(blockNumber abevm.EvmHeight, txIndex int, accountIndex uint64) common.Address {
	return workloadRecipient(w.cfg, w.pool, w.conflictParticipants, "sei-evmonly-loadtest-erc20-recipient", "sei-evmonly-loadtest-erc20-conflict-recipient", blockNumber, txIndex, accountIndex)
}

func ERC20BalanceSlot(owner common.Address) common.Hash {
	return loadoffline.ERC20BalanceSlot(owner)
}

// SeedAccountPool satisfies PoolSeeder.
func (w *ERC20TransferWorkload) SeedAccountPool(ctx context.Context) error {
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
