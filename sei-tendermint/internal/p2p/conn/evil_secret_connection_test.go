package conn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

func TestLowOrderPoint(t *testing.T) {
	_, err := newSecretConnection(nil, genEphKey(), ephPublic{}, kemHalf{}, kemHalf{})
	require.True(t, errors.Is(err, errDH))
}

// A peer that offers no ML-KEM key gets no session: there is no fallback to X25519 alone.
func TestPeerWithoutKEMKeyIsRefused(t *testing.T) {
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		c1, c2 := tcp.TestPipe()
		for _, c := range utils.Slice(c1, c2) {
			s.SpawnBg(func() error {
				_ = c.Run(ctx)
				return nil
			})
		}
		s.SpawnBg(func() error {
			public := genEphKey().public
			_, err := exchangePlain(ctx, c2, &pb.Preface{StsPublicKey: public[:]})
			return utils.IgnoreCancel(err)
		})
		_, err := MakeSecretConnection(ctx, c1)
		if err == nil || !strings.Contains(err.Error(), "ML-KEM") {
			return fmt.Errorf("MakeSecretConnection() = %v, want an ML-KEM error", err)
		}
		return nil
	})
	require.NoError(t, err)
}

// Both sides derive the same session, and a changed ML-KEM secret gives another one.
func TestSessionDependsOnBothExchanges(t *testing.T) {
	a, b := genEphKey(), genEphKey()
	toA := kemHalf{key: []byte("a key"), ciphertext: []byte("to a"), secret: []byte("secret a")}
	toB := kemHalf{key: []byte("b key"), ciphertext: []byte("to b"), secret: []byte("secret b")}
	challenge := func(loc ephSecret, rem ephPublic, toLoc, toRem kemHalf) Challenge {
		sc, err := newSecretConnection(nil, loc, rem, toLoc, toRem)
		require.NoError(t, err)
		return sc.Challenge()
	}
	want := challenge(a, b.public, toA, toB)
	require.Equal(t, want, challenge(b, a.public, toB, toA))
	other := toB
	other.secret = []byte("another")
	require.NotEqual(t, want, challenge(a, b.public, toA, other))
	require.NotEqual(t, want, challenge(a, genEphKey().public, toA, toB))
}

func runEvilConn(ctx context.Context, conn Conn) error {
	return utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error {
			var buf [1024]byte
			for {
				if err := conn.Read(ctx, buf[:]); err != nil {
					return err
				}
			}
		})
		ephKey := []byte("drop users;")
		ephKeyMsg := &pb.Preface{StsPublicKey: ephKey}
		if err := WriteSizedMsg(ctx, conn, protoutils.Marshal(ephKeyMsg)); err != nil {
			return fmt.Errorf("WriteSizedMsg(): %w", err)
		}
		return conn.Flush(ctx)
	}))
}

// TestMakeSecretConnection creates an evil connection and tests that
// MakeSecretConnection errors at different stages.
func TestBadEphemeralKey(t *testing.T) {
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		c1, c2 := tcp.TestPipe()
		s.SpawnBg(func() error {
			_ = c1.Run(ctx)
			return nil
		})
		s.SpawnBg(func() error {
			_ = c2.Run(ctx)
			return nil
		})

		s.SpawnBg(func() error { return runEvilConn(ctx, c2) })
		_, err := MakeSecretConnection(ctx, c1)
		if utils.IgnoreCancel(err) == nil {
			return fmt.Errorf("got %v want, key exchange failure", err)
		}
		return nil
	})
	require.NoError(t, err)
}
