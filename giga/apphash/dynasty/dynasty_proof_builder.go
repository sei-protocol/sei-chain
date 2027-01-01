package dynasty

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

// BuildDynastyProof returns the dynasty proof from anchor to the validator set of endEpoch, assembled from the
// stored epoch proofs. From the validator set it last included, it skips every epoch proof whose following one still
// reaches that set's quorum, and includes each chosen proof with only the signatures of that set's members. It
// returns an error unless endEpoch is after anchor's epoch, epochProofs holds the proof of every epoch from anchor's
// up to endEpoch, and each chosen proof proves a validator set and reaches the quorum of the set before it. It does
// not verify the signatures.
func BuildDynastyProof(
	// The EVM chain ID of the chain the proof is about.
	chainID uint64,
	// The validator set the requester trusts.
	anchor *validatorset.ValidatorSet,
	// The epoch whose validator set to prove.
	endEpoch uint64,
	// The stored epoch proofs, keyed by the epoch of the block each one's state proof is from. Each proves the
	// validator set row, written with the next epoch's validator set, and carries every signature collected for
	// it.
	epochProofs map[uint64]*bud.SignedStateProof,
) (*DynastyProof, error) {
	if endEpoch <= anchor.Epoch() {
		return nil, fmt.Errorf("building dynasty proof: end epoch %d is not after the anchor's epoch %d",
			endEpoch, anchor.Epoch())
	}
	current := anchor
	var entries []*bud.SignedStateProof
	for epoch := anchor.Epoch(); epoch < endEpoch; {
		last, err := lastReachableEpoch(current, epoch, endEpoch, epochProofs)
		if err != nil {
			return nil, fmt.Errorf("building dynasty proof: %w", err)
		}
		entry, err := signedByMembers(epochProofs[last], current)
		if err != nil {
			return nil, fmt.Errorf("building dynasty proof: epoch %d: %w", last, err)
		}
		proven, err := provenValidatorSet(entry)
		if err != nil {
			return nil, fmt.Errorf("building dynasty proof: epoch %d: %w", last, err)
		}
		if proven.Epoch() != last+1 {
			return nil, fmt.Errorf("building dynasty proof: "+
				"the proof of epoch %d proves the validator set of epoch %d", last, proven.Epoch())
		}
		entries = append(entries, entry)
		current = proven
		epoch = last + 1
	}
	return NewDynastyProof(chainID, anchor.Epoch(), endEpoch, entries)
}

// lastReachableEpoch returns the last epoch of the run, starting at first, of epoch proofs before endEpoch that each
// reach the quorum of current. It returns an error when the proof of an epoch in the run, or of first, is missing,
// or the proof of first does not reach the quorum of current.
func lastReachableEpoch(
	// The validator set the next entry is verified against.
	current *validatorset.ValidatorSet,
	// The first epoch whose proof the next entry may be.
	first uint64,
	// The epoch whose validator set the dynasty proof proves.
	endEpoch uint64,
	// The stored epoch proofs, keyed by the epoch of the block each one's state proof is from.
	epochProofs map[uint64]*bud.SignedStateProof,
) (uint64, error) {
	reachable, err := reachesQuorum(current, first, epochProofs)
	if err != nil {
		return 0, err
	}
	if !reachable {
		return 0, fmt.Errorf("the proof of epoch %d does not reach the quorum of the validator set of epoch %d",
			first, current.Epoch())
	}
	last := first
	for last+1 < endEpoch {
		reachable, err := reachesQuorum(current, last+1, epochProofs)
		if err != nil {
			return 0, err
		}
		if !reachable {
			break
		}
		last++
	}
	return last, nil
}

// reachesQuorum reports whether the signatures on the proof of epoch, from members of current under their schemes,
// hold at least current's quorum. It does not verify the signatures. It returns an error when the proof is missing.
func reachesQuorum(
	// The validator set whose quorum to reach.
	current *validatorset.ValidatorSet,
	// The epoch whose proof to check.
	epoch uint64,
	// The stored epoch proofs, keyed by the epoch of the block each one's state proof is from.
	epochProofs map[uint64]*bud.SignedStateProof,
) (bool, error) {
	proof, found := epochProofs[epoch]
	if !found || proof == nil {
		return false, fmt.Errorf("no stored proof of epoch %d", epoch)
	}
	var weight uint64
	for _, signature := range proof.Signatures() {
		member, found := current.Validator(signature.PublicKey())
		if found && member.Scheme() == signature.Scheme() {
			// Members' weights sum to the set's total weight without overflowing, and each signs at most
			// once.
			weight += member.Weight()
		}
	}
	return weight >= current.Quorum(), nil
}

// signedByMembers returns proof with only the signatures of members of current under their schemes.
func signedByMembers(
	// The epoch proof to prune.
	proof *bud.SignedStateProof,
	// The validator set proof is verified against.
	current *validatorset.ValidatorSet,
) (*bud.SignedStateProof, error) {
	var kept []validatorset.Signature
	for _, signature := range proof.Signatures() {
		if current.IsSigner(signature) {
			kept = append(kept, signature)
		}
	}
	pruned, err := bud.NewSignedStateProof(proof.StateProof(), kept)
	if err != nil {
		return nil, fmt.Errorf("pruning signatures: %w", err)
	}
	return pruned, nil
}
