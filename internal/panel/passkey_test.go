package panel

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"junkcloud/internal/config"
	"junkcloud/internal/store"
)

func TestOrigin(t *testing.T) {
	for _, x := range []struct {
		host, origin string
		ok           bool
	}{
		{"cloud.example.com", "https://cloud.example.com", true},
		{"cloud.example.com:7772", "https://cloud.example.com:7772", true},
		{"cloud.example.com", "https://evil.example.net", false},
		{"cloud.example.com", "http://cloud.example.com", false},
		{"cloud.example.com", "", false},
		{"10.8.0.1:7772", "http://10.8.0.1:7772", false},
		{"localhost:7772", "http://localhost:7772", true},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Host = x.host
		r.Header.Set("Origin", x.origin)
		if _, _, err := (&Panel{Cfg: &config.Config{}}).origin(r); (err == nil) != x.ok {
			t.Error(x, err)
		}
	}
}

func TestPasskeyDomain(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := &Panel{S: s, passkeys: map[string]ceremony{}, Cfg: &config.Config{}}
	if g := p.newRP("node1.cloud.example.com"); g != "node1.cloud.example.com" {
		t.Error(g)
	}
	s.Put(store.Write{Kind: store.KAddr, Key: "n", Doc: store.Addr{Domain: "node1.cloud.example.com", Panel: "https://cloud.example.com"}})
	for h, w := range map[string]string{"node1.cloud.example.com": "cloud.example.com", "cloud.example.com": "cloud.example.com", "xcloud.example.com": "xcloud.example.com"} {
		if g := p.newRP(h); g != w {
			t.Errorf("%s: %s", h, g)
		}
	}
	s.Put(store.Write{Kind: store.KUser, Key: "a", Doc: store.User{Name: "a", Passkeys: []store.Passkey{{RP: "cloud.example.com"}}}})
	if l := p.rps("node2.cloud.example.com"); len(l) != 1 {
		t.Error(l)
	}
	if l := p.rps("notcloud.example.com"); len(l) != 0 {
		t.Error("obca domena:", l)
	}
	c := ceremony{user: "a"}
	c.data.Challenge = "x"
	p.begin(c)
	if _, err := p.take("x", ""); err == nil {
		t.Error("rejestracja użyta jako logowanie")
	}
	if _, err := p.take("x", "a"); err != nil {
		t.Error(err)
	}
	if _, err := p.take("x", "a"); err == nil {
		t.Error("challenge zadziałał drugi raz")
	}
	p.begin(c)
	c.exp = time.Now().Add(-time.Second)
	p.passkeys["x"] = c
	if _, err := p.take("x", "a"); err == nil {
		t.Error("przeterminowany challenge zadziałał")
	}
}
