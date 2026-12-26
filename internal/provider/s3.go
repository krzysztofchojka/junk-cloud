package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type s3drv struct {
	c            *minio.Client
	bucket, root string
}

func newS3(root string, p, sec map[string]string) (Driver, error) {
	ep := p["endpoint"]
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || p["bucket"] == "" {
		return nil, errors.New("S3 wymaga adresu i bucketu")
	}
	look := minio.BucketLookupPath
	if p["path_style"] == "false" {
		look = minio.BucketLookupDNS
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(sec["access_key"], sec["secret_key"], ""),
		Secure: u.Scheme == "https", Region: p["region"], BucketLookup: look, MaxRetries: 2,
	})
	if err != nil {
		return nil, err
	}
	return &s3drv{c, p["bucket"], root}, nil
}

func (s *s3drv) key(b string) string { return strings.TrimPrefix(path.Join(s.root, b), "/") }

func s3err(err error) error {
	if err == nil {
		return nil
	}
	if r := minio.ToErrorResponse(err); r.Code == "NoSuchKey" || (r.StatusCode == http.StatusNotFound && r.Code != "NoSuchBucket") {
		return ErrNotExist
	}
	return err
}

func (s *s3drv) Put(ctx context.Context, blob string, size int64, body Body) (string, error) {
	r, err := body()
	if err != nil {
		return "", err
	}
	defer r.Close()
	_, err = s.c.PutObject(ctx, s.bucket, s.key(blob), r, size, minio.PutObjectOptions{ContentType: "application/octet-stream", DisableMultipart: size < 1<<30})
	return "", err
}

func (s *s3drv) Get(ctx context.Context, blob, _ string, off, n int64) (io.ReadCloser, error) {
	o := minio.GetObjectOptions{}
	if n > 0 {
		if err := o.SetRange(off, off+n-1); err != nil {
			return nil, err
		}
	}
	core := minio.Core{Client: s.c}
	r, _, _, err := core.GetObject(ctx, s.bucket, s.key(blob), o)
	return r, s3err(err)
}

func (s *s3drv) Delete(ctx context.Context, blob, _ string) error {
	return s3err(s.c.RemoveObject(ctx, s.bucket, s.key(blob), minio.RemoveObjectOptions{}))
}

func (s *s3drv) List(ctx context.Context, dir string) ([]string, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	pre := s.key(dir) + "/"
	var o []string
	for i := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: pre}) {
		if i.Err != nil {
			return nil, i.Err
		}
		if n := strings.TrimPrefix(i.Key, pre); n != "" && !strings.Contains(n, "/") {
			o = append(o, n)
		}
	}
	return o, nil
}

func (s *s3drv) Ping(ctx context.Context) (Usage, error) {
	core := minio.Core{Client: s.c}
	_, err := core.ListObjectsV2(s.bucket, s.key("ping")+"/", "", "", "", 1)
	return Usage{}, err
}
