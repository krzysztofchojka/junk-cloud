package main

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"junkcloud/internal/store"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"time"
)

// Kreator bez kodu nic nie pokazuje, a z kodem zakłada sieć tylko raz.
func TestSetup(t *testing.T) {
	d := t.TempDir()
	z := &wizard{cfg: filepath.Join(d, "c.toml"), data: filepath.Join(d, "data"), code: "kod", end: make(chan struct{})}
	do := func(method, path, cookie, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://127.0.0.1:7770"+path, strings.NewReader(body))
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "jc_setup", Value: cookie})
		}
		if method == "POST" {
			r.Header.Set("X-JC", "1")
		}
		w := httptest.NewRecorder()
		z.ServeHTTP(w, r)
		return w
	}
	for _, p := range []string{"/", "/setup/info", "/setup/net", "/setup/done", "/setup.js", "/?k=zly"} {
		for _, c := range []string{"", "zly"} {
			if w := do("POST", p, c, "{}"); w.Code != 403 {
				t.Fatal(p, c, w.Code)
			}
		}
	}
	w := do("GET", "/?k=kod", "", "")
	if c := w.Result().Cookies(); len(c) != 1 || !c[0].HttpOnly || !c[0].Secure {
		t.Fatal(c)
	}
	if w := do("GET", "/", "kod", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "setup.js") {
		t.Fatal(w.Code, w.Body)
	}
	for body, want := range map[string]string{
		`{"Name":"a b","Mode":"new","Pass":"dlugie-haslo-1"}`:                          "nazwa",
		`{"Name":"a","Mode":"new","Pass":"x"}`:                                         "10",
		`{"Name":"a","Mode":"new","Pass":"dlugie-haslo-1","IPs":["203.0.113.5"]}`:      "prywatnej",
		`{"Name":"a","Mode":"join","Where":"http://panel.example.com","User":"admin"}`: "otwartym",
	} {
		if w := do("POST", "/setup/net", "kod", body); w.Code != 400 || !strings.Contains(w.Body.String(), want) {
			t.Fatal(body, w.Code, w.Body)
		}
	}
	if z.ready() {
		t.Fatal("nieudana próba założyła serwer")
	}
	ok := `{"Name":"a","Mode":"new","Pass":"dlugie-haslo-1","Site":"cloud.example.com","IPs":["10.1.2.3"]}`
	if w := do("POST", "/setup/net", "kod", ok); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := do("POST", "/setup/net", "kod", ok); w.Code != 400 {
		t.Fatal("założył drugi raz")
	}
	b, _ := os.ReadFile(z.cfg)
	for _, x := range []string{`site = "https://cloud.example.com"`, "10.1.2.3:7771"} {
		if !strings.Contains(string(b), x) {
			t.Fatalf("brak %s w:\n%s", x, b)
		}
	}
	do("POST", "/setup/done", "kod", "")
	do("POST", "/setup/done", "kod", "")
	select {
	case <-z.end:
	default:
		t.Fatal("kreator się nie zakończył")
	}
}

// Własny HTTPS: zajęty port, certyfikat z pamięci podręcznej, wyłączenie.
func TestFront(t *testing.T) {
	d := t.TempDir()
	s, err := store.Open(filepath.Join(d, "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	busy, _ := net.Listen("tcp", "127.0.0.1:0")
	old := httpsAddr
	defer func() { httpsAddr = old }()
	httpsAddr = busy.Addr().String()
	const dom = "abc0.example.com"
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	x := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dom}, DNSNames: []string{dom}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(80 * 24 * time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, x, x, &k.PublicKey, k)
	kb, _ := x509.MarshalECPrivateKey(k)
	os.MkdirAll(filepath.Join(d, "acme"), 0o700)
	os.WriteFile(filepath.Join(d, "acme", dom), append(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...), 0o600)
	pool := x509.NewCertPool()
	c, _ := x509.ParseCertificate(der)
	pool.AddCert(c)

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "to ja") })
	f := &front{s: s, h: h, dir: d}
	if err := f.SetHTTPS(dom); err == nil || !strings.Contains(err.Error(), "zajmuje") {
		t.Fatal(err)
	}
	if d, _, _ := f.State(); d != "" {
		t.Fatal("zapisał mimo błędu")
	}
	busy.Close()
	if err := f.SetHTTPS(dom); err != nil {
		t.Fatal(err)
	}
	get := func(name string) error {
		cl := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name}}}
		r, err := cl.Get("https://" + httpsAddr)
		if err == nil {
			r.Body.Close()
		}
		return err
	}
	if err := get(dom); err != nil {
		t.Fatal(err)
	}
	if get("obca.example.com") == nil {
		t.Fatal("wydał certyfikat dla obcej domeny")
	}
	// Po restarcie wraca sam.
	f.srv.Close()
	f = &front{s: s, h: h, dir: d}
	f.start()
	if err := get(dom); err != nil {
		t.Fatal(err)
	}
	if err := f.SetHTTPS(""); err != nil || get(dom) == nil {
		t.Fatal("nie wyłączył", err)
	}
}
