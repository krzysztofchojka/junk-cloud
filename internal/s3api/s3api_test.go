package s3api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

func setup(t *testing.T) (*httptest.Server, func(store.S3Key) *minio.Client) {
	dir := t.TempDir()
	key := crypt.Random(32)
	s, err := store.Open(filepath.Join(dir, "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := engine.OpenCache(filepath.Join(dir, "c"), 200<<20)
	e := engine.New(s, c, key)
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	e.Start(ctx)
	os.Mkdir(filepath.Join(dir, "d"), 0o700)
	provider.InitLocal("p", filepath.Join(dir, "d"), "")
	s.Put(store.Write{Kind: store.KProvider, Key: "p", Doc: store.Provider{ID: "p", Name: "p", Type: "local", Node: "n", Params: map[string]string{"path": filepath.Join(dir, "d"), "reserve": "1"}}})
	for _, b := range []string{"jeden", "dwa"} {
		s.Put(store.Write{Kind: store.KBucket, Key: b, Doc: store.Bucket{Name: b, Encrypt: true, Key: crypt.SealBox(key, crypt.Random(32), "bucket/"+b),
			Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 1 << 20, ReadAhead: 3}})
	}
	h := httptest.NewServer(New(e, key, filepath.Join(dir, "min")))
	t.Cleanup(func() { h.Close(); stop(); e.Wait(); s.Close() })
	return h, func(k store.S3Key) *minio.Client {
		k.ID = "JC" + crypt.ID()[:18]
		k.Secret = e.Seal("tajne"+k.ID, SecretAAD(k.ID))
		s.Put(store.Write{Kind: store.KS3Key, Key: k.ID, Doc: k})
		u, _ := url.Parse(h.URL)
		m, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(k.ID, "tajne"+k.ID, ""), Region: "us-east-1", BucketLookup: minio.BucketLookupPath, MaxRetries: 1})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
}

func code(err error) string { return minio.ToErrorResponse(err).Code }

func TestClient(t *testing.T) {
	h, client := setup(t)
	ctx := context.Background()
	m := client(store.S3Key{Buckets: []string{"*"}, Read: true, Write: true, Delete: true})
	put := func(b, k string, d []byte, o minio.PutObjectOptions) {
		t.Helper()
		if _, err := m.PutObject(ctx, b, k, bytes.NewReader(d), int64(len(d)), o); err != nil {
			t.Fatal(k, err)
		}
	}
	get := func(b, k string, o minio.GetObjectOptions) []byte {
		t.Helper()
		r, err := m.GetObject(ctx, b, k, o)
		if err != nil {
			t.Fatal(err)
		}
		d, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(k, err)
		}
		return d
	}
	small, big := crypt.Random(100_000), crypt.Random(18<<20+7)
	weird := "zażółć gęślą/jaźń +&=%?#~'\"<x>.ts"
	put("jeden", weird, small, minio.PutObjectOptions{ContentType: "video/mp2t", UserMetadata: map[string]string{"Autor": "protogen"}})
	put("jeden", "pusty", nil, minio.PutObjectOptions{})
	put("jeden", "duzy", big, minio.PutObjectOptions{PartSize: 5 << 20, NumThreads: 3})
	if !bytes.Equal(get("jeden", weird, minio.GetObjectOptions{}), small) || !bytes.Equal(get("jeden", "duzy", minio.GetObjectOptions{}), big) || len(get("jeden", "pusty", minio.GetObjectOptions{})) != 0 {
		t.Fatal("treść")
	}
	st, err := m.StatObject(ctx, "jeden", weird, minio.StatObjectOptions{})
	if err != nil || st.ContentType != "video/mp2t" || st.UserMetadata["Autor"] != "protogen" {
		t.Fatal(st, err)
	}
	if st, _ = m.StatObject(ctx, "jeden", "duzy", minio.StatObjectOptions{}); !strings.HasSuffix(st.ETag, "-4") {
		t.Fatal("etag multipart", st.ETag)
	}
	o := minio.GetObjectOptions{}
	o.SetRange(7<<20-3, 9<<20)
	if !bytes.Equal(get("jeden", "duzy", o), big[7<<20-3:9<<20+1]) {
		t.Fatal("zakres")
	}

	// kopie: w buckecie (bez danych) i między bucketami (przeszyfrowanie)
	for _, b := range []string{"jeden", "dwa"} {
		if _, err := m.CopyObject(ctx, minio.CopyDestOptions{Bucket: b, Object: "kopia"}, minio.CopySrcOptions{Bucket: "jeden", Object: weird}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(get(b, "kopia", minio.GetObjectOptions{}), small) {
			t.Fatal("kopia", b)
		}
	}

	// listowanie ze stronicowaniem i folderami
	for _, k := range []string{"f/a/1", "f/a/2", "f/b", "f/c/1", "f/d", "f0"} {
		put("dwa", k, []byte("x"), minio.PutObjectOptions{})
	}
	for _, v1 := range []bool{false, true} {
		for _, n := range []int{1, 2, 1000} {
			var got []string
			for x := range m.ListObjects(ctx, "dwa", minio.ListObjectsOptions{Prefix: "f/", MaxKeys: n, UseV1: v1}) {
				if x.Err != nil {
					t.Fatal(x.Err)
				}
				got = append(got, x.Key)
			}
			if len(got) != 4 {
				t.Fatal("foldery", v1, n, got)
			}
			got = nil
			for x := range m.ListObjects(ctx, "dwa", minio.ListObjectsOptions{Recursive: true, MaxKeys: n, UseV1: v1}) {
				got = append(got, x.Key)
			}
			if strings.Join(got, ",") != "f/a/1,f/a/2,f/b,f/c/1,f/d,f0,kopia" {
				t.Fatal("płasko", v1, n, got)
			}
		}
	}

	// link podpisany, link zmieniony, brak podpisu
	u, err := m.PresignedGetObject(ctx, "jeden", weird, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{u.String(): 200, strings.Replace(u.String(), "Expires=60", "Expires=6000", 1): 403, h.URL + "/jeden/duzy": 403} {
		r, err := http.Get(q)
		if err != nil || r.StatusCode != want {
			t.Fatal(want, r.StatusCode, err)
		}
		r.Body.Close()
	}

	// usuwanie
	if err := m.RemoveObject(ctx, "jeden", "duzy", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StatObject(ctx, "jeden", "duzy", minio.StatObjectOptions{}); code(err) != "NoSuchKey" {
		t.Fatal(err)
	}
	ch := make(chan minio.ObjectInfo, 2)
	ch <- minio.ObjectInfo{Key: "f/b"}
	ch <- minio.ObjectInfo{Key: "f/d"}
	close(ch)
	for e := range m.RemoveObjects(ctx, "dwa", ch, minio.RemoveObjectsOptions{}) {
		t.Fatal(e)
	}
	if _, err := m.StatObject(ctx, "dwa", "f/b", minio.StatObjectOptions{}); err == nil {
		t.Fatal("nie usunięto")
	}
}

func TestPermissions(t *testing.T) {
	_, client := setup(t)
	ctx := context.Background()
	x := func(m *minio.Client, b, k string) error {
		_, err := m.PutObject(ctx, b, k, strings.NewReader("x"), 1, minio.PutObjectOptions{})
		return err
	}
	w := client(store.S3Key{Buckets: []string{"jeden"}, Prefix: "app/", Write: true})
	if err := x(w, "jeden", "app/1"); err != nil {
		t.Fatal(err)
	}
	denied := map[string]error{"inny bucket": x(w, "dwa", "app/1"), "inny prefiks": x(w, "jeden", "inne")}
	_, denied["odczyt"] = w.StatObject(ctx, "jeden", "app/1", minio.StatObjectOptions{})
	denied["usuwanie"] = w.RemoveObject(ctx, "jeden", "app/1", minio.RemoveObjectOptions{})
	denied["wygasły"] = x(client(store.S3Key{Buckets: []string{"*"}, Write: true, Expires: 1}), "jeden", "a")
	denied["kopia bez odczytu"] = func() error {
		_, err := w.CopyObject(ctx, minio.CopyDestOptions{Bucket: "jeden", Object: "app/2"}, minio.CopySrcOptions{Bucket: "jeden", Object: "app/1"})
		return err
	}()
	for n, err := range denied {
		if code(err) != "AccessDenied" {
			t.Errorf("%s: %v", n, err)
		}
	}
}

func TestKeyEditTakesEffect(t *testing.T) {
	k := store.S3Key{Buckets: []string{"jeden"}}
	if !Active(&k) || Allowed(&k, "dwa") {
		t.Fatal("stan początkowy")
	}
	k.Off = true
	if Active(&k) {
		t.Fatal("wstrzymany klucz działa")
	}
}
