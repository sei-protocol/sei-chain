package statesync

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
)

const testBucket = "snapshots"

// fakeS3 is an S3 endpoint that keeps objects in memory and honors If-Match and If-None-Match
// unless ignoreConditions is set. It answers AccessDenied to each request whose method is in deny,
// and ConditionalRequestConflict to the next conflicts conditional PUTs.
type fakeS3 struct {
	mu               sync.Mutex
	objects          map[string]memObject
	etags            int
	deny             map[string]bool
	ignoreConditions bool
	conflicts        int
	// uploads holds the multipart uploads that are started and not aborted.
	uploads map[string]bool
	// signed holds, for each request in order, whether it carried an Authorization header.
	signed []bool
	// compositeChecksums makes each GET answer with the checksum of an object uploaded in parts.
	compositeChecksums bool
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signed = append(f.signed, r.Header.Get("Authorization") != "")
	if f.deny[r.Method] {
		writeS3Error(w, http.StatusForbidden, "AccessDenied")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/"+testBucket+"/")
	obj, ok := f.objects[key]
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		id := fmt.Sprintf("upload-%d", len(f.uploads)+1)
		f.uploads[id] = true
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, testBucket, key, id)
		return
	case r.Method == http.MethodDelete && query.Has("uploadId"):
		if !f.uploads[query.Get("uploadId")] {
			writeS3Error(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		delete(f.uploads, query.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", obj.version)
		w.Header().Set("Last-Modified", obj.modified.Format(http.TimeFormat))
		if f.compositeChecksums {
			w.Header().Set("x-amz-checksum-crc32", "AAAAAA==-2")
			w.Header().Set("x-amz-checksum-type", "COMPOSITE")
		}
		_, _ = w.Write(obj.data)
	case http.MethodHead:
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", obj.version)
		w.Header().Set("Last-Modified", obj.modified.Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(len(obj.data)))
	case http.MethodPut:
		if f.conflicts > 0 && (r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "") {
			f.conflicts--
			writeS3Error(w, http.StatusConflict, "ConditionalRequestConflict")
			return
		}
		if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && !ok && !f.ignoreConditions {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		if !f.ignoreConditions && ((r.Header.Get("If-None-Match") == "*" && ok) || (r.Header.Get("If-Match") != "" && r.Header.Get("If-Match") != obj.version)) {
			writeS3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		f.etags++
		etag := fmt.Sprintf("%q", fmt.Sprint(f.etags))
		f.objects[key] = memObject{data: data, version: etag, modified: time.Now().UTC().Truncate(time.Second)}
		w.Header().Set("ETag", etag)
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// isolateAWSConfig points the AWS SDK at no shared config, no profile and static credentials.
func isolateAWSConfig(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
}

// removeAWSCredentials leaves the AWS SDK default chain with no credentials: no static keys, no web
// identity, no container endpoint, and no EC2 instance metadata.
func removeAWSCredentials(t *testing.T) {
	for _, name := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func newFakeS3Store(t *testing.T) *S3Store {
	t.Helper()
	store, _ := newFakeS3StoreWith(t)
	return store
}

// newFakeS3StoreWith returns an S3Store on a new fakeS3, and the fakeS3. It applies opts to the
// client after the options that point it at the fakeS3.
func newFakeS3StoreWith(t *testing.T, opts ...func(*s3.Options)) (*S3Store, *fakeS3) {
	t.Helper()
	isolateAWSConfig(t)
	return startFakeS3(t, false, opts...)
}

// newFakeS3ReadStore returns a store of NewS3ReadStore on a new fakeS3, and the fakeS3. It takes the
// credentials of the environment as the test leaves it.
func newFakeS3ReadStore(t *testing.T) (*S3Store, *fakeS3) {
	t.Helper()
	return startFakeS3(t, true)
}

// startFakeS3 returns an S3Store on a new fakeS3, and the fakeS3.
func startFakeS3(t *testing.T, allowUnsigned bool, opts ...func(*s3.Options)) (*S3Store, *fakeS3) {
	t.Helper()
	fake := &fakeS3{objects: map[string]memObject{}, deny: map[string]bool{}, uploads: map[string]bool{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	store, err := newS3Store(t.Context(), testBucket, "eu-central-1", allowUnsigned, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		for _, opt := range opts {
			opt(o)
		}
	})
	require.NoError(t, err)
	return store, fake
}

func putString(t *testing.T, store *S3Store, key, content string, pre Precondition) error {
	t.Helper()
	return store.Put(t.Context(), key, strings.NewReader(content), int64(len(content)), pre)
}

func TestS3StoreGetMissingKeyIsNotFound(t *testing.T) {
	store := newFakeS3Store(t)

	_, _, err := store.Get(t.Context(), "missing")

	require.ErrorIs(t, err, ErrObjectNotFound)
}

func TestS3StoreStat(t *testing.T) {
	store := newFakeS3Store(t)
	_, err := store.Stat(t.Context(), "k")
	require.ErrorIs(t, err, ErrObjectNotFound)
	require.NoError(t, putString(t, store, "k", "first", Precondition{}))

	info, err := store.Stat(t.Context(), "k")

	require.NoError(t, err)
	body, want, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, want, info)
}

func TestS3StorePutAbsent(t *testing.T) {
	store := newFakeS3Store(t)

	require.NoError(t, putString(t, store, "k", "first", Precondition{Absent: true}))
	err := putString(t, store, "k", "second", Precondition{Absent: true})

	require.ErrorIs(t, err, ErrPreconditionFailed)
	body, info, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	require.NotEmpty(t, info.Version)
	require.WithinDuration(t, time.Now(), info.Modified, time.Minute)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, "first", string(data))
}

func TestS3StorePutVersion(t *testing.T) {
	store := newFakeS3Store(t)
	require.NoError(t, putString(t, store, "k", "first", Precondition{}))
	body, info, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	require.NoError(t, body.Close())

	require.ErrorIs(t, putString(t, store, "k", "other", Precondition{Version: `"stale"`}), ErrPreconditionFailed)
	require.NoError(t, putString(t, store, "k", "second", Precondition{Version: info.Version}))
	require.ErrorIs(t, putString(t, store, "gone", "x", Precondition{Version: info.Version}), ErrPreconditionFailed)
}

func TestS3StoreAdvanceLatest(t *testing.T) {
	store := newFakeS3Store(t)

	_, err := ReadLatest(t.Context(), store, testChainID)
	require.ErrorIs(t, err, ErrObjectNotFound)
	newest, err := AdvanceLatest(t.Context(), store, testChainID, 8)
	require.NoError(t, err)
	require.Equal(t, int64(8), newest)
	newest, err = AdvanceLatest(t.Context(), store, testChainID, 3)
	require.NoError(t, err)
	require.Equal(t, int64(8), newest)
	newest, err = AdvanceLatest(t.Context(), store, testChainID, 12)
	require.NoError(t, err)
	require.Equal(t, int64(12), newest)
}

func TestS3StoreReportsItsAccess(t *testing.T) {
	store := newFakeS3Store(t)

	require.Equal(t, "eu-central-1", store.Region())
	source, err := store.CredentialSource(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, source)
}

func TestS3StoreCheckWriteLeavesNothing(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)

	require.NoError(t, store.CheckWrite(t.Context(), WriteCheckKey(testChainID)))

	require.Empty(t, fake.objects)
	require.Empty(t, fake.uploads)
}

func TestS3StoreCheckWriteAbortsAfterTheContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelAfterCreate := middleware.InitializeMiddlewareFunc("cancelAfterCreate", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if _, ok := in.Parameters.(*s3.CreateMultipartUploadInput); ok {
			cancel()
		}
		return out, md, err
	})
	store, fake := newFakeS3StoreWith(t, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			return stack.Initialize.Add(cancelAfterCreate, middleware.Before)
		})
	})

	require.NoError(t, store.checkMultipartUpload(ctx, WriteCheckKey(testChainID)))

	require.Empty(t, fake.uploads)
}

