package evm

// checkpointStoreName identifies this store to the schedule it checkpoints on.
const checkpointStoreName = "EVM SS"

// GetLatestBlock returns the highest version applied to this store, or 0 when nothing has been
// applied. This is the store's ingest position, not its newest snapshot.
func (s *EVMStateStore) GetLatestBlock() (uint64, error) {
	latest := s.GetLatestVersion()
	if latest <= 0 {
		return 0, nil
	}
	return uint64(latest), nil //nolint:gosec // guarded positive above
}
