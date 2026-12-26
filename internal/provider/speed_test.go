package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// TestSpeedLive mierzy wysyłanie: JC_SPEED=1 JC_LIVE=1 go test -run Speed -v
func TestSpeedLive(t *testing.T) {
	if os.Getenv("JC_SPEED") == "" {
		t.Skip("pomiar: JC_SPEED=1")
	}
	e := env(t)
	fj := map[string]string{"token": e["FILEJUMP_API_TOKEN"], "webdav_user": e["FILEJUMP_WEBDAV_USER"], "webdav_token": e["FILEJUMP_WEBDAV_TOKEN"]}
	for _, c := range []struct {
		typ, m string
		n      int
		mb     int
	}{{"s3", "", 4, 16}, {"filejump", "api", 1, 4}, {"filejump", "webdav", 1, 4}, {"filejump", "webdav", 8, 4}} {
		t.Run(fmt.Sprintf("%s-%s-%dx%dMB", c.typ, c.m, c.n, c.mb), func(t *testing.T) {
			var d Driver
			var err error
			if c.typ == "s3" {
				d, err = New("s3", "x", "test", map[string]string{"endpoint": e["S3_ENDPOINT"], "bucket": e["S3_BUCKET"], "region": e["S3_REGION"]}, map[string]string{"access_key": e["S3_ACCESS_KEY"], "secret_key": e["S3_SECRET_KEY"]})
			} else {
				d, err = New("filejump", "x", e["FILEJUMP_TEST_FOLDER"]+"/speed", map[string]string{"method_put": c.m}, fj)
			}
			if err != nil {
				t.Fatal(err)
			}
			b := make([]byte, c.mb<<20)
			rand.Read(b)
			ctx, stop := context.WithTimeout(context.Background(), 40*time.Second)
			defer stop()
			d.Put(ctx, "speed/x", 1, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b[:1])), nil })
			defer d.Delete(context.Background(), "speed/x", "")
			start := time.Now()
			var wg sync.WaitGroup
			for i := range c.n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					n := fmt.Sprintf("speed/%d", i)
					if _, err := d.Put(ctx, n, int64(len(b)), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			t.Logf("%.2f MiB/s", float64(c.n*c.mb)/time.Since(start).Seconds())
			for i := range c.n {
				d.Delete(context.Background(), fmt.Sprintf("speed/%d", i), "")
			}
		})
	}
}
