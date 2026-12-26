package s3api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/signer"

	"junkcloud/internal/store"
)

func TestExtra(t *testing.T) {
	h, client := setup(t)
	srv := h.Config.Handler.(*Server)
	st := srv.E.S
	st.Put(store.Write{Kind: store.KNode, Key: "n", Doc: store.Node{ID: "n", Name: "node2", Location: "Warszawa", Svc: store.Services{S3: "127.0.0.1:7771, 10.8.0.1:7771", SFTP: "10.8.0.1:7775", Panel: "10.8.0.1:7772"}}})
	st.Put(store.Write{Kind: store.KNode, Key: "x", Doc: store.Node{ID: "x", Name: "offline", S3URL: "https://x.example.com"}})
	st.Put(store.Write{Kind: store.KAddr, Key: "n", Doc: store.Addr{S3: "https://node2.example.com"}})
	m := client(store.S3Key{Buckets: []string{"jeden"}, Read: true, Write: true})
	d := bytes.Repeat([]byte("x"), 3<<20)
	if _, err := m.PutObject(context.Background(), "jeden", "a", bytes.NewReader(d), int64(len(d)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	ks, _ := store.All[store.S3Key](st, store.KS3Key)
	var id string
	for id = range ks {
	}
	do := func(path string, f func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "10.8.0.9:1234"
		f(r)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	basic := func(r *http.Request) { r.SetBasicAuth(id, "tajne"+id) }
	type reply struct{ Endpoints []Endpoint }
	parse := func(w *httptest.ResponseRecorder) (o reply) {
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &o) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return
	}
	r := parse(do("/-/v1/endpoints?bucket=jeden", basic))
	if len(r.Endpoints) != 1 || r.Endpoints[0].Name != "node2" || *r.Endpoints[0].LocalPercent != 100 || !r.Endpoints[0].This {
		t.Fatalf("%+v", r)
	}
	u := r.Endpoints[0].URLs
	if len(u) != 1 || len(u["s3"]) != 2 || u["s3"][0].URL != "https://node2.example.com" || u["s3"][1].URL != "http://10.8.0.1:7771" {
		t.Fatalf("niewystawiona usługa albo adres lokalny na liście: %+v", u)
	}
	// Program na tym samym komputerze dostaje też 127.0.0.1, ale nie przez proxy.
	near := func(host string) func(*http.Request) {
		return func(r *http.Request) {
			basic(r)
			r.RemoteAddr, r.Host = "127.0.0.1:5", host
			r.Header.Set("X-Forwarded-Proto", "https")
		}
	}
	if n := len(parse(do("/-/v1/endpoints", near("127.0.0.1:7771"))).Endpoints[0].URLs["s3"]); n != 3 {
		t.Fatal("brak adresu lokalnego:", n)
	}
	if n := len(parse(do("/-/v1/endpoints", near("node2.example.com"))).Endpoints[0].URLs["s3"]); n != 2 {
		t.Fatal("adres lokalny wyszedł przez proxy:", n)
	}
	sign := func(sec string) func(*http.Request) {
		return func(r *http.Request) {
			r.RemoteAddr = "8.8.8.8:1"
			r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
			*r = *signer.SignV4(*r, id, sec, "", "us-east-1")
		}
	}
	for what, x := range map[string]struct {
		path string
		f    func(*http.Request)
		code int
	}{
		"bez klucza":           {"/-/v1/endpoints", func(*http.Request) {}, 401},
		"zły sekret":           {"/-/v1/endpoints", func(r *http.Request) { r.SetBasicAuth(id, "x") }, 403},
		"cudzy bucket":         {"/-/v1/endpoints?bucket=dwa", basic, 403},
		"nieistniejący":        {"/-/v1/endpoints?bucket=brak", basic, 403},
		"Basic bez HTTPS":      {"/-/v1/endpoints", func(r *http.Request) { basic(r); r.RemoteAddr = "8.8.8.8:1" }, 403},
		"proxy bez HTTPS":      {"/-/v1/endpoints", func(r *http.Request) { basic(r); r.Header.Set("X-Forwarded-Proto", "http") }, 403},
		"proxy bez informacji": {"/-/v1/endpoints", func(r *http.Request) { basic(r); r.RemoteAddr = "127.0.0.1:1" }, 403},
		"podpis":               {"/-/v1/endpoints", sign("tajne" + id), 200},
		"zły podpis":           {"/-/v1/endpoints", sign("x"), 403},
		"za duży pomiar":       {"/-/v1/speed?size=99999999", basic, 400},
		"nieznany adres":       {"/-/v1/x", basic, 404},
		"ping":                 {"/-/ping", func(*http.Request) {}, 200},
		"Basic w S3":           {"/jeden/a", basic, 403},
	} {
		if w := do(x.path, x.f); w.Code != x.code {
			t.Errorf("%s: %d, miało być %d: %s", what, w.Code, x.code, w.Body)
		}
	}
	if w := do("/-/v1/speed?size=3000001", basic); w.Body.Len() != 3000001 {
		t.Error("pomiar:", w.Code, w.Body.Len())
	}
	q, _ := http.NewRequest("OPTIONS", h.URL+"/jeden/a", nil)
	rs, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, rs.Body)
	rs.Body.Close()
	if rs.StatusCode != 204 || rs.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Error("CORS:", rs.StatusCode, rs.Header)
	}
	k := ks[id]
	k.Off = true
	st.Put(store.Write{Kind: store.KS3Key, Key: id, Doc: k})
	if w := do("/-/v1/endpoints", basic); w.Code != 403 {
		t.Error("wstrzymany klucz działa:", w.Code)
	}
}
