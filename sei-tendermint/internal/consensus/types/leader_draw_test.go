package types

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// sequentialKey returns the public key whose 32 bytes count up from first.
func sequentialKey(first byte) crypto.PubKey {
	var key [32]byte
	for i := range key {
		key[i] = first + byte(i)
	}
	return utils.OrPanic1(ed25519.PublicKeyFromBytes(key[:]))
}

// genDrawValidators returns n validators with random keys and voting powers from 1 to maxPower.
func genDrawValidators(rng utils.Rng, n int, maxPower int64) []*tmtypes.Validator {
	vals := make([]*tmtypes.Validator, n)
	for i := range vals {
		key := ed25519.TestSecretKey(utils.GenBytes(rng, 32)).Public()
		vals[i] = tmtypes.NewValidator(key, rng.Int63n(maxPower)+1)
	}
	return vals
}

func validatorDrawsLeader(vals *tmtypes.ValidatorSet, height int64, round int32) crypto.PubKey {
	return (&RoundState{
		HRS:        HRS{Height: height, Round: round},
		Validators: vals,
		LeaderRule: tmtypes.LeaderRuleValidatorDraws,
	}).Leader()
}

// TestValidatorDrawsLeaderChangeDetector pins leaders that a separate implementation computed.
// Breaking this test automatically means that your change is protocol breaking.
func TestValidatorDrawsLeaderChangeDetector(t *testing.T) {
	keys := []crypto.PubKey{sequentialKey(1), sequentialKey(33), sequentialKey(65), sequentialKey(97)}
	powers := []int64{10, 60, 30, 25}
	vals := make([]*tmtypes.Validator, len(keys))
	for i, key := range keys {
		vals[i] = tmtypes.NewValidator(key, powers[i])
	}

	three := tmtypes.NewValidatorSet(vals[:3])
	require.Equal(t, keys[0], validatorDrawsLeader(three, 258, 3))

	four := tmtypes.NewValidatorSet(vals)
	for _, tc := range []struct {
		height int64
		round  int32
		want   int
	}{
		{1, 0, 3},
		{1, 1, 3},
		{2, 0, 3},
		{2, 3, 2},
		{7, 2, 3},
		{11, 5, 1},
		{42, 0, 2},
		{42, 9, 1},
		{99, 4, 3},
		{123456, 7, 1},
	} {
		require.Equal(t, keys[tc.want], validatorDrawsLeader(four, tc.height, tc.round), "height=%d round=%d", tc.height, tc.round)
	}
}

func TestNewLeaderDrawVectors(t *testing.T) {
	for _, tc := range []struct {
		key  crypto.PubKey
		want uint64
	}{
		{sequentialKey(1), 14789236871078875},
		{sequentialKey(33), 127226440912960101},
		{sequentialKey(65), 71501198234319052},
	} {
		require.Equal(t, tc.want, newLeaderDraw(258, 3, tmtypes.NewValidator(tc.key, 1)).logUnits)
	}
}

// hashFromInt returns x as a 256-bit big endian integer.
func hashFromInt(x *big.Int) (h [sha256.Size]byte) {
	x.FillBytes(h[:])
	return h
}

func TestNegLog2Vectors(t *testing.T) {
	maxHash := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	// This hash tells the exact product apart from one that loses its bit 63.
	cutHash := new(big.Int).SetBytes(utils.OrPanic1(hex.DecodeString("082dded12048930b950d335e904dbfccf7d45ab6125c49e0ef79903fd54809b6")))
	for _, tc := range []struct {
		name string
		h    *big.Int
		want uint64
	}{
		{"0", big.NewInt(0), math.MaxUint64},
		{"1", big.NewInt(1), math.MaxUint64},
		{"2", big.NewInt(2), 255 << logFracBits},
		{"3", big.NewInt(3), 18332535489267247481},
		{"2^192", new(big.Int).Lsh(big.NewInt(1), 192), 64 << logFracBits},
		{"2^255", new(big.Int).Lsh(big.NewInt(1), 255), 1 << logFracBits},
		{"2^256-1", maxHash, 1},
		{"cut", cutHash, 357985267496973442},
	} {
		require.Equal(t, tc.want, negLog2(hashFromInt(tc.h)), tc.name)
	}
}

// referenceNegLog2 returns -log2(h / 2^256) for h > 0 in units of 2^-(logFracBits+64), rounded up.
func referenceNegLog2(h *big.Int) *big.Int {
	const precision = 512
	whole := h.BitLen() - 1
	m := new(big.Int).Lsh(h, uint(precision-whole))
	frac := new(big.Int)
	for range logFracBits + 64 {
		m.Rsh(m.Mul(m, m), precision)
		bit := m.Bit(precision + 1)
		m.Rsh(m, bit)
		frac.Lsh(frac, 1)
		frac.SetBit(frac, 0, bit)
	}
	units := new(big.Int).Lsh(big.NewInt(int64(256-whole)), logFracBits+64)
	return units.Sub(units, frac)
}

