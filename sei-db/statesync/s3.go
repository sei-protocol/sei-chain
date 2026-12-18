package statesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// abortTimeout bounds the abort of a multipart upload, which can run after the context of the
// caller is canceled. Close of the storage waits for it; the bucket lifecycle rule removes the
// parts of an abort that does not complete.
const abortTimeout = 5 * time.Second

// unmatchedVersion is an ETag that no object has.
const unmatchedVersion = `"00000000000000000000000000000000"`

// errConditionsIgnored is the error of a bucket that writes an object whose If-Match is not met.
var errConditionsIgnored = errors.New("the bucket ignores If-Match, which the archive upload needs")

// ErrUnsignedDenied is the error of an unsigned request that S3 refuses. Without s3:ListBucket, S3
// refuses a key that has no object as it refuses a key it does not grant.
var ErrUnsignedDenied = errors.New("the bucket refused an unsigned request: it grants no public read of the key, or has no object at it")

// S3Store is an ObjectStore in one S3 bucket.
type S3Store struct {
	bucket   string
	client   *s3.Client
	uploader *transfermanager.Client
	// unsigned is the error of the AWS SDK default chain when the store sends unsigned requests,
	// and nil when it signs them.
	unsigned error
}

var _ ObjectStore = (*S3Store)(nil)

// NewS3Store returns the S3Store of bucket. It takes the credentials from the AWS SDK default chain,
// and the region from region, or from the AWS SDK default configuration when region is empty. It
// returns an error when neither gives a region.
func NewS3Store(ctx context.Context, bucket, region string) (*S3Store, error) {
	return newS3Store(ctx, bucket, region, false)
}

// NewS3ReadStore is NewS3Store for downloads from a bucket that may grant public read. When the AWS
// SDK default chain gives no credentials, the store sends unsigned requests and Unsigned reports
// why; Get and Stat of a key with no object then return ErrUnsignedDenied, not ErrObjectNotFound.
func NewS3ReadStore(ctx context.Context, bucket, region string) (*S3Store, error) {
	return newS3Store(ctx, bucket, region, true)
}

// newS3Store is NewS3Store, or NewS3ReadStore when allowUnsigned is set, with options for the S3
// client.
func newS3Store(ctx context.Context, bucket, region string, allowUnsigned bool, clientOpts ...func(*s3.Options)) (*S3Store, error) {
	if bucket == "" {
		return nil, errors.New("s3 bucket is empty")
	}
	var opts []func(*awsconfig.LoadOptions) error
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	if cfg.Region == "" {
		return nil, fmt.Errorf("s3 bucket %s: no AWS region is configured", bucket)
	}
	var unsigned error
	if allowUnsigned {
		if unsigned, err = unsignIfNoCredentials(ctx, &cfg); err != nil {
			return nil, err
		}
	}
	client := s3.NewFromConfig(cfg, append([]func(*s3.Options){quietSkippedChecksums}, clientOpts...)...)
	uploader := transfermanager.New(client, func(o *transfermanager.Options) {
		o.FailTimeout = abortTimeout
	})
	return &S3Store{bucket: bucket, client: client, uploader: uploader, unsigned: unsigned}, nil
}

// quietSkippedChecksums stops the S3 client from logging a warning for each download whose
// checksum it does not validate.
func quietSkippedChecksums(o *s3.Options) {
	// The SDK cannot validate the composite checksum of an object uploaded in parts, which Put does
	// with each archive large enough. Import verifies an archive against its manifest and its state
	// sync proof.
	o.DisableLogOutputChecksumValidationSkipped = true
}

// unsignIfNoCredentials makes cfg send unsigned requests when its credentials provider gives no
// credentials, and returns the error of that provider. It returns nil, and leaves cfg as it is,
// when the provider gives credentials. It returns an error only when ctx is done.
func unsignIfNoCredentials(ctx context.Context, cfg *aws.Config) (unsigned error, err error) {
	if cfg.Credentials == nil {
		unsigned = errors.New("no AWS credentials provider")
	} else if _, unsigned = cfg.Credentials.Retrieve(ctx); unsigned == nil {
		return nil, nil
	}
	// A canceled lookup says nothing about the credentials, so it does not fall back.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg.Credentials = aws.AnonymousCredentials{}
	return unsigned, nil
}

// Put uploads the object at key, in parts when it is large.
func (s *S3Store) Put(ctx context.Context, key string, body io.Reader, size int64, pre Precondition) error {
	in := &transfermanager.UploadObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
	}
	if pre.Absent {
		in.IfNoneMatch = aws.String("*")
	}
	if pre.Version != "" {
		in.IfMatch = aws.String(pre.Version)
	}
	_, err := s.uploader.UploadObject(ctx, in)
	if err != nil {
		if preconditionFailed(err, pre) {
			return fmt.Errorf("upload %s: %w: %w", s.url(key), ErrPreconditionFailed, err)
		}
		if writeConflict(err) {
			return fmt.Errorf("upload %s: %w: %w", s.url(key), ErrWriteConflict, err)
		}
		return fmt.Errorf("upload %s: %w", s.url(key), err)
	}
	return nil
}

