package dav

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

func TestDAV(t *testing.T) {
	dir, key := t.TempDir(), crypt.Random(32)
	s, _ := store.Open(filepath.Join(dir, "db"), "n")
	c, _ := engine.OpenCache(filepath.Join(dir, "c"), 100<<20)
	e := engine.New(s, c, key)
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	e.Start(ctx)
	disk := filepath.Join(dir, "d")
	os.Mkdir(disk, 0o700)
	provider.InitLocal("p", disk, "")
	s.Put(store.Write{Kind: store.KProvider, Key: "p", Doc: store.Provider{ID: "p", Name: "p", Type: "local", Node: "n", Params: map[string]string{"path": disk, "reserve": "1"}}})
	for _, b := range []string{"jeden", "dwa"} {
		s.Put(store.Write{Kind: store.KBucket, Key: b, Doc: store.Bucket{Name: b, Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 1 << 20, Share: []string{"webdav"}}})
	}
	for id, k := range map[string]store.S3Key{
		"pelny": {Buckets: []string{"*"}, Read: true, Write: true, Delete: true},
		"app":   {Buckets: []string{"jeden"}, Prefix: "app/", Read: true, Write: true},
		"stop":  {Buckets: []string{"*"}, Read: true, Off: true},
	} {
		k.ID, k.Secret = id, e.Seal("s", s3api.SecretAAD(id))
		s.Put(store.Write{Kind: store.KS3Key, Key: id, Doc: k})
	}
	h := httptest.NewServer(&Server{E: e})
	t.Cleanup(func() { h.Close(); stop(); e.Wait(); s.Close() })
	do := func(user, m, p string, body []byte, hd ...string) (int, string) {
		t.Helper()
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		q, _ := http.NewRequest(m, h.URL+p, r)
		q.SetBasicAuth(user, "s")
		for i := 0; i < len(hd); i += 2 {
			q.Header.Set(hd[i], hd[i+1])
		}
		rs, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Body.Close()
		b, _ := io.ReadAll(rs.Body)
		return rs.StatusCode, string(b)
	}
	want := func(what string, got, code int) {
		t.Helper()
		if got != code {
			t.Fatalf("%s: HTTP %d, oczekiwano %d", what, got, code)
		}
	}
	d := crypt.Random(3<<20 + 5)
	n, _ := do("pelny", "MKCOL", "/jeden/app", nil)
	want("mkcol", n, 201)
	n, _ = do("pelny", "PUT", "/jeden/app/za%C5%BC%C3%B3%C5%82%C4%87.iso", d)
	want("put", n, 201)
	n, b := do("app", "GET", "/jeden/app/za%C5%BC%C3%B3%C5%82%C4%87.iso", nil, "Range", "bytes=2000000-2000999")
	want("range", n, 206)
	if b != string(d[2000000:2001000]) {
		t.Fatal("treść zakresu")
	}
	n, b = do("pelny", "PROPFIND", "/jeden/app/", nil, "Depth", "1")
	want("propfind", n, 207)
	if strings.Count(b, "<D:response>") != 2 {
		t.Fatal(b)
	}
	n, _ = do("pelny", "MOVE", "/jeden/app", nil, "Destination", h.URL+"/jeden/nowy")
	want("move folderu", n, 201)
	n, b = do("pelny", "GET", "/jeden/nowy/za%C5%BC%C3%B3%C5%82%C4%87.iso", nil)
	want("get po move", n, 200)
	if b != string(d) {
		t.Fatal("treść po przeniesieniu")
	}
	// uprawnienia
	if n, _ = do("app", "PUT", "/jeden/poza", []byte("x")); n < 400 {
		t.Fatal("zapis poza folderem", n)
	}
	if n, _ = do("app", "GET", "/jeden/nowy/za%C5%BC%C3%B3%C5%82%C4%87.iso", nil); n < 400 {
		t.Fatal("odczyt poza folderem", n)
	}
	if n, _ = do("app", "PROPFIND", "/dwa/", nil, "Depth", "1"); n != 207 && n < 400 {
		t.Fatal("cudzy bucket", n)
	}
	if _, b = do("app", "PROPFIND", "/", nil, "Depth", "1"); strings.Contains(b, "dwa") {
		t.Fatal("widać cudzy bucket")
	}
	do("app", "PUT", "/jeden/app/moje", []byte("x"))
	if n, _ = do("app", "DELETE", "/jeden/app/moje", nil); n < 400 {
		t.Fatal("usuwanie bez prawa", n)
	}
	if n, _ = do("pelny", "DELETE", "/jeden", nil); n < 400 {
		t.Fatal("usunięto cały bucket")
	}
	n, _ = do("stop", "GET", "/jeden/app/moje", nil)
	want("wstrzymany", n, 401)
	n, _ = do("pelny", "DELETE", "/jeden/nowy", nil)
	want("delete", n, 204)
}