func TestS3StoreCheckWriteRefusesABucketThatIgnoresConditions(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)
	fake.ignoreConditions = true

	err := store.CheckWrite(t.Context(), WriteCheckKey(testChainID))

	require.ErrorIs(t, err, errConditionsIgnored)
}

func TestS3StoreCheckWriteReportsADeniedStep(t *testing.T) {
	for method, step := range map[string]string{
		http.MethodPost:   "start a multipart upload",
		http.MethodDelete: "abort the multipart upload",
		http.MethodPut:    "conditional put",
	} {
		t.Run(method, func(t *testing.T) {
			store, fake := newFakeS3StoreWith(t)
			fake.deny[method] = true

			err := store.CheckWrite(t.Context(), WriteCheckKey(testChainID))

			require.ErrorContains(t, err, step)
			require.ErrorContains(t, err, "AccessDenied")
		})
	}
}

func TestS3StorePutWriteConflict(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)
	fake.conflicts = 1

	err := putString(t, store, "k", "first", Precondition{Absent: true})

	require.ErrorIs(t, err, ErrWriteConflict)
	require.NotErrorIs(t, err, ErrPreconditionFailed)
	require.Empty(t, fake.objects)
}

func TestS3StoreAdvanceLatestRetriesAWriteConflict(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)
	fake.conflicts = 1

	newest, err := AdvanceLatest(t.Context(), store, testChainID, 8)

	require.NoError(t, err)
	require.Equal(t, int64(8), newest)
}

func TestS3StoreClaimUploadLosesAWriteConflict(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)
	fake.conflicts = 1

	got, err := ClaimUpload(t.Context(), store, testChainID, 40, "node-a", time.Now(), claimTimeout)

	require.NoError(t, err)
	require.False(t, got)
}

