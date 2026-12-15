package lakeops

// ProgressReporter receives the progress of a long-running operation.
type ProgressReporter interface {
	// ReportProgress reports that done of total units of work are complete. total may be an upper bound.
	ReportProgress(done uint64, total uint64)
}

var _ ProgressReporter = NoProgress{}

// NoProgress is a ProgressReporter that ignores every report.
type NoProgress struct{}

// ReportProgress ignores the report.
func (NoProgress) ReportProgress(uint64, uint64) {}