// Ten sam WebDAV pod adresem S3: ścieżki w odpowiedziach muszą mieć prefiks.
func TestOverS3(t *testing.T) {
	dir := t.TempDir()
	s, _ := store.Open(filepath.Join(dir, "db"), "n")
	c, _ := engine.OpenCache(filepath.Join(dir, "c"), 100<<20)
	e := engine.New(s, c, crypt.Random(32))
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	e.Start(ctx)
	disk := filepath.Join(dir, "d")
	os.Mkdir(disk, 0o700)
	provider.InitLocal("p", disk, "")
	s.Put(store.Write{Kind: store.KProvider, Key: "p", Doc: store.Provider{ID: "p", Name: "p", Type: "local", Node: "n", Params: map[string]string{"path": disk, "reserve": "1"}}})
	s.Put(store.Write{Kind: store.KBucket, Key: "jeden", Doc: store.Bucket{Name: "jeden", Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 1 << 20, Share: []string{"webdav"}}})
	for id, kind := range map[string]string{"dav": "webdav", "s3": "s3"} {
		s.Put(store.Write{Kind: store.KS3Key, Key: id, Doc: store.S3Key{ID: id, Kind: kind, Secret: e.Seal("s", s3api.SecretAAD(id)), Buckets: []string{"*"}, Read: true, Write: true, Delete: true}})
	}
	api := s3api.New(e, nil, dir)
	api.DAV = &Server{E: e}
	h := httptest.NewServer(api)
	t.Cleanup(func() { h.Close(); stop(); e.Wait(); s.Close() })
	do := func(code int, user, m, p, body string, hd ...string) string {
		t.Helper()
		q, _ := http.NewRequest(m, h.URL+p, strings.NewReader(body))
		q.SetBasicAuth(user, "s")
		for i := 0; i < len(hd); i += 2 {
			q.Header.Set(hd[i], hd[i+1])
		}
		rs, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Body.Close()
		b, _ := io.ReadAll(rs.Body)
		if rs.StatusCode != code {
			t.Fatalf("%s %s: %d zamiast %d: %s", m, p, rs.StatusCode, code, b)
		}
		return string(b)
	}
	do(401, "s3", "PROPFIND", "/-/dav/", "")
	do(401, "nikt", "PROPFIND", "/-/dav/", "")
	do(403, "dav", "PROPFIND", "/-/dav/", "", "X-Forwarded-Proto", "http")
	do(201, "dav", "PUT", "/-/dav/jeden/a%20b.txt", "treść")
	do(201, "dav", "MOVE", "/-/dav/jeden/a%20b.txt", "", "Destination", h.URL+"/-/dav/jeden/c.txt")
	if b := do(200, "dav", "GET", "/-/dav/jeden/c.txt", ""); b != "treść" {
		t.Fatal(b)
	}
	if b := do(207, "dav", "PROPFIND", "/-/dav/jeden/", "", "Depth", "1"); !strings.Contains(b, "<D:href>/-/dav/jeden/c.txt</D:href>") {
		t.Fatal(b)
	}
	do(207, "dav", "PROPFIND", "/-/dav", "", "Depth", "1")
	do(204, "dav", "DELETE", "/-/dav/jeden/c.txt", "")
}
