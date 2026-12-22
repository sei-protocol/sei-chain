package lakecommon

// WriteResult is the outcome of a write, delete or upload submitted to a data lake's bucket writer. Its error is
// valid once the write is done.
type WriteResult struct {
	// A key the submitter associates with the write.
	key uint64

	// The write's failure, if any.
	err error

	// Closed when the write finishes.
	done chan struct{}
}

// NewWriteResult returns the outcome, not yet complete, of a write associated with the provided key.
func NewWriteResult(key uint64) *WriteResult {
	return &WriteResult{key: key, done: make(chan struct{})}
}

// Complete records the outcome of the write and wakes anyone waiting for it. Must be called exactly once.
func (result *WriteResult) Complete(err error) {
	result.err = err
	close(result.done)
}

// Key returns the key the submitter associated with the write.
func (result *WriteResult) Key() uint64 {
	return result.key
}

// Wait blocks until the write finishes and returns its failure, if any.
func (result *WriteResult) Wait() error {
	<-result.done
	return result.err
}

// Check returns the write's failure, if any, without blocking.
func (result *WriteResult) Check() (
	err error,
	// False if the write has not finished, in which case err is nil.
	done bool,
) {
	select {
	case <-result.done:
		return result.err, true
	default:
		return nil, false
	}
}
