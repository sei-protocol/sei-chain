package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethcore "github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func signedGovTx(t *testing.T, signer ethtypes.Signer, from testAccount, nonce uint64, value *big.Int, method string, args ...any) []byte {
	t.Helper()
	input, err := gov.ABI.Pack(method, args...)
	require.NoError(t, err)
	to := gov.Address
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(stakingTestGasPrice),
		Gas:      10_000_000,
		To:       &to,
		Value:    value,
		Data:     input,
	}), signer, from.key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func TestGovUpgradesAutobahnEpochLength(t *testing.T) {
	govParams := gov.DefaultParams()
	govParams.VotingPeriod = uint64(2 * time.Second)
	govParams.ExpeditedVotingPeriod = uint64(1 * time.Second)
	govParams.MinDeposit = sei(1)
	govParams.MinExpeditedDeposit = sei(2)
	net := newStakingNetworkWithGovParams(t, govParams)
	a := net.validators[0]

	const newEpochLength uint64 = 10
	type paramChange struct {
		Subspace string
		Key      string
		Value    []byte
	}
	changes := []paramChange{{
		Subspace: chainparams.SubspaceAutobahn,
		Key:      chainparams.KeyAutobahnEpochLength,
		Value:    common.BigToHash(new(big.Int).SetUint64(newEpochLength)).Bytes(),
	}}
	submitTx := signedGovTx(t, net.ethSigner, net.delegator, 0, sei(1), gov.SubmitParamChangeProposalMethod, "shorten epoch", "set epoch_length to 10", false, changes)

	voteTxs := make([][]byte, 3)
	for i := range 3 {
		// 3 of 4 validators = 75% of bonded stake, above the 50% threshold.
		voteTxs[i] = signedGovTx(t, net.ethSigner, net.validators[i].operator, 0, big.NewInt(0), gov.VoteMethod, uint64(1), gov.OptionYes)
	}

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		running := make([]runningValidator, len(net.validators))
		for i, v := range net.validators {
			running[i] = v.start(ctx, s)
		}

		// Wait until epoch 2 is derived so genesis staking is active.
		if _, err := a.epoch(ctx, 2); err != nil {
			return err
		}

		// Submit the param change proposal, wait until proposal 1 exists on chain, then vote Yes with 3/4 validators (75% of bonded stake).
		if _, err := a.router.InsertTx(ctx, submitTx); err != nil {
			return err
		}
		propInput, err := gov.ABI.Pack(gov.ProposalMethod, uint64(1))
		if err != nil {
			return err
		}
		govAddr := gov.Address
		if _, err := a.app.EvmBlockNumber().Wait(ctx, func(abevm.EvmHeight) bool {
			res, callErr := a.app.EvmCall(ctx, &ethcore.Message{
				To:        &govAddr,
				GasLimit:  1_000_000,
				GasPrice:  new(uint256.Int),
				GasFeeCap: new(uint256.Int),
				GasTipCap: new(uint256.Int),
				Value:     new(uint256.Int),
				Data:      propInput,
			}, abevm.CallOverrides{})
			return callErr == nil && res.Err == nil
		}); err != nil {
			return err
		}
		submittedAt, err := a.committedRoad()
		if err != nil {
			return err
		}
		for _, tx := range voteTxs {
			if _, err := a.router.InsertTx(ctx, tx); err != nil {
				return err
			}
		}

		// Wait for an epoch derived with the upgraded epoch_length (10) on validator A.
		var upgradedEpoch *atypes.Epoch
		for road := submittedAt + 6; road < submittedAt+400; road++ {
			if err := a.waitForBlock(ctx, road); err != nil {
				return err
			}
			reg, err := a.app.EpochRegistry()
			if err != nil {
				return err
			}
			for _, ep := range reg.Epochs() {
				if ep.RoadRange().Len() == newEpochLength {
					upgradedEpoch = ep
					break
				}
			}
			if upgradedEpoch != nil {
				break
			}
		}
		if upgradedEpoch == nil {
			return errors.New("no epoch derived with upgraded epoch_length")
		}

		// Verify all 4 validators agree on the upgraded epoch and the one after it,
		// and commit through the upgraded epoch's full road range.
		nextIdx := upgradedEpoch.EpochIndex() + 1
		if _, err := a.commitQC(ctx, upgradedEpoch.RoadRange().Next); err != nil {
			return err
		}
		for i, v := range net.validators {
			if err := v.waitForBlock(ctx, upgradedEpoch.RoadRange().Next); err != nil {
				return fmt.Errorf("validator %d wait: %w", i, err)
			}
			reg, err := v.app.EpochRegistry()
			if err != nil {
				return fmt.Errorf("validator %d registry: %w", i, err)
			}
			ep, err := reg.Epoch(upgradedEpoch.EpochIndex())
			if err != nil {
				return fmt.Errorf("validator %d epoch %d: %w", i, upgradedEpoch.EpochIndex(), err)
			}
			if ep.RoadRange() != upgradedEpoch.RoadRange() || ep.Params().EpochLength() != atypes.RoadHeight(newEpochLength) {
				return fmt.Errorf("validator %d epoch %d mismatch: range=%v len=%d", i, upgradedEpoch.EpochIndex(), ep.RoadRange(), ep.Params().EpochLength())
			}
			nextEp, err := reg.Epoch(nextIdx)
			if err != nil {
				return fmt.Errorf("validator %d epoch %d: %w", i, nextIdx, err)
			}
			if nextEp.RoadRange().First != ep.RoadRange().Next || nextEp.RoadRange().Len() != newEpochLength {
				return fmt.Errorf("validator %d epoch %d range=%v, want [%d, +%d)", i, nextIdx, nextEp.RoadRange(), ep.RoadRange().Next, newEpochLength)
			}
		}

		for _, v := range running {
			if err := v.stop(ctx); err != nil {
				return err
			}
		}
		return nil
	}))
}
