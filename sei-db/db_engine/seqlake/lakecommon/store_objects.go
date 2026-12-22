package lakecommon

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// StoreNameRegex matches the store names a data lake accepts.
var StoreNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// MetadataObjectName is the name of the metadata object under a store's prefix.
const MetadataObjectName = "metadata"

// ListPageSize is the number of objects requested per page when listing a store's objects.
const ListPageSize = 1000

// ObjectContentType is the content type of every object a data lake writes.
const ObjectContentType = "application/octet-stream"

// ReadMetadataObject returns the content of a store's metadata object.
func ReadMetadataObject(
	ctx context.Context,
	bucket *blob.Bucket,
	// The store name followed by "/".
	storePrefix string,
) (
	data []byte,
	// False if the metadata object does not exist.
	found bool,
	err error,
) {
	data, err = bucket.ReadAll(ctx, storePrefix+MetadataObjectName)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read metadata: %w", err)
	}
	return data, true, nil
}

// WriteMetadataObject replaces the content of a store's metadata object with the provided bytes.
func WriteMetadataObject(
	ctx context.Context,
	bucket *blob.Bucket,
	// The store name followed by "/".
	storePrefix string,
	data []byte,
) error {
	options := &blob.WriterOptions{ContentType: ObjectContentType}
	if err := bucket.WriteAll(ctx, storePrefix+MetadataObjectName, data, options); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	return nil
}

// IsRetryableCDKError reports whether a failed backing store operation may succeed if attempted again.
func IsRetryableCDKError(err error) bool {
	switch gcerrors.Code(err) {
	case gcerrors.Unknown, gcerrors.Internal, gcerrors.ResourceExhausted, gcerrors.DeadlineExceeded:
		return true
	default:
		return false
	}
}

// SleepBackoff waits for the provided backoff. It returns false if ctx ends first.
func SleepBackoff(ctx context.Context, backoff time.Duration) bool {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