// logsOfACompositeChecksumGet reads an object back from a fakeS3 that answers with a composite
// checksum, through a store of newS3Store with allowUnsigned and opts, and returns what its S3 client
// logged.
func logsOfACompositeChecksumGet(t *testing.T, allowUnsigned bool, opts ...func(*s3.Options)) string {
	t.Helper()
	var logs strings.Builder
	opts = append(opts, func(o *s3.Options) {
		o.Logger = logging.LoggerFunc(func(_ logging.Classification, format string, v ...any) {
			_, _ = fmt.Fprintf(&logs, format+"\n", v...)
		})
	})
	store, fake := startFakeS3(t, allowUnsigned, opts...)
	fake.compositeChecksums = true
	require.NoError(t, putString(t, store, "k", "content", Precondition{}))

	body, _, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	defer func() { _ = body.Close() }()
	_, err = io.ReadAll(body)
	require.NoError(t, err)
	return logs.String()
}

func TestS3StoreDoesNotLogSkippedChecksums(t *testing.T) {
	const skipped = "Skipped validation of multipart checksum"
	t.Run("the client logs it when the option is off", func(t *testing.T) {
		isolateAWSConfig(t)
		logs := logsOfACompositeChecksumGet(t, false, func(o *s3.Options) {
			o.DisableLogOutputChecksumValidationSkipped = false
		})

		require.Contains(t, logs, skipped)
	})
	for _, allowUnsigned := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowUnsigned=%t", allowUnsigned), func(t *testing.T) {
			isolateAWSConfig(t)

			require.NotContains(t, logsOfACompositeChecksumGet(t, allowUnsigned), skipped)
		})
	}
}

func TestNewS3StoreNeedsARegion(t *testing.T) {
	isolateAWSConfig(t)

	_, err := NewS3Store(t.Context(), testBucket, "")

	require.ErrorContains(t, err, "no AWS region")
}

func TestNewS3StoreNeedsABucket(t *testing.T) {
	isolateAWSConfig(t)

	_, err := NewS3Store(t.Context(), "", "eu-central-1")

	require.Error(t, err)
}

func TestS3ReadStoreSignsWithCredentials(t *testing.T) {
	isolateAWSConfig(t)
	store, fake := newFakeS3ReadStore(t)
	fake.objects["k"] = memObject{data: []byte("v"), version: `"1"`, modified: time.Now()}

	body, _, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	require.NoError(t, body.Close())

	require.NoError(t, store.Unsigned())
	require.Equal(t, []bool{true}, fake.signed)
}

func TestS3ReadStoreWithoutCredentialsSendsUnsignedRequests(t *testing.T) {
	isolateAWSConfig(t)
	removeAWSCredentials(t)
	store, fake := newFakeS3ReadStore(t)
	fake.objects["k"] = memObject{data: []byte("v"), version: `"1"`, modified: time.Now()}

	body, _, err := store.Get(t.Context(), "k")
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())

	require.Equal(t, "v", string(data))
	require.Error(t, store.Unsigned())
	require.Equal(t, []bool{false}, fake.signed)
}

func TestS3ReadStoreReportsARefusedUnsignedRequest(t *testing.T) {
	isolateAWSConfig(t)
	removeAWSCredentials(t)
	store, fake := newFakeS3ReadStore(t)
	fake.deny[http.MethodGet] = true

	_, _, err := store.Get(t.Context(), "k")

	require.ErrorIs(t, err, ErrUnsignedDenied)
	require.ErrorContains(t, err, "AccessDenied")
	require.ErrorContains(t, err, store.Unsigned().Error())
}

func TestS3StoreDoesNotReportASignedRefusalAsUnsigned(t *testing.T) {
	store, fake := newFakeS3StoreWith(t)
	fake.deny[http.MethodGet] = true

	_, _, err := store.Get(t.Context(), "k")

	require.ErrorContains(t, err, "AccessDenied")
	require.NotErrorIs(t, err, ErrUnsignedDenied)
}

func TestS3StoreWithoutCredentialsSendsNothing(t *testing.T) {
	isolateAWSConfig(t)
	removeAWSCredentials(t)
	store, fake := startFakeS3(t, false)

	_, _, err := store.Get(t.Context(), "k")

	require.Error(t, err)
	require.NoError(t, store.Unsigned())
	require.Empty(t, fake.signed)
	_, err = store.CredentialSource(t.Context())
	require.Error(t, err)
}

func TestNewS3ReadStoreDoesNotFallBackWhenTheContextIsDone(t *testing.T) {
	isolateAWSConfig(t)
	removeAWSCredentials(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := NewS3ReadStore(ctx, testBucket, "eu-central-1")

	require.ErrorIs(t, err, context.Canceled)
}
