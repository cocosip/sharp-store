package aliyun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	store "github.com/cocosip/sharp-store"
)

const (
	Name                       = "aliyun"
	EndpointKey                = "endpoint"
	BucketKey                  = "bucket"
	AccessKeyIDKey             = "access_key_id"
	AccessKeySecretKey         = "access_key_secret"
	CreateBucketIfNotExistsKey = "create_bucket_if_not_exists"
)

type Backend struct{ clients sync.Map }

type clientKey struct {
	endpoint        string
	accessKeyID     string
	accessKeySecret string
}

func New() store.Backend      { return &Backend{} }
func (*Backend) Name() string { return Name }
func (*Backend) ConfigOptions() []store.ConfigOption {
	return []store.ConfigOption{
		{Name: EndpointKey, Type: "string", Required: true, Example: "https://oss-cn-hangzhou.aliyuncs.com", Description: "Alibaba OSS endpoint passed to the SDK."},
		{Name: BucketKey, Type: "string", Required: true},
		{Name: AccessKeyIDKey, Type: "string", Required: true, Sensitive: true},
		{Name: AccessKeySecretKey, Type: "string", Required: true, Sensitive: true},
		{Name: CreateBucketIfNotExistsKey, Type: "bool", Example: "false", Description: "Create the OSS bucket before saving when it does not exist."},
	}
}
func (*Backend) ValidateConfig(ctx context.Context, v map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, k := range []string{EndpointKey, BucketKey, AccessKeyIDKey, AccessKeySecretKey} {
		if v[k] == "" {
			return errors.New(k + " is required")
		}
	}
	if value := v[CreateBucketIfNotExistsKey]; value != "" {
		if _, err := strconv.ParseBool(value); err != nil {
			return fmt.Errorf("%s must be a boolean", CreateBucketIfNotExistsKey)
		}
	}
	return nil
}
func (b *Backend) Save(ctx context.Context, r store.SaveRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.Body == nil {
		return "", errors.New("file body is required")
	}
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return "", err
	}
	create, _ := strconv.ParseBool(r.Config.Values[CreateBucketIfNotExistsKey])
	if create {
		exists, err := bucket.Client.IsBucketExist(bucket.BucketName)
		if err != nil {
			return "", err
		}
		if !exists {
			if err := bucket.Client.CreateBucket(bucket.BucketName); err != nil && !isBucketExists(err) {
				return "", err
			}
		}
	}
	err = bucket.PutObject(r.Key, r.Body, oss.ForbidOverWrite(!r.Overwrite), oss.WithContext(ctx))
	var serviceError oss.ServiceError
	if !r.Overwrite && errors.As(err, &serviceError) && serviceError.Code == "FileAlreadyExists" {
		return "", fmt.Errorf("%w: %s", store.ErrFileExists, r.FileID)
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return r.FileID, nil
}
func (b *Backend) Delete(ctx context.Context, r store.FileRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return false, err
	}
	exists, err := bucket.IsObjectExist(r.Key, oss.WithContext(ctx))
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	err = bucket.DeleteObject(r.Key, oss.WithContext(ctx))
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}
func (b *Backend) Exists(ctx context.Context, r store.FileRequest) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return false, err
	}
	exists, err := bucket.IsObjectExist(r.Key, oss.WithContext(ctx))
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return exists, nil
}
func (b *Backend) Download(ctx context.Context, r store.DownloadRequest) (bool, error) {
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return false, err
	}
	if err = os.MkdirAll(filepath.Dir(r.Destination), 0o755); err != nil {
		return false, err
	}
	err = bucket.GetObjectToFile(r.Key, r.Destination, oss.WithContext(ctx))
	if isNotFound(err) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}
func (b *Backend) GetOrNil(ctx context.Context, r store.FileRequest) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return nil, err
	}
	reader, err := bucket.GetObject(r.Key, oss.WithContext(ctx))
	if isNotFound(err) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if reader != nil {
			_ = reader.Close()
		}
		return nil, err
	}
	return reader, nil
}
func (b *Backend) AccessURL(ctx context.Context, r store.AccessURLRequest) (string, error) {
	if r.CheckExists {
		ok, err := b.Exists(ctx, r.FileRequest)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", store.ErrFileNotFound
		}
	}
	bucket, err := b.bucket(ctx, r.Config.Values)
	if err != nil {
		return "", err
	}
	seconds := int64(3600)
	if r.ExpiresAt != nil {
		d := time.Until(*r.ExpiresAt)
		if d <= 0 {
			return "", errors.New("access URL expiry is in the past")
		}
		seconds = int64(d.Seconds())
	}
	return bucket.SignURL(r.Key, oss.HTTPGet, seconds)
}
func (b *Backend) bucket(ctx context.Context, v map[string]string) (*oss.Bucket, error) {
	if err := b.ValidateConfig(ctx, v); err != nil {
		return nil, err
	}
	key := clientKey{endpoint: v[EndpointKey], accessKeyID: v[AccessKeyIDKey], accessKeySecret: v[AccessKeySecretKey]}
	var client *oss.Client
	if x, ok := b.clients.Load(key); ok {
		client = x.(*oss.Client)
	} else {
		c, err := oss.New(v[EndpointKey], v[AccessKeyIDKey], v[AccessKeySecretKey])
		if err != nil {
			return nil, err
		}
		x, loaded := b.clients.LoadOrStore(key, c)
		if loaded {
			client = x.(*oss.Client)
		} else {
			client = c
		}
	}
	return client.Bucket(v[BucketKey])
}
func isNotFound(err error) bool {
	var e oss.ServiceError
	return errors.As(err, &e) && (e.Code == "NoSuchKey" || e.Code == "NoSuchObject" || e.StatusCode == 404)
}

func isBucketExists(err error) bool {
	var serviceError oss.ServiceError
	return errors.As(err, &serviceError) && (serviceError.Code == "BucketAlreadyExists" || serviceError.Code == "BucketAlreadyOwnedByYou")
}
