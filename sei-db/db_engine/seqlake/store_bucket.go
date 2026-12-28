package seqlake

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// storeBucket is one store's part of a bucket: its batch objects, named by batch, and its metadata object, all under
// the store's prefix.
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

// Returns the bucket key of the object holding the provided batch.
func (o *storeBucket) batchObjectKey(batch BatchDescriptor) string {
	return o.prefix + batch.ObjectName()
}

// Opens a writer of the object holding the provided batch. The object exists only once the writer closes without
// error; cancelling ctx aborts the write.
func (o *storeBucket) NewBatchWriter(ctx context.Context, batch BatchDescriptor) (*blob.Writer, error) {
	options := &blob.WriterOptions{ContentType: lakecommon.ObjectContentType}
	writer, err := o.bucket.NewWriter(ctx, o.batchObjectKey(batch), options)
	if err != nil {
		return nil, fmt.Errorf("open writer for batch %s: %w", batch.ObjectName(), err)
	}
	return writer, nil
}

// Opens a reader over the object holding the provided batch, from the provided offset to its end.
func (o *storeBucket) OpenBatch(
	ctx context.Context,
	batch BatchDescriptor,
	offset uint64,
) (
	object io.ReadCloser,
	// The size of the whole object.
	size uint64,
	// False if the object does not exist.
	found bool,
	err error,
) {
	//nolint:gosec // an object offset never nears 2^63
	reader, err := o.bucket.NewRangeReader(ctx, o.batchObjectKey(batch), int64(offset), -1, nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("open reader for batch %s: %w", batch.ObjectName(), err)
	}
	//nolint:gosec // max() leaves no negative size
	return reader, uint64(max(reader.Size(), 0)), true, nil
}

// Reads the provided range of the object holding the provided batch whole.
func (o *storeBucket) ReadBatchRange(
	ctx context.Context,
	batch BatchDescriptor,
	// The offset in the object of the first byte read.
	offset uint64,
	// The number of bytes read.
	length uint64,
) (
	// The bytes read, fewer than length only if the object ends inside the range.
	data []byte,
	// The size of the whole object.
	size uint64,
	// False if the object does not exist.
	found bool,
	err error,
) {
	//nolint:gosec // an object offset or length never nears 2^63
	reader, err := o.bucket.NewRangeReader(ctx, o.batchObjectKey(batch), int64(offset), int64(length), nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("open reader for batch %s: %w", batch.ObjectName(), err)
	}
	// The object is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	//nolint:gosec // max() leaves no negative size
	size = uint64(max(reader.Size(), 0))
	if offset < size {
		length = min(length, size-offset)
	} else {
		length = 0
	}
	data = make([]byte, length)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, 0, false, fmt.Errorf("read %d bytes at offset %d of batch %s: %w",
			length, offset, batch.ObjectName(), err)
	}
	return data, size, true, nil
}

// Reports whether the object holding the provided batch exists.
func (o *storeBucket) HasBatch(ctx context.Context, batch BatchDescriptor) (bool, error) {
	exists, err := o.bucket.Exists(ctx, o.batchObjectKey(batch))
	if err != nil {
		return false, fmt.Errorf("check batch %s: %w", batch.ObjectName(), err)
	}
	return exists, nil
}

// Deletes the object with the provided name under the store's prefix. Deleting an absent object succeeds.
func (o *storeBucket) DeleteObject(ctx context.Context, name string) error {
	err := o.bucket.Delete(ctx, o.prefix+name)
	if err != nil && gcerrors.Code(err) != gcerrors.NotFound {
		return fmt.Errorf("delete object %s: %w", name, err)
	}
	return nil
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
	return lakecommon.ReadMetadataObject(ctx, o.bucket, o.prefix)
}

// Replaces the content of the store's metadata object with the provided bytes.
func (o *storeBucket) WriteMetadata(ctx context.Context, data []byte) error {
	return lakecommon.WriteMetadataObject(ctx, o.bucket, o.prefix, data)
}

// ListPage lists the page named by pageToken of the store's objects whose names start with namePrefix, in ascending
// order of name. It returns each name under the store's prefix, leaving out the metadata object.
func (o *storeBucket) ListPage(
	ctx context.Context,
	namePrefix string,
	// blob.FirstPageToken, or the token returned with the previous page.
	pageToken []byte,
) (
	names []string,
	// The token naming the next page, or empty if this page was the last.
	nextPageToken []byte,
	err error,
) {
	options := &blob.ListOptions{Prefix: o.prefix + namePrefix}
	objects, nextPageToken, err := o.bucket.ListPage(ctx, pageToken, lakecommon.ListPageSize, options)
	if err != nil {
		return nil, nil, fmt.Errorf("list objects: %w", err)
	}
	names = make([]string, 0, len(objects))
	for _, object := range objects {
		name := strings.TrimPrefix(object.Key, o.prefix)
		if name != lakecommon.MetadataObjectName {
			names = append(names, name)
		}
	}
	return names, nextPageToken, nil
}
