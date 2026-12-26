package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"junkcloud/internal/cluster"
	"junkcloud/internal/store"
)

type fakeFront struct {
	domain  string
	proxies []string
}

func (f *fakeFront) SetHTTPS(d string) error {
	if d == "zajety.cloud.example.com" {
		return errors.New("port 443 zajęty")
	}
	f.domain = d
	return nil
}
func (f *fakeFront) SetProxies(l []string) error       { f.proxies = l; return nil }
func (f *fakeFront) State() (string, []string, string) { return f.domain, f.proxies, "" }

func TestWizard(t *testing.T) {
	var sent []string // treści rekordów zapisanych w udawanym Cloudflare
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tajny-token" {
			w.WriteHeader(403)
			w.Write([]byte(`{"success":false,"errors":[{"code":9109,"message":"x"}]}`))
			return
		}
		var res any = []any{}
		switch {
		case r.URL.Path == "/zones" && r.URL.Query().Get("name") == "example.com":
			res = []any{map[string]string{"id": "z", "name": "example.com"}}
		case r.Method == "GET" && len(sent) > 0:
			res = []any{map[string]string{"id": "r", "type": "A", "name": r.URL.Query().Get("name"), "content": sent[len(sent)-1]}}
		case r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH":
			var x struct{ Content string }
			json.NewDecoder(r.Body).Decode(&x)
			sent = append(sent, x.Content)
			res = map[string]string{"id": "r"}
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "result": res})
	}))
	defer cf.Close()
	p, h := newSite(t)
	fr := &fakeFront{}
	p.Front, p.dnsBase = fr, cf.URL
	id, err := cluster.LoadIdentity(cluster.NewKey())
	if err != nil {
		t.Fatal(err)
	}
	p.C = &cluster.Cluster{ID: id, S: p.S, E: p.E, Name: "n"}
	p.S.Put(store.Write{Kind: store.KNode, Key: "inny", Doc: store.Node{ID: "inny", Name: "inny"}},
		store.Write{Kind: store.KAddr, Key: "inny", Doc: store.Addr{Domain: "inny.cloud.example.com"}})
	const api = "https://node1.cloud.example.com/-/panel/api/"
	w := ask(h, "POST", api+"login", testSite, "", signIn)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	c := w.Result().Cookies()[0].Value
	do := func(path, body string, code int, want string) {
		t.Helper()
		w := ask(h, "POST", api+path, testSite, c, body)
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", path, body, w.Code, w.Body)
		}
	}
	for _, x := range []string{"dns/token", "dns/set", "setup/https", "setup/proxy", "setup/check"} {
		if w := ask(h, "POST", api+x, testSite, "", "{}"); w.Code != 401 {
			t.Fatal("bez logowania:", x, w.Code)
		}
	}
	const dom = `"Domain":"abc0.cloud.example.com"`
	do("dns/set", `{`+dom+`,"IP":"203.0.113.5"}`, 400, "token")
	do("dns/token", `{"Token":"zly"}`, 400, "DNS")
	do("dns/token", `{"Token":" tajny-token "}`, 200, "example.com")
	var raw json.RawMessage
	if p.S.Get("meta", metaDNS, &raw) != nil || strings.Contains(string(raw), "tajny") {
		t.Fatal("token zapisany jawnie:", string(raw))
	}
	do("dns/set", `{`+dom+`,"IP":"203.0.113.5"}`, 200, "")
	do("dns/set", `{`+dom+`,"IP":"203.0.113.9"}`, 200, "203.0.113.5")
	if len(sent) != 1 {
		t.Fatal("nadpisał bez zgody:", sent)
	}
	do("dns/set", `{`+dom+`,"IP":"203.0.113.9","Replace":true}`, 200, "")
	if len(sent) != 2 || sent[1] != "203.0.113.9" {
		t.Fatal(sent)
	}
	do("dns/set", `{"Domain":"abc0.example.com","IP":"203.0.113.5"}`, 400, "kończyć")
	do("dns/set", `{"Domain":"inny.cloud.example.com","IP":"203.0.113.5"}`, 400, "używa już")

	do("setup/https", `{`+dom+`}`, 200, "")
	if fr.domain != "abc0.cloud.example.com" {
		t.Fatal(fr.domain)
	}
	do("setup/https", `{"Domain":"zajety.cloud.example.com"}`, 400, "443")
	do("setup/proxy", `{"IPs":["8.8.8.8"]}`, 400, "prywatnej")
	do("setup/proxy", `{"IPs":["10.0.0.2"]}`, 200, "")
	if len(fr.proxies) != 1 {
		t.Fatal(fr.proxies)
	}
	do("dns/token", `{"Token":""}`, 200, "")
	if _, _, ok := p.dns(); ok {
		t.Fatal("token nie zniknął")
	}
	if w := ask(h, "GET", api+"ready", testSite, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "true") {
		t.Fatal(w.Code, w.Body)
	}
}

// Skarbiec znajomego: tylko szyfrowana i nigdy jedyna kopia.
func TestGuestRules(t *testing.T) {
	ps := map[string]store.Provider{"g": {Type: cluster.GuestType}, "a": {Type: "local"}, "b": {Type: "s3"}}
	for _, x := range []struct {
		enc bool
		m   [][]string
		ok  bool
	}{
		{true, [][]string{{"a"}, {"g"}}, true},
		{true, [][]string{{"a", "b"}, {"g"}}, true},
		{false, [][]string{{"a"}, {"b"}}, true},
		{false, [][]string{{"a"}, {"g"}}, false},
		{true, [][]string{{"g"}}, false},
		{true, [][]string{{"a", "g"}}, false},
	} {
		if err := guestRules(store.Bucket{Encrypt: x.enc, Mirror: x.m}, ps, &store.User{}); (err == nil) != x.ok {
			t.Fatal(x, err)
		}
	}
}
