package media

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"time"
)

var (
	// ErrPrecondition marks a failed object precondition.
	ErrPrecondition = errors.New("media: precondition failed")

	// ErrUnavailable marks a store that could not be reached or answered 5xx;
	// HTTP handlers answer 503.
	ErrUnavailable = errors.New("media: store unavailable")
)

// Object is object metadata. For a ranged Get, Size is the body length and
// ContentRange is set.
type Object struct {
	Key            string
	Size           int64
	ETag           string
	ContentType    string
	CacheControl   string
	ContentRange   string
	LastModified   time.Time
	ChecksumSHA256 []byte            // set when the backend stored a full-object SHA-256
	Metadata       map[string]string // user metadata (x-amz-meta-*), lower-case keys; Head and Get
}

// PutOptions are conditions and headers for Put. IfNoneMatch "*" creates only.
type PutOptions struct {
	ContentType    string
	CacheControl   string
	ChecksumSHA256 []byte
	IfMatch        string
	IfNoneMatch    string
	Metadata       map[string]string
}

// GetOptions: IfNoneMatch returns ErrNotModified on a match; Range is an HTTP Range value.
type GetOptions struct {
	IfNoneMatch string
	Range       string
}

// CopyOptions: IfMatch copies only while the source's ETag is this one
// (ErrPreconditionFailed otherwise); ContentType replaces the source's.
type CopyOptions struct {
	IfMatch     string
	ContentType string
	// Metadata merges trusted operation receipts into the copied object's
	// existing metadata as part of the server-side copy itself.
	Metadata map[string]string
}

// PresignedRequest is a request a browser sends as is, with exactly Header.
type PresignedRequest struct {
	Method  string
	URL     string
	Header  http.Header
	Expires time.Time
}

// PresignPut binds a direct upload to its exact type, length and SHA-256.
type PresignPut struct {
	ContentType string
	Size        int64
	SHA256      []byte
	TTL         time.Duration
}

// Part is one uploaded multipart part.
type Part struct {
	Number int32
	Size   int64
	ETag   string
	SHA256 []byte
}

// Capabilities are backend features the library depends on, established by Probe.
type Capabilities struct {
	ConditionalPut bool // If-Match / If-None-Match on PUT
	ChecksumSHA256 bool // x-amz-checksum-sha256 enforced on PUT
	// NeverVersioned: the bucket never had versioning, so a conditional PUT
	// compares atomically with its write (Ceph RGW guards only such buckets).
	NeverVersioned bool
}

// Store is the bucket. Item builds keys and enforces ownership. A backend may
// recognize canonical temporary keys solely to apply storage expiry policy.
type Store interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) (Object, error)
	Get(ctx context.Context, key string, opts GetOptions) (io.ReadCloser, Object, error)
	Head(ctx context.Context, key string) (Object, error)
	// Delete makes one attempt. After nil or ErrNotFound, no DELETE of key
	// may still be running, behind a proxy either.
	Delete(ctx context.Context, key string) error
	// DeleteIfMatch deletes the object with this ETag, returning ErrPrecondition
	// if the object is missing or has a different ETag.
	DeleteIfMatch(ctx context.Context, key, etag string) error
	List(ctx context.Context, prefix string) iter.Seq2[Object, error]
	// Folders lists the common prefixes ending in "/" directly under prefix.
	Folders(ctx context.Context, prefix string) iter.Seq2[string, error]
	// Copy copies src to dst server-side, keeping its content type (unless
	// o.ContentType), cache control and metadata; objects past the backend's single-copy limit
	// (5 GiB on S3) copy in parts. The returned Object has dst's size.
	Copy(ctx context.Context, src, dst string, o CopyOptions) (Object, error)

	PresignPut(ctx context.Context, key string, p PresignPut) (PresignedRequest, error)
	// PresignGet is for a worker reading an original over HTTP ranges. Its URL
	// uses the store's internal endpoint and must not be returned to browsers.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error)
	CreateMultipart(ctx context.Context, key, contentType string) (uploadID string, err error)
	PresignPart(ctx context.Context, key, uploadID string, number int32, size int64, sha256 []byte, ttl time.Duration) (PresignedRequest, error)
	// PutPart uploads one part from the server, bound to its length and SHA-256.
	PutPart(ctx context.Context, key, uploadID string, number int32, body io.Reader, size int64, sha256 []byte) (Part, error)
	ListParts(ctx context.Context, key, uploadID string) ([]Part, error)
	CompleteMultipart(ctx context.Context, key, uploadID string, parts []Part) (Object, error)
	AbortMultipart(ctx context.Context, key, uploadID string) error

	// Versioning is the bucket's versioning status: "" when it was never
	// enabled, else "Enabled" or "Suspended".
	Versioning(ctx context.Context) (string, error)
	// Bucket is the bucket's name, which item tokens are bound to.
	Bucket() string

	// Capabilities are the backend's, probed on first use when not given; an
	// error (ErrUnavailable) means they are not known yet.
	Capabilities(ctx context.Context) (Capabilities, error)
	// Check reports whether the backend answers, establishing Capabilities
	// while they are unknown.
	Check(ctx context.Context) error
}
