package sparselake

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
)

// valueFileNameLength is the number of decimal digits in the name of a key's value file.
const valueFileNameLength = 20

// storeBucket is one store's part of a bucket, read and written by uint64 key. A key is stored under the store's
// prefix as 20 zero-padded decimal digits, so that listing the prefix visits keys from lowest to highest.
type storeBucket struct {
	// The bucket holding the value files.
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

// Returns the name of the value file holding the provided key.
func (b *storeBucket) valueFileKey(key uint64) string {
	return b.prefix + valueFileName(key)
}

// Writes the bytes read from the provided stream, without framing them, as the value file holding the provided key.
// A failed write leaves no value file behind. It does not close the stream.
func (b *storeBucket) PutStream(
	ctx context.Context,
	key uint64,
	stream io.Reader,
) (
	// The size of the value file written.
	size int64,
	err error,
) {
	// Cancelling the writer's context is how a CDK write is aborted.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	options := &blob.WriterOptions{ContentType: lakecommon.ObjectContentType}
	writer, err := b.bucket.NewWriter(writeCtx, b.valueFileKey(key), options)
	if err != nil {
		return 0, fmt.Errorf("open writer for key %d: %w", key, err)
	}
	size, err = io.Copy(writer, stream)
	if err != nil {
		cancel()
		_ = writer.Close()
		return 0, fmt.Errorf("stream key %d: %w", key, err)
	}
	if err := writer.Close(); err != nil {
		return 0, fmt.Errorf("close writer for key %d: %w", key, err)
	}
	return size, nil
}

// Deletes the value file holding the provided key. Deleting an absent value file succeeds.
func (b *storeBucket) Delete(ctx context.Context, key uint64) error {
	err := b.bucket.Delete(ctx, b.valueFileKey(key))
	if err != nil && gcerrors.Code(err) != gcerrors.NotFound {
		return fmt.Errorf("delete key %d: %w", key, err)
	}
	return nil
}

// Opens a reader over the value file holding the provided key, framing included.
func (b *storeBucket) GetStream(
	ctx context.Context,
	key uint64,
) (
	file io.ReadCloser,
	// False if the value file does not exist.
	ok bool,
	err error,
) {
	reader, err := b.bucket.NewReader(ctx, b.valueFileKey(key), nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open reader for key %d: %w", key, err)
	}
	return reader, true, nil
}

// Reports whether the value file holding the provided key exists.
func (b *storeBucket) Has(ctx context.Context, key uint64) (bool, error) {
	exists, err := b.bucket.Exists(ctx, b.valueFileKey(key))
	if err != nil {
		return false, fmt.Errorf("check key %d: %w", key, err)
	}
	return exists, nil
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

// Returns every key that has a value file in the store's part of the bucket, in ascending order.
func (b *storeBucket) ListKeys(ctx context.Context) ([]uint64, error) {
	var keys []uint64
	for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
		names, nextPageToken, err := b.ListPage(ctx, pageToken)
		if err != nil {
			return nil, fmt.Errorf("list keys: %w", err)
		}
		for _, name := range names {
			key, err := parseValueFileName(name)
			if err != nil {
				return nil, fmt.Errorf("parse value file name %q: %w", name, err)
			}
			keys = append(keys, key)
		}
		pageToken = nextPageToken
	}
	return keys, nil
}

// ListPage lists the page named by pageToken of the store's value files, from lowest key to highest. It returns the
// name of each value file under the store's prefix.
func (b *storeBucket) ListPage(
	ctx context.Context,
	// blob.FirstPageToken, or the token returned with the previous page.
	pageToken []byte,
) (
	names []string,
	// The token naming the next page, or empty if this page was the last.
	nextPageToken []byte,
	err error,
) {
	options := &blob.ListOptions{Prefix: b.prefix}
	listing, nextPageToken, err := b.bucket.ListPage(ctx, pageToken, lakecommon.ListPageSize, options)
	if err != nil {
		return nil, nil, fmt.Errorf("list value files: %w", err)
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

// Returns the name, within its store, of the value file holding the provided key.
func valueFileName(key uint64) string {
	return fmt.Sprintf("%0*d", valueFileNameLength, key)
}

// Returns the key held by the value file with the provided name within its store.
func parseValueFileName(name string) (uint64, error) {
	if len(name) != valueFileNameLength {
		return 0, fmt.Errorf("value file name %q is not %d digits", name, valueFileNameLength)
	}
	key, err := strconv.ParseUint(name, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("value file name %q: %w", name, err)
	}
	return key, nil
}
