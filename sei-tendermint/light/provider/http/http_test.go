package http_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/light/provider"
	lighthttp "github.com/sei-protocol/sei-chain/sei-tendermint/light/provider/http"
	rpcclient "github.com/sei-protocol/sei-chain/sei-tendermint/rpc/client"
	rpchttp "github.com/sei-protocol/sei-chain/sei-tendermint/rpc/client/http"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	rpctest "github.com/sei-protocol/sei-chain/sei-tendermint/rpc/test"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestNewProvider(t *testing.T) {
	c, err := lighthttp.New("chain-test", "192.168.0.1:26657")
	require.NoError(t, err)
	require.Equal(t, c.ID(), "http{http://192.168.0.1:26657}")

	c, err = lighthttp.New("chain-test", "http://153.200.0.1:26657")
	require.NoError(t, err)
	require.Equal(t, c.ID(), "http{http://153.200.0.1:26657}")

	c, err = lighthttp.New("chain-test", "153.200.0.1")
	require.NoError(t, err)
	require.Equal(t, c.ID(), "http{http://153.200.0.1}")
}

func TestProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg, err := rpctest.CreateConfig(t, t.Name())
	require.NoError(t, err)

	// Pruning keeps every block inside the evidence window, so the retain height below
	// only takes effect once that window is narrower than the chain this test produces.
	genDoc, err := types.GenesisDocFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	genDoc.ConsensusParams.Evidence.MaxAgeNumBlocks = 1
	genDoc.ConsensusParams.Evidence.MaxAgeDuration = time.Nanosecond
	require.NoError(t, genDoc.SaveAs(cfg.GenesisFile()))

	// start a tendermint node in the background to test against
	app := kvstore.NewApplication()
	app.SetValidators(genDoc.ValidatorUpdates())
	app.RetainBlocks = 9

	_, closer, err := rpctest.StartTendermint(ctx, cfg, app)
	require.NoError(t, err)

	rpcAddr := cfg.RPC.ListenAddress
	genDoc, err = types.GenesisDocFromFile(cfg.GenesisFile())
	require.NoError(t, err)

	chainID := genDoc.ChainID
	t.Log("chainID:", chainID)

	c, err := rpchttp.New(rpcAddr)
	require.NoError(t, err)

	p := lighthttp.NewWithClient(chainID, c)
	require.NoError(t, err)
	require.NotNil(t, p)

	// let it produce some blocks
	err = rpcclient.WaitForHeight(ctx, c, 10, nil)
	require.NoError(t, err)

	// let's get the highest block
	lb, err := p.LightBlock(ctx, 0)
	require.NoError(t, err)
	assert.True(t, lb.Height < 9001, "height=%d", lb.Height)

	// let's check this is valid somehow
	assert.Nil(t, lb.ValidateBasic(chainID))

	// historical queries now work :)
	lower := lb.Height - 3
	lb, err = p.LightBlock(ctx, lower)
	require.NoError(t, err)
	assert.Equal(t, lower, lb.Height)

	// fetching future heights should return an appropriate error
	lb, err = p.LightBlock(ctx, 9001)
	require.Error(t, err)
	require.Nil(t, lb)
	assert.ErrorIs(t, err, provider.ErrHeightTooHigh)

	// if the provider is unable to provide five more blocks then we should return
	// an unreliable peer error
	for range 5 {
		_, err = p.LightBlock(ctx, 9001)
	}
	assert.IsType(t, provider.ErrUnreliableProvider{}, err)

	// shut down tendermint node
	require.NoError(t, closer(ctx))
	cancel()

	time.Sleep(10 * time.Second)
	lb, err = p.LightBlock(ctx, lower+2)
	// Either the connection should be refused, or the context canceled.
	require.Error(t, err)
	require.Nil(t, lb)
	if !errors.Is(err, provider.ErrConnectionClosed) && !errors.Is(err, context.Canceled) {
		assert.Fail(t, "Incorrect error", "wanted connection closed or context canceled, got %v", err)
	}
}

// validatorPagesClient is an RPC client that returns header for each Commit call and
// pages[i-1] for a Validators call on page i.
type validatorPagesClient struct {
	rpcclient.RemoteClient
	header *types.Header
	pages  [][]*types.Validator
}

func (c *validatorPagesClient) Commit(context.Context, *int64) (*coretypes.ResultCommit, error) {
	return &coretypes.ResultCommit{SignedHeader: types.SignedHeader{Header: c.header}}, nil
}

func (c *validatorPagesClient) Validators(_ context.Context, _ *int64, page, _ *int) (*coretypes.ResultValidators, error) {
	total := 0
	for _, p := range c.pages {
		total += len(p)
	}
	vals := c.pages[*page-1]
	return &coretypes.ResultValidators{Validators: vals, Count: len(vals), Total: total}, nil
}

func TestLightBlockRejectsDuplicateValidatorAcrossPages(t *testing.T) {
	// The copy sits on a later page, after another validator, and has another proposer priority,
	// so a check that compares only adjacent entries or only equal priorities does not catch it.
	val, _ := types.RandValidator(false, 10)
	other, _ := types.RandValidator(false, 10)
	dup := val.Copy()
	dup.ProposerPriority++
	client := &validatorPagesClient{
		header: factory.MakeHeader(&types.Header{Height: 1}),
		pages:  [][]*types.Validator{{val, other}, {dup}},
	}
	p := lighthttp.NewWithClient(factory.DefaultTestChainID, client)

	lb, err := p.LightBlock(t.Context(), 1)
	_, isBadLightBlock := errors.AsType[provider.ErrBadLightBlock](err)
	require.True(t, isBadLightBlock)
	require.ErrorIs(t, err, types.ErrDuplicateValidatorAddress)
	require.Nil(t, lb)
}
