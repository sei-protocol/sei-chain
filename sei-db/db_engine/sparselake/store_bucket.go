package sparselake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// storeNameRegex matches the store names NewSparseDataLakeWriter() accepts.
var storeNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// objectNameLength is the number of decimal digits in the name of a key's object.
const objectNameLength = 20

// metadataObjectName is the name of the metadata object under a store's prefix.
const metadataObjectName = "metadata"

// listPageSize is the number of objects requested per page when listing a store's objects.
const listPageSize = 1000

// contentType is the content type of every object a data lake writes.
const contentType = "application/octet-stream"

// storeBucket is one store's part of a bucket, read and written by uint64 key. A key is stored under the store's
// prefix as 20 zero-padded decimal digits, so that listing the prefix visits keys from lowest to highest.
type storeBucket struct {
	// The bucket holding the objects.
	bucket *blob.Bucket

	// The store name followed by "/".
	prefix string
}

// Returns the part of the provided bucket holding the store named storeName.
func newStoreBucket(bucket *blob.Bucket, storeName string) *storeBucket {
	return &storeBucket{
		bucket: bucket,
		prefix: storeName + "/",
	}
}

// Returns the name of the object holding the provided key.
func (o *storeBucket) dataObjectKey(key uint64) string {
	return o.prefix + objectName(key)
}

// metadataObjectKey returns the name of the store's metadata object.
func (o *storeBucket) metadataObjectKey() string {
	return o.prefix + metadataObjectName
}

// Writes the bytes read from the provided stream, without framing them, as the data object holding the provided key.
// A failed attempt leaves no object behind. It does not close the stream.
func (o *storeBucket) PutStream(
	ctx context.Context,
	key uint64,
	stream datalaketypes.DataLakeStream,
	// If true, the stream is reset to its first byte before it is read.
	reset bool,
) (
	// The number of bytes written. Zero on failure.
	written int64,
	// True if the failure came from the stream rather than from the bucket.
	streamFailed bool,
	err error,
) {
	if reset {
		if err := stream.Reset(); err != nil {
			return 0, true, fmt.Errorf("reset stream for key %d: %w", key, err)
		}
	}

	// Cancelling the writer's context is how a CDK write is aborted.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	options := &blob.WriterOptions{ContentType: contentType}
	writer, err := o.bucket.NewWriter(writeCtx, o.dataObjectKey(key), options)
	if err != nil {
		return 0, false, fmt.Errorf("open writer for key %d: %w", key, err)
	}
	source := &streamSource{stream: stream}
	written, err = io.Copy(writer, source)
	if err != nil {
		cancel()
		_ = writer.Close()
		return 0, source.err != nil, fmt.Errorf("stream key %d: %w", key, err)
	}
	if err := writer.Close(); err != nil {
		return 0, false, fmt.Errorf("close writer for key %d: %w", key, err)
	}
	return written, false, nil
}

// streamSource reads a datalaketypes.DataLakeStream and records the first error it returns other than io.EOF.
type streamSource struct {
	// The stream read.
	stream datalaketypes.DataLakeStream

	// The stream's first error other than io.EOF.
	err error
}

// Read reads from the stream.
func (s *streamSource) Read(p []byte) (int, error) {
	n, err := s.stream.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && s.err == nil {
		s.err = err
	}
	return n, err
}

// Deletes the object holding the provided key. Deleting an absent object succeeds.
func (o *storeBucket) Delete(ctx context.Context, key uint64) error {
	err := o.bucket.Delete(ctx, o.dataObjectKey(key))
	if err != nil && gcerrors.Code(err) != gcerrors.NotFound {
		return fmt.Errorf("delete key %d: %w", key, err)
	}
	return nil
}

// Opens a reader over the data object holding the provided key, framing included.
func (o *storeBucket) GetStream(
	ctx context.Context,
	key uint64,
) (
	object io.ReadCloser,
	// False if the object does not exist.
	ok bool,
	err error,
) {
	reader, err := o.bucket.NewReader(ctx, o.dataObjectKey(key), nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open reader for key %d: %w", key, err)
	}
	return reader, true, nil
}

// Reports whether the object holding the provided key exists.
func (o *storeBucket) Has(ctx context.Context, key uint64) (bool, error) {
	exists, err := o.bucket.Exists(ctx, o.dataObjectKey(key))
	if err != nil {
		return false, fmt.Errorf("check key %d: %w", key, err)
	}
	return exists, nil
}

// ReadMetadata returns the content of the store's metadata object.
func (o *storeBucket) ReadMetadata(
	ctx context.Context,
) (
	data []byte,
	// False if the metadata object does not exist.
	ok bool,
	err error,
) {
	data, err = o.bucket.ReadAll(ctx, o.metadataObjectKey())
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read metadata: %w", err)
	}
	return data, true, nil
}

// Replaces the content of the store's metadata object with the provided bytes.
func (o *storeBucket) WriteMetadata(ctx context.Context, data []byte) error {
	options := &blob.WriterOptions{ContentType: contentType}
	if err := o.bucket.WriteAll(ctx, o.metadataObjectKey(), data, options); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	return nil
}

// ListPage lists the page of the store's data objects named by pageToken, from lowest key to highest. It returns the
// name of each object under the store's prefix.
func (o *storeBucket) ListPage(
	ctx context.Context,
	// blob.FirstPageToken, or the token returned with the previous page.
	pageToken []byte,
) (
	names []string,
	// The token naming the next page, or empty if this page was the last.
	nextPageToken []byte,
	err error,
) {
	options := &blob.ListOptions{Prefix: o.prefix}
	objects, nextPageToken, err := o.bucket.ListPage(ctx, pageToken, listPageSize, options)
	if err != nil {
		return nil, nil, fmt.Errorf("list objects: %w", err)
	}
	names = make([]string, 0, len(objects))
	for _, object := range objects {
		name := strings.TrimPrefix(object.Key, o.prefix)
		if name != metadataObjectName {
			names = append(names, name)
		}
	}
	return names, nextPageToken, nil
}

// Returns the name, within its store, of the object holding the provided key.
func objectName(key uint64) string {
	return fmt.Sprintf("%0*d", objectNameLength, key)
}

// Returns the key held by the object with the provided name within its store.
func parseObjectName(name string) (uint64, error) {
	if len(name) != objectNameLength {
		return 0, fmt.Errorf("object name %q is not %d digits", name, objectNameLength)
	}
	key, err := strconv.ParseUint(name, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("object name %q: %w", name, err)
	}
	return key, nil
}

// isRetryableCDKError reports whether a failed backing store operation may succeed if attempted again.
func isRetryableCDKError(err error) bool {
	switch gcerrors.Code(err) {
	case gcerrors.Unknown, gcerrors.Internal, gcerrors.ResourceExhausted, gcerrors.DeadlineExceeded:
		return true
	default:
		return false
	}
}

// sleepBackoff waits config.RetryBackoff. It returns false if ctx ends first.
func sleepBackoff(ctx context.Context, config SparseDataLakeConfig) bool {
	timer := time.NewTimer(config.RetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
