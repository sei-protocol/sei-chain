package epoch

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Decode returns the epoch registry a row holds, using defaultConfig when the stored row
// predates the config field.
func Decode(row []byte, defaultConfig utils.Option[types.EpochConfig]) (*types.EpochRegistry, error) {
	raw, err := protoutils.Unmarshal[*pb.EpochRegistry](row)
	if err != nil {
		return nil, fmt.Errorf("unmarshal epoch registry: %w", err)
	}
	if cfg, ok := defaultConfig.Get(); raw.Config == nil && ok {
		raw.Config = types.EpochConfigConv.Encode(cfg)
	}
	registry, err := types.EpochRegistryConv.DecodeReq(raw)
	if err != nil {
		return nil, fmt.Errorf("epoch registry: %w", err)
	}
	return registry, nil
}

// Encode returns the canonical row of registry.
func Encode(registry *types.EpochRegistry) []byte {
	return hashable.MarshalCanonical(types.EpochRegistryConv.Encode(registry))
}
