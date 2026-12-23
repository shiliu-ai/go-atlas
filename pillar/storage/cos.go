package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tencentyun/cos-go-sdk-v5"
)

// COSConfig holds Tencent Cloud COS configuration.
type COSConfig struct {
	BucketURL  string        `mapstructure:"bucket_url"`
	ServiceURL string        `mapstructure:"service_url"`
	SecretID   string        `mapstructure:"secret_id"`
	SecretKey  string        `mapstructure:"secret_key"`
	Timeout    time.Duration `mapstructure:"timeout"`
}

// COSStorage implements Storage using Tencent Cloud COS.
type COSStorage struct {
	client     *cos.Client
	httpClient *http.Client
	serviceURL *url.URL
	cfg        COSConfig
	bucketURL  *url.URL
}

// NewCOS creates a new Tencent Cloud COS storage client.
func NewCOS(cfg COSConfig) (*COSStorage, error) {
	bucketURL, err := url.Parse(cfg.BucketURL)
	if err != nil {
		return nil, fmt.Errorf("storage: parse cos bucket url: %w", err)
	}

	var serviceURL *url.URL
	if cfg.ServiceURL != "" {
		serviceURL, err = url.Parse(cfg.ServiceURL)
		if err != nil {
			return nil, fmt.Errorf("storage: parse cos service url: %w", err)
		}
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	dialTimeout := min(timeout, 10*time.Second)

	// Place timeouts on the transport (dial / TLS / response header) rather
	// than http.Client.Timeout so streaming large Get/Put transfers are not
	// aborted mid-body after 30s; callers still bound total time via ctx.
	baseTransport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
	}

	httpClient := &http.Client{
		Transport: &cos.AuthorizationTransport{
			SecretID:  cfg.SecretID,
			SecretKey: cfg.SecretKey,
			Transport: baseTransport,
		},
	}

	client := cos.NewClient(
		&cos.BaseURL{BucketURL: bucketURL, ServiceURL: serviceURL},
		httpClient,
	)

	return &COSStorage{
		client:     client,
		httpClient: httpClient,
		serviceURL: serviceURL,
		cfg:        cfg,
		bucketURL:  bucketURL,
	}, nil
}

func (c *COSStorage) Put(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error {
	opt := &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{
			ContentType:   contentType,
			ContentLength: size,
		},
	}
	_, err := c.client.Object.Put(ctx, key, reader, opt)
	return wrapCOSError(err)
}

func (c *COSStorage) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := c.client.Object.Get(ctx, key, nil)
	if err != nil {
		return nil, wrapCOSError(err)
	}
	return resp.Body, nil
}

func (c *COSStorage) Delete(ctx context.Context, key string) error {
	_, err := c.client.Object.Delete(ctx, key)
	return wrapCOSError(err)
}

func (c *COSStorage) Head(ctx context.Context, key string) (*ObjectInfo, error) {
	resp, err := c.client.Object.Head(ctx, key, nil)
	if err != nil {
		return nil, wrapCOSError(err)
	}
	info := &ObjectInfo{
		Key:         key,
		ContentType: resp.Header.Get("Content-Type"),
	}
	info.Size = resp.ContentLength
	if t, e := time.Parse(http.TimeFormat, resp.Header.Get("Last-Modified")); e == nil {
		info.LastModified = t
	}
	return info, nil
}

func (c *COSStorage) Exists(ctx context.Context, key string) (bool, error) {
	ok, err := c.client.Object.IsExist(ctx, key)
	if err != nil {
		return false, wrapCOSError(err)
	}
	return ok, nil
}

func (c *COSStorage) List(ctx context.Context, input *ListInput) (*ListOutput, error) {
	if input == nil {
		input = &ListInput{}
	}
	opt := &cos.BucketGetOptions{
		Prefix:    input.Prefix,
		Marker:    input.Marker,
		Delimiter: input.Delimiter,
	}
	if input.MaxKeys > 0 {
		opt.MaxKeys = input.MaxKeys
	}

	out, _, err := c.client.Bucket.Get(ctx, opt)
	if err != nil {
		return nil, wrapCOSError(err)
	}

	result := &ListOutput{
		IsTruncated: out.IsTruncated,
		NextMarker:  out.NextMarker,
	}
	for _, obj := range out.Contents {
		lm, _ := time.Parse(time.RFC3339, obj.LastModified)
		result.Objects = append(result.Objects, ObjectInfo{
			Key:          obj.Key,
			Size:         obj.Size,
			LastModified: lm,
		})
	}
	result.CommonPrefixes = out.CommonPrefixes
	return result, nil
}