// preconditionFailed reports whether err is the S3 answer to a request whose key did not meet pre.
// S3 answers PreconditionFailed, or NoSuchKey to If-Match when no object has the key.
func preconditionFailed(err error, pre Precondition) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "PreconditionFailed":
		return true
	case "NoSuchKey":
		return pre.Version != ""
	}
	return false
}

// writeConflict reports whether err is the S3 answer to a conditional request that met another
// write to its key.
func writeConflict(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict"
}

// Get returns the content of the object at key, with its ETag as the version and its
// Last-Modified time.
func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var noKey *s3types.NoSuchKey
		if errors.As(err, &noKey) {
			return nil, ObjectInfo{}, fmt.Errorf("%s: %w", s.url(key), ErrObjectNotFound)
		}
		return nil, ObjectInfo{}, s.requestError("download", key, err)
	}
	return out.Body, ObjectInfo{Version: aws.ToString(out.ETag), Modified: aws.ToTime(out.LastModified)}, nil
}

// Stat returns the ETag of the object at key as the version, and its Last-Modified time.
func (s *S3Store) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var notFound *s3types.NotFound
		if errors.As(err, &notFound) {
			return ObjectInfo{}, fmt.Errorf("%s: %w", s.url(key), ErrObjectNotFound)
		}
		return ObjectInfo{}, s.requestError("stat", key, err)
	}
	return ObjectInfo{Version: aws.ToString(out.ETag), Modified: aws.ToTime(out.LastModified)}, nil
}

// requestError returns the error of a failed op on the object at key. When the store sends
// unsigned requests and S3 answers 403 Forbidden, it wraps ErrUnsignedDenied and names the error of
// the AWS SDK default chain.
func (s *S3Store) requestError(op, key string, err error) error {
	var resp *awshttp.ResponseError
	if s.unsigned != nil && errors.As(err, &resp) && resp.HTTPStatusCode() == http.StatusForbidden {
		return fmt.Errorf("%s %s: %w; requests are unsigned because the AWS SDK found no credentials (%v): %w", op, s.url(key), ErrUnsignedDenied, s.unsigned, err)
	}
	return fmt.Errorf("%s %s: %w", op, s.url(key), err)
}

// Unsigned returns the error of the AWS SDK default chain when the store sends unsigned requests,
// and nil when it signs them.
func (s *S3Store) Unsigned() error {
	return s.unsigned
}

// Region returns the AWS region of the store.
func (s *S3Store) Region() string {
	return s.client.Options().Region
}

// CredentialSource retrieves the AWS credentials of the store and returns the name of their
// provider.
func (s *S3Store) CredentialSource(ctx context.Context) (string, error) {
	provider := s.client.Options().Credentials
	if provider == nil {
		return "", errors.New("no AWS credentials provider")
	}
	creds, err := provider.Retrieve(ctx)
	if err != nil {
		return "", fmt.Errorf("retrieve aws credentials: %w", err)
	}
	return creds.Source, nil
}

// CheckWrite checks that the store can upload an archive: it starts a multipart upload at key and
// aborts it, then puts key with an If-Match that no object meets. It needs s3:PutObject and
// s3:AbortMultipartUpload, and leaves no object on a bucket that honors If-Match. It returns an
// error wrapping errConditionsIgnored when the bucket writes the object anyway.
func (s *S3Store) CheckWrite(ctx context.Context, key string) error {
	if err := s.checkMultipartUpload(ctx, key); err != nil {
		return err
	}
	err := s.Put(ctx, key, bytes.NewReader(nil), 0, Precondition{Version: unmatchedVersion})
	switch {
	case errors.Is(err, ErrPreconditionFailed):
		return nil
	case err == nil:
		return fmt.Errorf("%w; remove %s", errConditionsIgnored, s.url(key))
	default:
		return fmt.Errorf("conditional put at %s: %w", s.url(key), err)
	}
}

// checkMultipartUpload starts a multipart upload at key and aborts it.
func (s *S3Store) checkMultipartUpload(ctx context.Context, key string) error {
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("start a multipart upload at %s: %w", s.url(key), err)
	}
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	_, err = s.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: out.UploadId,
	})
	if err != nil {
		return fmt.Errorf("abort the multipart upload at %s: %w", s.url(key), err)
	}
	return nil
}

func (s *S3Store) url(key string) string {
	return "s3://" + s.bucket + "/" + key
}
