package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

func TestFileTicket(t *testing.T) {
	p, h := newPanel(t)
	p.API = s3api.New(p.E, p.Key, t.TempDir())
	p.S.OnChange = p.E.Changed
	p.S.Put(store.Write{Kind: store.KBucket, Key: "foto", Doc: store.Bucket{Name: "foto"}})
	ck := login(t, h, "10.0.0.1:1", "dlugie-haslo-1")
	if w := post(h, "/api/files/ticket", "10.0.0.1:1", "", map[string]string{"Bucket": "foto"}); w.Code != 401 {
		t.Fatal(w.Code)
	}
	w := post(h, "/api/files/ticket", "10.0.0.1:1", ck, map[string]string{"Bucket": "foto"})
	var o struct{ Token string }
	if json.Unmarshal(w.Body.Bytes(), &o); w.Code != 200 || o.Token == "" {
		t.Fatal(w.Code, w.Body)
	}
	get := func(tok string) int {
		r := httptest.NewRequest(http.MethodGet, s3api.BrowseAPI+"foto/list?t="+tok, nil)
		r.RemoteAddr = "10.0.0.1:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if a, b := get(o.Token), get("x"); a != 200 || b != 401 {
		t.Fatal(a, b)
	}
	// Podgląd widzi listę, ale nie treść.
	u := store.User{Name: "wid", Role: "viewer"}
	SetPassword(&u, "dlugie-haslo-2")
	p.S.Put(store.Write{Kind: store.KUser, Key: "wid", Doc: u})
	c := post(h, "/api/login", "10.0.0.2:1", "", creds{User: "wid", Pass: "dlugie-haslo-2"}).Result().Cookies()[0].Value
	if w := post(h, "/api/files/ticket", "10.0.0.2:1", c, map[string]string{"Bucket": "foto"}); w.Code != 403 {
		t.Fatal(w.Code)
	}
}

func TestObjectsPages(t *testing.T) {
	p, _ := newPanel(t)
	var ws []store.Write
	for i := range 401 {
		k := fmt.Sprintf("d/%03d", i)
		ws = append(ws, store.Write{Kind: store.KVersion, Key: fmt.Sprintf("wersja-numer-%03d", i), Doc: store.Version{Bucket: "foto", Key: k, MTime: p.S.Now()}})
	}
	if err := p.S.Put(ws...); err != nil {
		t.Fatal(err)
	}
	n, after := 0, ""
	for range 5 {
		o, err := p.objects(url.Values{"bucket": {"foto"}, "prefix": {"d/"}, "after": {after}})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(o)
		var r struct {
			Items []struct{}
			After string
			More  bool
		}
		json.Unmarshal(b, &r)
		n, after = n+len(r.Items), r.After
		if !r.More {
			break
		}
	}
	if n != 401 {
		t.Fatal(n)
	}
}
