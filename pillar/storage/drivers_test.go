package storage

import (
	"errors"
	"net/http"
	"testing"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/tencentyun/cos-go-sdk-v5"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos"
)

func TestEscapeS3CopySource(t *testing.T) {
	got := escapeS3CopySource("my-bucket", "dir/hello world+1#2?3/文件.pdf")
	want := "my-bucket/dir/hello%20world+1%232%3F3/%E6%96%87%E4%BB%B6.pdf"
	if got != want {
		t.Fatalf("escapeS3CopySource = %q, want %q", got, want)
	}
}

func TestWrapS3Error_MapsNotFoundAndAccessDeniedWithUnwrap(t *testing.T) {
	nf := &types.NoSuchKey{}
	err := wrapS3Error(nf)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("NoSuchKey should match ErrNotFound, got %v", err)
	}
	var gotNF *types.NoSuchKey
	if !errors.As(err, &gotNF) {
		t.Fatal("wrapped error must preserve underlying *types.NoSuchKey via errors.As")
	}

	ad := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	err = wrapS3Error(ad)
	if !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("AccessDenied should match ErrAccessDenied, got %v", err)
	}

	http403 := &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
			Err:      errors.New("forbidden"),
		},
	}
	if err := wrapS3Error(http403); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("HTTP 403 ResponseError should match ErrAccessDenied, got %v", err)
	}
}

func TestWrapCOSError_TypedOnlyNoStringFalsePositives(t *testing.T) {
	// Plain network error containing "404" in request ID must NOT be misclassified.
	plain := errors.New("dial timeout req-404123")
	if got := wrapCOSError(plain); errors.Is(got, ErrNotFound) {
		t.Fatalf("plain error containing 404 was misclassified as ErrNotFound: %v", got)
	}

	cosNF := &cos.ErrorResponse{Code: "NoSuchKey", Response: &http.Response{StatusCode: http.StatusNotFound}}
	wrappedNF := wrapCOSError(cosNF)
	if !errors.Is(wrappedNF, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", wrappedNF)
	}
	var gotCOS *cos.ErrorResponse
	if !errors.As(wrappedNF, &gotCOS) {
		t.Fatal("wrapped COS error must preserve *cos.ErrorResponse via errors.As")
	}

	cosAD := &cos.ErrorResponse{Code: "AccessDenied", Response: &http.Response{StatusCode: http.StatusForbidden}}
	if err := wrapCOSError(cosAD); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied, got %v", err)
	}
}

func TestWrapOSSError_TypedOnlyAndUnwrap(t *testing.T) {
	plain := errors.New("network error StatusCode=404 in debug text")
	if got := wrapOSSError(plain); errors.Is(got, ErrNotFound) {
		t.Fatalf("plain error was misclassified as ErrNotFound: %v", got)
	}

	ossNF := &oss.ServiceError{Code: "NoSuchKey", StatusCode: http.StatusNotFound}
	wrapped := wrapOSSError(ossNF)
	if !errors.Is(wrapped, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", wrapped)
	}
	var gotOSS *oss.ServiceError
	if !errors.As(wrapped, &gotOSS) {
		t.Fatal("wrapped OSS error must preserve *oss.ServiceError via errors.As")
	}

	ossAD := &oss.ServiceError{Code: "AccessDenied", StatusCode: http.StatusForbidden}
	if err := wrapOSSError(ossAD); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied, got %v", err)
	}
}

func TestWrapTOSError_PreservesUnderlyingError(t *testing.T) {
	orig := &tos.TosServerError{Code: "NoSuchKey", TosError: tos.TosError{Message: "missing"}}
	wrapped := wrapTOSError(orig)
	if !errors.Is(wrapped, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", wrapped)
	}
	var gotTOS *tos.TosServerError
	if !errors.As(wrapped, &gotTOS) {
		t.Fatal("wrapped TOS error must preserve *tos.TosServerError via errors.As")
	}
}

func TestCOSStorage_WithBucketReusesClientAndHandlesCustomDomain(t *testing.T) {
	s, err := NewCOS(COSConfig{
		BucketURL: "https://media-1250000000.cos.ap-guangzhou.myqcloud.com",
		SecretID:  "id",
		SecretKey: "key",
	})
	if err != nil {
		t.Fatalf("NewCOS: %v", err)
	}
	if s.httpClient.Timeout != 0 {
		t.Fatalf("http.Client.Timeout must be 0 so streaming transfers are not aborted mid-body, got %v", s.httpClient.Timeout)
	}

	other := s.WithBucket("archive").(*COSStorage)
	if other.httpClient != s.httpClient {
		t.Fatal("WithBucket must reuse existing http.Client connection pool")
	}
	if other.bucketURL.Host != "archive-1250000000.cos.ap-guangzhou.myqcloud.com" {
		t.Fatalf("unexpected rewritten host: %q", other.bucketURL.Host)
	}

	// Custom domain must not panic.
	custom, err := NewCOS(COSConfig{
		BucketURL: "https://cdn.example.com",
		SecretID:  "id",
		SecretKey: "key",
	})
	if err != nil {
		t.Fatalf("NewCOS custom: %v", err)
	}
	customOther := custom.WithBucket("static").(*COSStorage)
	if customOther.bucketURL.Host != "static.example.com" {
		t.Fatalf("custom domain host = %q, want static.example.com", customOther.bucketURL.Host)
	}
}
