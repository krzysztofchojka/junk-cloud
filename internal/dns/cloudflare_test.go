package dns

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSet(t *testing.T) {
	recs := map[string]Record{}
	n := 0
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := func(v any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
		id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		var in Record
		json.NewDecoder(r.Body).Decode(&in)
		switch {
		case r.Header.Get("Authorization") != "Bearer dobry":
			w.WriteHeader(403)
			w.Write([]byte(`{"success":false,"errors":[{"code":9109,"message":"x"}]}`))
		case r.URL.Path == "/zones":
			l := []Zone{}
			if r.URL.Query().Get("name") == "x.pl" {
				l = append(l, Zone{"z1", "x.pl"})
			}
			ok(l)
		case r.Method == "GET":
			l := []Record{}
			for _, x := range recs {
				if x.Name == r.URL.Query().Get("name") {
					l = append(l, x)
				}
			}
			ok(l)
		case r.Method == "DELETE":
			delete(recs, id)
			ok(nil)
		default:
			if r.Method == "POST" {
				n++
				id = string(rune('a' + n))
			}
			in.ID = id
			recs[id] = in
			ok(in)
		}
	}))
	defer h.Close()
	c, ctx := Cloudflare{"dobry", h.URL}, context.Background()
	const d = "abc0.cloud.x.pl"
	one := func() Record {
		if len(recs) != 1 {
			t.Fatal(recs)
		}
		for _, r := range recs {
			return r
		}
		panic(0)
	}
	if err := c.Set(ctx, d, "203.0.113.5", false); err != nil {
		t.Fatal(err)
	}
	if r := one(); r.Type != "A" || r.Proxied || r.Content != "203.0.113.5" {
		t.Fatal(r)
	}
	if err := c.Set(ctx, d, "203.0.113.5", false); err != nil || n != 1 {
		t.Fatal("powtórka:", err, n)
	}
	var taken Taken
	if err := c.Set(ctx, d, "203.0.113.9", false); !errors.As(err, &taken) || one().Content != "203.0.113.5" {
		t.Fatal("nadpisał cudzy rekord:", err)
	}
	if err := c.Set(ctx, d, "2001:db8::5", true); err != nil || one().Type != "AAAA" {
		t.Fatal(err, recs)
	}
	for _, ip := range []string{"10.8.0.1", "x", "127.0.0.1"} {
		if c.Set(ctx, d, ip, true) == nil {
			t.Fatal("przyjął", ip)
		}
	}
	recs = map[string]Record{"q": {ID: "q", Type: "CNAME", Name: d, Content: "inna.pl"}}
	if err := c.Set(ctx, d, "203.0.113.5", true); err == nil || one().Type != "CNAME" {
		t.Fatal("ruszył CNAME", err)
	}
	if _, err := c.Check(ctx, "a.obca.pl"); err == nil {
		t.Fatal("obca strefa")
	}
	if _, err := (Cloudflare{"zly", h.URL}).Check(ctx, d); err == nil || !strings.Contains(err.Error(), "DNS → Edit") {
		t.Fatal(err)
	}
}
