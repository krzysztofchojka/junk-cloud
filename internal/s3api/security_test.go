package s3api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"junkcloud/internal/store"
)

func TestPresignedAndQuota(t *testing.T) {
	h, client := setup(t)
	st := h.Config.Handler.(*Server).E.S
	ctx := context.Background()
	m := client(store.S3Key{Buckets: []string{"*"}, Read: true, Write: true})
	put := func(k, body, ct string) error {
		_, err := m.PutObject(ctx, "jeden", k, strings.NewReader(body), int64(len(body)), minio.PutObjectOptions{ContentType: ct})
		return err
	}
	if err := put("tajny", "sekret", "text/html"); err != nil {
		t.Fatal(err)
	}
	do := func(method, u string, hd map[string]string) (int, http.Header) {
		r, _ := http.NewRequest(method, u, strings.NewReader("x"))
		for k, v := range hd {
			r.Header.Set(k, v)
		}
		w, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, w.Body)
		w.Body.Close()
		return w.StatusCode, w.Header
	}
	// Link do wysłania jednego pliku nie może skopiować innego.
	up, err := m.PresignedPutObject(ctx, "jeden", "moj", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := do("PUT", up.String(), map[string]string{"X-Amz-Copy-Source": "/jeden/tajny"}); c != 403 {
		t.Fatal("link pozwolił skopiować cudzy plik:", c)
	}
	if c, _ := do("PUT", up.String(), nil); c != 200 {
		t.Fatal("zwykłe użycie linku:", c)
	}
	get, _ := m.PresignedGetObject(ctx, "jeden", "tajny", time.Minute, nil)
	if c, hd := do("GET", get.String(), nil); c != 200 || hd.Get("Content-Security-Policy") != "sandbox" || hd.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("HTML z bucketu bez piaskownicy:", c, hd)
	}
	var b store.Bucket
	st.Get(store.KBucket, "jeden", &b)
	b.Quota = 100
	st.Put(store.Write{Kind: store.KBucket, Key: "jeden", Doc: b})
	big := strings.Repeat("x", 90)
	if err := put("duzy", big, ""); err != nil {
		t.Fatal(err)
	}
	if err := put("duzy", big, ""); err != nil {
		t.Fatal("zastąpienie pliku nie zajmuje nowego miejsca:", err)
	}
	if err := put("drugi", big, ""); code(err) != "QuotaExceeded" {
		t.Fatal("jeden plik przekroczył limit:", err)
	}
	none := client(store.S3Key{Buckets: []string{"*"}, Delete: true})
	if _, err := (&minio.Core{Client: none}).ListMultipartUploads(ctx, "jeden", "", "", "", "", 10); code(err) != "AccessDenied" {
		t.Fatal(err)
	}
}
