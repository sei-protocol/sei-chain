package types

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// logFracBits is the number of fraction bits in the result of negLog2.
const logFracBits = 56

// leaderDraw is the draw of one validator for one height and round.
type leaderDraw struct {
	val      *types.Validator
	logUnits uint64 // negLog2 of the hash of val
}

// leaderByValidatorDraws returns the public key of the validator whose draw beats the draws of
// all other validators for the given height and round. It panics if the total voting power is 0.
func leaderByValidatorDraws(height int64, round int32, vals *types.ValidatorSet) crypto.PubKey {
	if vals.TotalVotingPower() == 0 {
		panic("no validator can lead: the total voting power is 0")
	}
	leader := newLeaderDraw(height, round, vals.Validators[0])
	for _, val := range vals.Validators[1:] {
		if d := newLeaderDraw(height, round, val); d.beats(leader) {
			leader = d
		}
	}
	return leader.val.PubKey
}

// newLeaderDraw returns the draw of val for the given height and round.
func newLeaderDraw(height int64, round int32, val *types.Validator) leaderDraw {
	// The voting power is not an input of the hash. beats applies it as the weight.
	input := append(leaderElectionInput(height, round), val.PubKey.Bytes()...)
	return leaderDraw{val: val, logUnits: negLog2(sha256.Sum256(input))}
}

// beats reports whether d leads when only d and o take part. The draw with the higher voting
// power per log unit leads. If both are equal, the order of the public keys decides.
func (d leaderDraw) beats(o leaderDraw) bool {
	// -log2 of a uniform hash is exponentially distributed, so each validator has the highest
	// quotient with a probability proportional to its voting power.
	// Cross multiplication compares the two quotients exactly.
	dHi, dLo := bits.Mul64(uint64(d.val.VotingPower), o.logUnits) //nolint:gosec // voting powers are not negative
	oHi, oLo := bits.Mul64(uint64(o.val.VotingPower), d.logUnits) //nolint:gosec // voting powers are not negative
	if dHi != oHi {
		return dHi > oHi
	}
	if dLo != oLo {
		return dLo > oLo
	}
	// The direction is arbitrary. Every node only has to break the tie in the same way.
	return d.val.PubKey.Compare(o.val.PubKey) < 0
}

// negLog2 returns -log2(h / 2^256) in units of 2^-logFracBits, for h read as a big endian
// integer. The result is never below the exact value and less than 2 units above it. It returns
// the maximum uint64 for 0 and 1, whose exact results do not fit.
func negLog2(h [sha256.Size]byte) uint64 {
	if isZeroOrOne(h) {
		return math.MaxUint64
	}
	var words [sha256.Size / 8]uint64
	for i := range words {
		words[i] = binary.BigEndian.Uint64(h[8*i:])
	}
	last := len(words) - 1
	first := 0              // index of the word that holds the highest set bit
	for words[first] == 0 { // ends, because h is not 0
		first++
	}
	zeros := bits.LeadingZeros64(words[first])
	// m holds the 64 bits of h from the highest set bit on, and stands for m / 2^63, in [1, 2).
	m := words[first] << zeros
	if first < last {
		m |= words[first+1] >> (64 - zeros)
	}
	// Each squaring of m doubles its logarithm, so the integer part of the square's logarithm
	// is the next fraction bit.
	var frac uint64
	for range logFracBits {
		hi, lo := bits.Mul64(m, m)
		bit := hi >> 63
		frac = frac<<1 | bit
		// Shift the product right by 63+bit. A branch on the random bit is slower.
		m = hi<<(1-bit) | lo>>(63+bit)
	}
	leading := uint64(64*first + zeros) //nolint:gosec // at most 254
	return (leading+1)<<logFracBits - frac
}

// isZeroOrOne reports whether h, read as a big endian integer, is 0 or 1.
func isZeroOrOne(h [sha256.Size]byte) bool {
	return h == [sha256.Size]byte{} || h == [sha256.Size]byte{sha256.Size - 1: 1}
}