// TestNegLog2ErrorBound checks that negLog2 is never below the exact value and at most 2 units above it.
func TestNegLog2ErrorBound(t *testing.T) {
	rng := utils.TestRng()
	// One reference unit covers the rounding of the reference itself.
	low, high := big.NewInt(-1), new(big.Int).Lsh(big.NewInt(2), 64)
	for i := range 10000 {
		h := new(big.Int).SetBytes(utils.GenBytes(rng, sha256.Size))
		h.Rsh(h, uint(i%255))
		h.SetBit(h, 255-i%255, 1)
		got := new(big.Int).SetUint64(negLog2(hashFromInt(h)))
		diff := got.Sub(got.Lsh(got, 64), referenceNegLog2(h))
		require.True(t, diff.Cmp(low) >= 0 && diff.Cmp(high) <= 0, "h=%x diff=%v", h, diff)
	}
}

func TestLeaderDrawBeats(t *testing.T) {
	lowKey, highKey := sequentialKey(1), sequentialKey(33)
	draw := func(key crypto.PubKey, power int64, logUnits uint64) leaderDraw {
		return leaderDraw{val: tmtypes.NewValidator(key, power), logUnits: logUnits}
	}
	for _, tc := range []struct {
		name          string
		winner, loser leaderDraw
	}{
		{"fewer log units", draw(highKey, 5, 7), draw(lowKey, 5, 8)},
		{"more voting power", draw(highKey, 6, 7), draw(lowKey, 5, 7)},
		{"fewer log units at the maximum power", draw(highKey, tmtypes.MaxTotalVotingPower, math.MaxUint64-1), draw(lowKey, tmtypes.MaxTotalVotingPower, math.MaxUint64)},
		{"more voting power at the maximum power", draw(highKey, tmtypes.MaxTotalVotingPower, math.MaxUint64), draw(lowKey, tmtypes.MaxTotalVotingPower-1, math.MaxUint64)},
		{"any voting power against none", draw(highKey, 1, math.MaxUint64), draw(lowKey, 0, 1)},
		{"lower key on equal draws", draw(lowKey, 5, 7), draw(highKey, 5, 7)},
		{"lower key on equal quotients", draw(lowKey, 5, 7), draw(highKey, 10, 14)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, tc.winner.beats(tc.loser))
			require.False(t, tc.loser.beats(tc.winner))
		})
	}
}

// TestValidatorDrawsPowerChangeMovesOnlyItsValidator checks that a change of the voting power of one
// validator moves the lead only to or away from that validator, and that an increase never takes it away.
func TestValidatorDrawsPowerChangeMovesOnlyItsValidator(t *testing.T) {
	const maxPower = 1000
	rng := utils.TestRng()
	vals := genDrawValidators(rng, 10, maxPower)
	moves := 0
	for height := range int64(5000) {
		round := int32(rng.Intn(3))
		before := validatorDrawsLeader(tmtypes.NewValidatorSet(vals), height, round)

		changed := vals[rng.Intn(len(vals))]
		oldPower := changed.VotingPower
		changed.VotingPower = rng.Int63n(maxPower) + 1
		after := validatorDrawsLeader(tmtypes.NewValidatorSet(vals), height, round)

		if before == after {
			continue
		}
		moves++
		if changed.VotingPower > oldPower {
			require.Equal(t, changed.PubKey, after)
		} else {
			require.Equal(t, changed.PubKey, before)
		}
	}
	require.NotZero(t, moves)
}

func TestValidatorDrawsLeaderIgnoresValidatorOrder(t *testing.T) {
	vals := genDrawValidators(utils.TestRng(), 10, 1000)
	reversed := slices.Clone(vals)
	slices.Reverse(reversed)
	for height := range int64(1000) {
		want := validatorDrawsLeader(&tmtypes.ValidatorSet{Validators: vals}, height, 0)
		require.Equal(t, want, validatorDrawsLeader(&tmtypes.ValidatorSet{Validators: reversed}, height, 0))
	}
}

func TestValidatorDrawsLeaderDistribution(t *testing.T) {
	const samples = 100000
	rng := utils.TestRng()
	vals := genDrawValidators(rng, 4, 1)
	for i, val := range vals {
		val.VotingPower = int64(i) + 1
	}
	vs := tmtypes.NewValidatorSet(vals)

	byHeight, byRound := map[crypto.PubKey]int{}, map[crypto.PubKey]int{}
	for i := range samples {
		byHeight[validatorDrawsLeader(vs, int64(i), 0)]++
		byRound[validatorDrawsLeader(vs, 1, int32(i))]++
	}
	require.NoError(t, checkDistribution(vs, byHeight, 0.05))
	require.NoError(t, checkDistribution(vs, byRound, 0.05))
}

func TestValidatorDrawsLeaderPanicsWithoutVotingPower(t *testing.T) {
	require.Panics(t, func() { validatorDrawsLeader(tmtypes.NewValidatorSet(nil), 1, 0) })
	noPower := &tmtypes.ValidatorSet{Validators: []*tmtypes.Validator{tmtypes.NewValidator(sequentialKey(1), 0)}}
	require.Panics(t, func() { validatorDrawsLeader(noPower, 1, 0) })
}

func TestUnknownLeaderRulePicksTheSingleDrawLeader(t *testing.T) {
	vs := tmtypes.NewValidatorSet(genDrawValidators(utils.TestRng(), 10, 1000))
	for height := range int64(100) {
		rs := RoundState{HRS: HRS{Height: height}, Validators: vs, LeaderRule: tmtypes.LeaderRuleValidatorDraws + 1}
		require.Equal(t, getLeader(vs, height, 0), rs.Leader())
	}
}
