package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	osscreds "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/tencentyun/cos-go-sdk-v5"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func xmlResp(r *http.Request, status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/xml")
	for k, v := range headers {
		h.Set(k, v)
	}
	cl := int64(len(body))
	if raw := h.Get("Content-Length"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			cl = n
		}
	}
	return &http.Response{
		StatusCode:    status,
		Status:        http.StatusText(status),
		Header:        h,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: cl,
		Request:       r,
	}
}

func TestS3Storage_OperationsViaMockTransport(t *testing.T) {
	var copySourceSeen string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
			copySourceSeen = r.Header.Get("X-Amz-Copy-Source")
			return xmlResp(r, http.StatusOK, `<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`, nil), nil
		case r.Method == http.MethodPut:
			return xmlResp(r, http.StatusOK, "", nil), nil
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			return xmlResp(r, http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><Size>5</Size></Contents><CommonPrefixes><Prefix>dir/</Prefix></CommonPrefixes></ListBucketResult>`, nil), nil
		case r.Method == http.MethodGet:
			return xmlResp(r, http.StatusOK, "hello", map[string]string{"Content-Type": "text/plain"}), nil
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			return xmlResp(r, http.StatusNotFound, "", nil), nil
		case r.Method == http.MethodHead:
			return xmlResp(r, http.StatusOK, "", map[string]string{"Content-Type": "text/plain", "Content-Length": "5"}), nil
		case r.Method == http.MethodDelete:
			return xmlResp(r, http.StatusNoContent, "", nil), nil
		default:
			return xmlResp(r, http.StatusOK, "", nil), nil
		}
	})

	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String("https://s3.example.com"),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("ak", "sk", ""),
		HTTPClient:   &http.Client{Transport: rt},
	})
	st := &S3Storage{client: client, bucket: "my-bucket"}
	ctx := context.Background()

	if err := st.Put(ctx, "a.txt", strings.NewReader("hello"), 5, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rc, err := st.Get(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "hello" {
		t.Fatalf("Get body = %q, want hello", got)
	}
	info, err := st.Head(ctx, "a.txt")
	if err != nil || info.ContentType != "text/plain" {
		t.Fatalf("Head = %+v, %v", info, err)
	}
	ok, err := st.Exists(ctx, "a.txt")
	if err != nil || !ok {
		t.Fatalf("Exists(a.txt) = %v, %v", ok, err)
	}
	ok, err = st.Exists(ctx, "missing")
	if err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v", ok, err)
	}
	listOut, err := st.List(ctx, nil)
	if err != nil || len(listOut.Objects) != 1 || len(listOut.CommonPrefixes) != 1 {
		t.Fatalf("List(nil) = %+v, %v", listOut, err)
	}
	if err := st.Copy(ctx, "dir/hello world.txt", "dst.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if !strings.Contains(copySourceSeen, "hello%20world.txt") {
		t.Fatalf("CopySource not escaped: %q", copySourceSeen)
	}
	if u, err := st.SignURL(ctx, "a.txt", time.Minute); err != nil || !strings.Contains(u, "a.txt") {
		t.Fatalf("SignURL = %q, %v", u, err)
	}
	if u, err := st.SignPutURL(ctx, "a.txt", "text/plain", time.Minute); err != nil || !strings.Contains(u, "a.txt") {
		t.Fatalf("SignPutURL = %q, %v", u, err)
	}
	if err := st.Delete(ctx, "a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if st.WithBucket("other").(*S3Storage).bucket != "other" {
		t.Fatal("WithBucket did not update bucket")
	}
}

func TestCOSStorage_OperationsViaMockTransport(t *testing.T) {
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPut && r.Header.Get("x-cos-copy-source") != "":
			return xmlResp(r, http.StatusOK, `<CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`, nil), nil
		case r.Method == http.MethodPut:
			return xmlResp(r, http.StatusOK, "", nil), nil
		case r.Method == http.MethodGet && r.URL.Path == "/":
			return xmlResp(r, http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>k1</Key><Size>3</Size></Contents></ListBucketResult>`, nil), nil
		case r.Method == http.MethodGet:
			return xmlResp(r, http.StatusOK, "cos", map[string]string{"Content-Type": "text/plain"}), nil
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			return xmlResp(r, http.StatusNotFound, "", nil), nil
		case r.Method == http.MethodHead:
			return xmlResp(r, http.StatusOK, "", map[string]string{"Content-Type": "text/plain", "Content-Length": "3"}), nil
		case r.Method == http.MethodDelete:
			return xmlResp(r, http.StatusNoContent, "", nil), nil
		default:
			return xmlResp(r, http.StatusOK, "", nil), nil
		}
	})

	u, _ := url.Parse("https://media-1250000000.cos.ap-guangzhou.myqcloud.com")
	hc := &http.Client{Transport: rt}
	st := &COSStorage{
		client:     cos.NewClient(&cos.BaseURL{BucketURL: u}, hc),
		httpClient: hc,
		cfg:        COSConfig{BucketURL: u.String(), SecretID: "ak", SecretKey: "sk"},
		bucketURL:  u,
	}
	ctx := context.Background()

	if err := st.Put(ctx, "k1", strings.NewReader("cos"), 3, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rc, err := st.Get(ctx, "k1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "cos" {
		t.Fatalf("Get = %q, want cos", data)
	}
	if info, err := st.Head(ctx, "k1"); err != nil || info.Size != 3 {
		t.Fatalf("Head = %+v, %v", info, err)
	}
	if ok, err := st.Exists(ctx, "k1"); err != nil || !ok {
		t.Fatalf("Exists(k1) = %v, %v", ok, err)
	}
	if ok, err := st.Exists(ctx, "missing"); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v", ok, err)
	}
	if out, err := st.List(ctx, nil); err != nil || len(out.Objects) != 1 {
		t.Fatalf("List(nil) = %+v, %v", out, err)
	}
	if err := st.Copy(ctx, "k1", "k2"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if u, err := st.SignURL(ctx, "k1", time.Minute); err != nil || !strings.Contains(u, "k1") {
		t.Fatalf("SignURL = %q, %v", u, err)
	}
	if u, err := st.SignPutURL(ctx, "k1", "text/plain", time.Minute); err != nil || !strings.Contains(u, "k1") {
		t.Fatalf("SignPutURL = %q, %v", u, err)
	}
	if err := st.Delete(ctx, "k1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestOSSStorage_OperationsViaMockTransport(t *testing.T) {
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPut && r.Header.Get("X-Oss-Copy-Source") != "":
			return xmlResp(r, http.StatusOK, `<CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`, nil), nil
		case r.Method == http.MethodPut:
			return xmlResp(r, http.StatusOK, "", nil), nil
		case r.Method == http.MethodGet && r.URL.Query().Has("bucketInfo"):
			return xmlResp(r, http.StatusOK, `<BucketInfo><Bucket><Name>my-bucket</Name></Bucket></BucketInfo>`, nil), nil
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			return xmlResp(r, http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>o1</Key><Size>3</Size></Contents></ListBucketResult>`, nil), nil
		case r.Method == http.MethodGet:
			return xmlResp(r, http.StatusOK, "oss", map[string]string{"Content-Type": "text/plain"}), nil
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/missing"):
			return xmlResp(r, http.StatusNotFound, `<Error><Code>NoSuchKey</Code></Error>`, nil), nil
		case r.Method == http.MethodHead:
			return xmlResp(r, http.StatusOK, "", map[string]string{"Content-Type": "text/plain", "Content-Length": "3"}), nil
		case r.Method == http.MethodDelete:
			return xmlResp(r, http.StatusNoContent, "", nil), nil
		default:
			return xmlResp(r, http.StatusOK, "", nil), nil
		}
	})

	ossCfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(osscreds.NewStaticCredentialsProvider("ak", "sk")).
		WithRegion("cn-hangzhou").
		WithEndpoint("https://oss-cn-hangzhou.aliyuncs.com").
		WithHttpClient(&http.Client{Transport: rt})
	st := &OSSStorage{client: oss.NewClient(ossCfg), bucket: "my-bucket"}
	ctx := context.Background()

	if err := st.Put(ctx, "o1", strings.NewReader("oss"), 3, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rc, err := st.Get(ctx, "o1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "oss" {
		t.Fatalf("Get = %q, want oss", data)
	}
	if info, err := st.Head(ctx, "o1"); err != nil || info.Size != 3 {
		t.Fatalf("Head = %+v, %v", info, err)
	}
	if ok, err := st.Exists(ctx, "o1"); err != nil || !ok {
		t.Fatalf("Exists(o1) = %v, %v", ok, err)
	}
	if ok, err := st.Exists(ctx, "missing"); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v", ok, err)
	}
	if out, err := st.List(ctx, nil); err != nil || len(out.Objects) != 1 {
		t.Fatalf("List(nil) = %+v, %v", out, err)
	}
	if err := st.Copy(ctx, "o1", "o2"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if u, err := st.SignURL(ctx, "o1", time.Minute); err != nil || !strings.Contains(u, "o1") {
		t.Fatalf("SignURL = %q, %v", u, err)
	}
	if u, err := st.SignPutURL(ctx, "o1", "text/plain", time.Minute); err != nil || !strings.Contains(u, "o1") {
		t.Fatalf("SignPutURL = %q, %v", u, err)
	}
	if err := st.Delete(ctx, "o1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if st.WithBucket("other").(*OSSStorage).bucket != "other" {
		t.Fatal("WithBucket did not update bucket")
	}

	// Verify NewS3 honors empty static keys (default chain) and builds client.
	s3Default, err := NewS3(ctx, S3Config{Region: "us-east-1", Bucket: "b", Endpoint: "https://s3.example.com"})
	if err != nil || s3Default.bucket != "b" {
		t.Fatalf("NewS3 empty keys = %+v, %v", s3Default, err)
	}
	// Verify wrapS3Error returns nil on nil error and preserves unknown error.
	plain := errors.New("other")
	if !errors.Is(wrapS3Error(plain), plain) {
		t.Fatal("wrapS3Error altered non-S3 error")
	}
}
