package types

// SyncStatus contains this node's RoadBlock synchronization cursors.
// WARNING: Highest is NOT the highest block on the network.
type SyncStatus struct {
	// Current is the next RoadBlock height awaiting an application proposal.
	Current RoadHeight
	// Highest is the next RoadBlock height awaiting a CommitQC.
	Highest RoadHeight
}
