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

// storeBucket is one store's part of a bucket: its batch files, named by batch, and its metadata file, all under
// the store's prefix.
type storeBucket struct {
	// The bucket holding the batch files.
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

// Returns the bucket key of the batch file holding the provided batch.
func (b *storeBucket) batchFileKey(batch BatchDescriptor) string {
	return b.prefix + batch.FileName()
}

// Opens a writer of the batch file holding the provided batch. The batch file exists only once the writer closes
// without error; cancelling ctx aborts the write.
func (b *storeBucket) NewBatchWriter(ctx context.Context, batch BatchDescriptor) (*blob.Writer, error) {
	options := &blob.WriterOptions{ContentType: lakecommon.ObjectContentType}
	writer, err := b.bucket.NewWriter(ctx, b.batchFileKey(batch), options)
	if err != nil {
		return nil, fmt.Errorf("open writer for batch %s: %w", batch.FileName(), err)
	}
	return writer, nil
}

// Opens a reader over the batch file holding the provided batch, from the provided offset to its end.
func (b *storeBucket) OpenBatch(
	ctx context.Context,
	batch BatchDescriptor,
	offset uint64,
) (
	stream io.ReadCloser,
	// The size of the whole batch file.
	size uint64,
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	//nolint:gosec // a batch file offset never nears 2^63
	reader, err := b.bucket.NewRangeReader(ctx, b.batchFileKey(batch), int64(offset), -1, nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("open reader for batch %s: %w", batch.FileName(), err)
	}
	//nolint:gosec // max() leaves no negative size
	return reader, uint64(max(reader.Size(), 0)), true, nil
}

// Reads the provided range of the batch file holding the provided batch whole.
func (b *storeBucket) ReadBatchRange(
	ctx context.Context,
	batch BatchDescriptor,
	// The offset in the batch file of the first byte read.
	offset uint64,
	// The number of bytes read.
	length uint64,
) (
	// The bytes read, fewer than length only if the batch file ends inside the range.
	data []byte,
	// The size of the whole batch file.
	size uint64,
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	//nolint:gosec // a batch file offset or length never nears 2^63
	reader, err := b.bucket.NewRangeReader(ctx, b.batchFileKey(batch), int64(offset), int64(length), nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("open reader for batch %s: %w", batch.FileName(), err)
	}
	// The batch file is only read, so closing it cannot lose anything.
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
			length, offset, batch.FileName(), err)
	}
	return data, size, true, nil
}

// Reports whether the batch file holding the provided batch exists.
func (b *storeBucket) HasBatch(ctx context.Context, batch BatchDescriptor) (bool, error) {
	exists, err := b.bucket.Exists(ctx, b.batchFileKey(batch))
	if err != nil {
		return false, fmt.Errorf("check batch %s: %w", batch.FileName(), err)
	}
	return exists, nil
}

// Deletes the batch file with the provided name under the store's prefix. Deleting an absent batch file succeeds.
func (b *storeBucket) DeleteFile(ctx context.Context, name string) error {
	err := b.bucket.Delete(ctx, b.prefix+name)
	if err != nil && gcerrors.Code(err) != gcerrors.NotFound {
		return fmt.Errorf("delete batch file %s: %w", name, err)
	}
	return nil
}

// ReadMetadata returns the content of the store's metadata file.
func (b *storeBucket) ReadMetadata(
	ctx context.Context,
) (
	data []byte,
	// False if the metadata file does not exist.
	ok bool,
	err error,
) {
	return lakecommon.ReadMetadataObject(ctx, b.bucket, b.prefix)
}

// Replaces the content of the store's metadata file with the provided bytes.
func (b *storeBucket) WriteMetadata(ctx context.Context, data []byte) error {
	return lakecommon.WriteMetadataObject(ctx, b.bucket, b.prefix, data)
}

// Returns the names of the store's batch files whose first key is at or above the provided key, in ascending order of
// first key. Its cost does not grow with the number of batch files below that key.
func (b *storeBucket) ListFilesFrom(ctx context.Context, key uint64) ([]string, error) {
	var names []string
	for _, prefix := range prefixesAtOrAbove(key) {
		for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
			page, nextPageToken, err := b.ListPage(ctx, prefix, pageToken)
			if err != nil {
				return nil, err
			}
			names = append(names, page...)
			pageToken = nextPageToken
		}
	}
	return names, nil
}

// ListPage lists the page named by pageToken of the store's batch files whose names start with namePrefix, in ascending
// order of name. It returns each name under the store's prefix, leaving out the metadata file.
func (b *storeBucket) ListPage(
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
	options := &blob.ListOptions{Prefix: b.prefix + namePrefix}
	listing, nextPageToken, err := b.bucket.ListPage(ctx, pageToken, lakecommon.ListPageSize, options)
	if err != nil {
		return nil, nil, fmt.Errorf("list batch files: %w", err)
	}
	names = make([]string, 0, len(listing))
	for _, listed := range listing {
		name := strings.TrimPrefix(listed.Key, b.prefix)
		if name != lakecommon.MetadataObjectName {
			names = append(names, name)
		}
	}
	return names, nextPageToken, nil
}
