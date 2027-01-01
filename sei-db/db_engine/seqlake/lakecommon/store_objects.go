package lakecommon

import (
	"context"
	"fmt"
	"io"
	"regexp"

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

// MaxMetadataObjectSize is the most bytes a store's metadata object may hold.
const MaxMetadataObjectSize = 1 << 20

// ReadMetadataObject returns the content of a store's metadata object. Returns an error if the object holds more than
// MaxMetadataObjectSize bytes.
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
	reader, err := bucket.NewReader(ctx, storePrefix+MetadataObjectName, nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open metadata: %w", err)
	}
	// The metadata object is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	// The bucket is not trusted, so the read stops one byte past the limit rather than at the object's end.
	data, err = io.ReadAll(io.LimitReader(reader, MaxMetadataObjectSize+1))
	if err != nil {
		return nil, false, fmt.Errorf("read metadata: %w", err)
	}
	if len(data) > MaxMetadataObjectSize {
		return nil, false, fmt.Errorf("the metadata object holds more than the limit of %d bytes",
			MaxMetadataObjectSize)
	}
	return data, true, nil
}

// WriteMetadataObject replaces the content of a store's metadata object with the provided bytes. Returns an error,
// writing nothing, if they are more than MaxMetadataObjectSize bytes.
func WriteMetadataObject(
	ctx context.Context,
	bucket *blob.Bucket,
	// The store name followed by "/".
	storePrefix string,
	data []byte,
) error {
	if len(data) > MaxMetadataObjectSize {
		return fmt.Errorf("refuse to write %d bytes of metadata, more than the limit of %d",
			len(data), MaxMetadataObjectSize)
	}
	options := &blob.WriterOptions{ContentType: ObjectContentType}
	if err := bucket.WriteAll(ctx, storePrefix+MetadataObjectName, data, options); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	return nil
}