func (c *COSStorage) Copy(ctx context.Context, srcKey, dstKey string) error {
	source := fmt.Sprintf("%s/%s", c.bucketURL.Host, srcKey)
	_, _, err := c.client.Object.Copy(ctx, dstKey, source, nil)
	return wrapCOSError(err)
}

func (c *COSStorage) SignURL(ctx context.Context, key string, expire time.Duration) (string, error) {
	presignedURL, err := c.client.Object.GetPresignedURL(ctx, http.MethodGet, key, c.cfg.SecretID, c.cfg.SecretKey, expire, nil)
	if err != nil {
		return "", wrapCOSError(err)
	}
	return presignedURL.String(), nil
}

func (c *COSStorage) SignPutURL(ctx context.Context, key string, contentType string, expire time.Duration) (string, error) {
	opt := &cos.PresignedURLOptions{}
	if contentType != "" {
		opt.Header = &http.Header{}
		opt.Header.Set("Content-Type", contentType)
	}
	presignedURL, err := c.client.Object.GetPresignedURL(ctx, http.MethodPut, key, c.cfg.SecretID, c.cfg.SecretKey, expire, opt)
	if err != nil {
		return "", wrapCOSError(err)
	}
	return presignedURL.String(), nil
}

// WithBucket returns a new COSStorage bound to bucket while reusing the
// existing http.Client and connection pool. bucket may be either a bucket name
// (rewriting "<old>-<appid>.cos.<region>..." to "<bucket>-<appid>.cos.<region>...")
// or a full URL ("https://...").
func (c *COSStorage) WithBucket(bucket string) Storage {
	var newURL *url.URL
	if strings.Contains(bucket, "://") {
		if parsed, err := url.Parse(bucket); err == nil && parsed.Host != "" {
			newURL = parsed
		}
	}
	if newURL == nil {
		cloned := *c.bucketURL
		host := c.bucketURL.Host
		if parts := strings.SplitN(host, ".cos.", 2); len(parts) == 2 {
			bucketAppID := parts[0]
			if idx := strings.LastIndex(bucketAppID, "-"); idx >= 0 {
				appID := bucketAppID[idx+1:]
				cloned.Host = fmt.Sprintf("%s-%s.cos.%s", bucket, appID, parts[1])
			} else {
				cloned.Host = fmt.Sprintf("%s.cos.%s", bucket, parts[1])
			}
		} else if dot := strings.IndexByte(host, '.'); dot >= 0 {
			cloned.Host = bucket + host[dot:]
		} else {
			cloned.Host = bucket
		}
		newURL = &cloned
	}

	newCfg := c.cfg
	newCfg.BucketURL = newURL.String()
	return &COSStorage{
		client:     cos.NewClient(&cos.BaseURL{BucketURL: newURL, ServiceURL: c.serviceURL}, c.httpClient),
		httpClient: c.httpClient,
		serviceURL: c.serviceURL,
		cfg:        newCfg,
		bucketURL:  newURL,
	}
}

func (c *COSStorage) Ping(ctx context.Context) error {
	_, err := c.client.Bucket.Head(ctx)
	return wrapCOSError(err)
}

func wrapCOSError(err error) error {
	if err == nil {
		return nil
	}
	var cosErr *cos.ErrorResponse
	if errors.As(err, &cosErr) {
		switch cosErr.Code {
		case "NoSuchKey", "NoSuchBucket":
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		case "AccessDenied":
			return fmt.Errorf("%w: %w", ErrAccessDenied, err)
		}
		if cosErr.Response != nil {
			switch cosErr.Response.StatusCode {
			case http.StatusNotFound:
				return fmt.Errorf("%w: %w", ErrNotFound, err)
			case http.StatusForbidden:
				return fmt.Errorf("%w: %w", ErrAccessDenied, err)
			}
		}
	}
	return err
}
