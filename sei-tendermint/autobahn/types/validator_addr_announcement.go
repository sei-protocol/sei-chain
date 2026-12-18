package types

import (
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
)

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version uint64
	ValidatorAddr
	ChainID abevm.ChainID
}

// Verify checks that the announcement names the chain of the committee c.
func (m ValidatorAddrAnnouncement) Verify(c *Committee) error {
	if err := VerifyChainID(m.ChainID, c.ChainID()); err != nil {
		return fmt.Errorf("chain_id: %w", err)
	}
	return nil
}

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			ChainId: new(uint64(m.ChainID)),
			Version: new(m.Version),
			Addr:    ValidatorAddrConv.Encode(m.ValidatorAddr),
		}
	},
	Decode: func(m *pb.ValidatorAddrAnnouncement) (ValidatorAddrAnnouncement, error) {
		if m.ChainId == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("chain_id: missing")
		}
		if m.Version == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("version: missing")
		}
		addr, err := ValidatorAddrConv.DecodeReq(m.Addr)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("addr: %w", err)
		}
		return ValidatorAddrAnnouncement{
			ChainID:       abevm.ChainID(*m.ChainId),
			Version:       *m.Version,
			ValidatorAddr: addr,
		}, nil
	},
}

// SignedValidatorAddrAnnouncementConv is a protobuf converter for Signed[ValidatorAddrAnnouncement].
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*Signed[ValidatorAddrAnnouncement], *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *Signed[ValidatorAddrAnnouncement]) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg: ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedValidatorAddrAnnouncement) (*Signed[ValidatorAddrAnnouncement], error) {
		msg, err := ValidatorAddrAnnouncementConv.DecodeReq(m.Msg)
		if err != nil {
			return nil, fmt.Errorf("msg: %w", err)
		}
		sig, err := SignatureConv.DecodeReq(m.Sig)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		return newSigned(msg, sig), nil
	},
}
