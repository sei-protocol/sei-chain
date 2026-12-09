package evmlogical

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/memiavl"
	"github.com/sei-protocol/sei-chain/sei-db/tools/cmd/seidb/operations"
)

// readMemiavlEVMChangelogOverlay returns the last write to every EVM key in the memiavl changelog
// above the snapshot that OpenDB(height) loads, sorted by key, and the range it read.
func readMemiavlEVMChangelogOverlay(dbDir string, height int64) ([]operations.MemIAVLOverlayWrite, memiavl.TreeChangelogRange, error) {
	overlay, r, err := operations.ReadMemIAVLChangelogOverlay(dbDir, height, keys.EVMStoreKey)
	if err != nil {
		return nil, memiavl.TreeChangelogRange{}, err
	}
	var deletes, payloadBytes int
	for _, w := range overlay {
		payloadBytes += len(w.Key) + len(w.Value)
		if w.Deleted {
			deletes++
		}
	}
	digestOut.sayf("memiavl changelog overlay: snapshot=%d %s keys=%d deletes=%d key_value_bytes=%d\n",
		r.SnapshotVersion, changelogVersionsText(r), len(overlay), deletes, payloadBytes)
	return overlay, r, nil
}

// changelogVersionsText names the changelog versions r replays above its snapshot.
func changelogVersionsText(r memiavl.TreeChangelogRange) string {
	if r.Version < r.StartVersion {
		return "no changelog versions"
	}
	return fmt.Sprintf("changelog versions %d to %d", r.StartVersion, r.Version)
}
