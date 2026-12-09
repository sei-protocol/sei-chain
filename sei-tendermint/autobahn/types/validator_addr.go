package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddr is the address a validator dials: the node key it dials with and the host and port it listens on.
type ValidatorAddr struct {
	NodeKey  NodePublicKey
	HostPort tcp.HostPort
}

// ValidatorAddrConv is a protobuf converter for ValidatorAddr.
var ValidatorAddrConv = protoutils.Conv[ValidatorAddr, *pb.ValidatorAddr]{
	Encode: func(m ValidatorAddr) *pb.ValidatorAddr {
		return &pb.ValidatorAddr{
			NodeKey:  NodePublicKeyConv.Encode(m.NodeKey),
			HostPort: tcp.HostPortConv.Encode(m.HostPort),
		}
	},
	Decode: func(m *pb.ValidatorAddr) (ValidatorAddr, error) {
		key, err := NodePublicKeyConv.DecodeReq(m.NodeKey)
		if err != nil {
			return ValidatorAddr{}, fmt.Errorf("node_key: %w", err)
		}
		hostPort, err := tcp.HostPortConv.DecodeReq(m.HostPort)
		if err != nil {
			return ValidatorAddr{}, fmt.Errorf("host_port: %w", err)
		}
		return ValidatorAddr{NodeKey: key, HostPort: hostPort}, nil
	},
}
