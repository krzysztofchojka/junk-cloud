package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

const testSite = "https://cloud.example.com"

// Panel wystawiony przez port S3, tak jak na serwerze z [panel] site.
func newSite(t *testing.T) (*Panel, http.Handler) {
	p, h := newPanel(t)
	p.Cfg.Panel.Site = testSite
	p.API = &s3api.Server{E: p.E, Site: testSite, Panel: h}
	return p, p.API
}

func ask(h http.Handler, method, url, origin, cookie, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.Header.Set("X-Forwarded-Proto", "https")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != "" {
		r.Header.Set("Cookie", "jc=stare; jc="+cookie)
	}
	if method == "POST" {
		r.Header.Set("X-JC", "1")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const signIn = `{"User":"admin","Pass":"dlugie-haslo-1"}`

func TestSharedSite(t *testing.T) {
	p, h := newSite(t)
	const api = "https://node1.cloud.example.com/-/panel/api/"
	w := ask(h, "OPTIONS", api+"login", testSite, "", "")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != testSite || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("strona nie dostała zgody:", w.Code, w.Header())
	}
	for _, o := range []string{"https://evil.example.com", "null", "http://cloud.example.com", "https://cloud.example.com.evil.net"} {
		if w := ask(h, "OPTIONS", api+"login", o, "", ""); w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("zgoda dla obcej strony", o)
		}
	}
	w = ask(h, "POST", api+"login", testSite, "", signIn)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	if c.Domain != "cloud.example.com" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatal("ciasteczko:", c)
	}
	// Inny serwer z tą samą bazą zna sesję, także po restarcie.
	p2 := &Panel{S: p.S, E: p.E, Key: p.Key, Cfg: p.Cfg}
	h2 := &s3api.Server{E: p.E, Site: testSite, Panel: p2.Init()}
	const api2 = "https://node2.cloud.example.com/-/panel/api/"
	if w := ask(h2, "GET", api2+"events", testSite, c.Value, ""); w.Code != 200 {
		t.Fatal("drugi serwer nie zna sesji:", w.Code, w.Body)
	}
	if w := ask(h, "GET", api+"awarie", testSite, c.Value, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "text") {
		t.Fatal("opis odzyskiwania dla administratora:", w.Code)
	}
	if w := ask(h, "GET", api+"awarie", testSite, "", ""); w.Code != 401 {
		t.Fatal("opis odzyskiwania bez logowania:", w.Code)
	}
	l, _ := store.All[session](p.S, store.KSession)
	if _, ok := l[c.Value]; ok || len(l) != 1 {
		t.Fatal("baza zdradza ciasteczko:", l)
	}
	// Wylogowanie na jednym kończy sesję na wszystkich.
	if w := ask(h2, "POST", api2+"logout", testSite, c.Value, "{}"); w.Code != 200 || w.Result().Cookies()[0].Domain != c.Domain {
		t.Fatal(w.Code, w.Body)
	}
	if w := ask(h, "GET", api+"events", testSite, c.Value, ""); w.Code != 401 {
		t.Fatal("sesja działa po wylogowaniu:", w.Code)
	}
}

func TestSpareOnS3(t *testing.T) {
	_, h := newSite(t)
	const base = "https://node1.cloud.example.com/-/panel"
	if w := ask(h, "GET", base, "", "", ""); w.Code != 302 || w.Header().Get("Location") != "/-/panel/" {
		t.Fatal(w.Code, w.Header())
	}
	for _, x := range []string{"/", "/app.js", "/net.js", "/docs/", "/-/ping"} {
		if w := ask(h, "GET", base+x, "", "", ""); w.Code != 200 || strings.Contains(w.Body.String(), "?v=V") {
			t.Fatal(x, w.Code)
		}
	}
	if w := ask(h, "GET", base+"/docs", "", "", ""); w.Header().Get("Location") != "docs/" {
		t.Fatal(w.Header())
	}
	r := httptest.NewRequest("GET", base+"/", nil)
	r.Header.Set("X-Forwarded-Proto", "http")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("panel bez HTTPS:", w.Code)
	}
	// Bez [panel] site port S3 nie wystawia panelu.
	p, _ := newPanel(t)
	if w := ask(&s3api.Server{E: p.E}, "POST", base+"/api/login", "", "", signIn); w.Code == 200 {
		t.Fatal("panel wystawiony bez zgody administratora")
	}
}

func TestSiteFiles(t *testing.T) {
	f := Site([]byte(`{"nodes":[]}`), "cloud.example.com", map[string][]byte{"api.md": []byte("x")})
	for _, n := range []string{"index.html", "app.js", "docs/index.html", "docs/api.md"} {
		if len(f[n]) == 0 {
			t.Error("brak", n)
		}
	}
	if string(f["site.js"]) != "export const seed={\"nodes\":[]};\n" || !strings.Contains(string(f["_headers"]), "connect-src 'self' https://*.cloud.example.com:*\n") {
		t.Errorf("%s\n%s", f["site.js"], f["_headers"])
	}
}
