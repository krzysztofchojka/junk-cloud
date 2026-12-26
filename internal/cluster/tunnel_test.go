package cluster

import (
	"bytes"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Serwer bez żadnego portu sieci: inni dołączają i łączą się przez jego HTTPS,
// a dysk serwera za NAT-em działa u niego jak własny.
func TestTunnel(t *testing.T) {
	a := &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32)}
	a.start()
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != TunnelPath {
			t.Error(r.URL.Path)
		}
		a.c.ServeTunnel(w, r, "203.0.113.7")
	}))
	defer h.Close()
	tunnelCA = x509.NewCertPool()
	tunnelCA.AddCert(h.Certificate())
	defer func() { tunnelCA = nil }()
	if rs, err := h.Client().Get(h.URL + TunnelPath); err != nil || rs.StatusCode != http.StatusUpgradeRequired {
		t.Fatal("zwykłe zapytanie:", rs, err)
	}
	a.addr = h.URL
	a.c.S.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "a", Cert: a.id.FP, Advertise: a.addr}})
	b := a.invite("nat", "")
	wait(t, "połączenie tunelem", func() bool { return len(a.c.Online()) == 1 && len(b.c.Online()) == 1 })
	if s := a.c.Status()[b.id.ID]; !strings.HasPrefix(s.Addr, "203.0.113.7") {
		t.Fatal("adres klienta:", s.Addr)
	}
	hdd := b.disk("hdd")
	a.c.S.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "x", Encrypt: true, Ack: "all", ChunkSize: 256 << 10,
		Mirror: [][]string{{hdd}}, Key: crypt.SealBox(a.key, crypt.Random(32), "bucket/x")}})
	wait(t, "dysk zza NAT-u", func() bool { p := a.e.ProvLive(hdd); return p.State == "online" })
	d := crypt.Random(700 << 10)
	a.put("x", "film", d)
	if !bytes.Equal(a.get("x", "film"), d) {
		t.Fatal("plik z dysku za NAT-em")
	}
	b.stop()
	h.CloseClientConnections()
}

func TestAddrs(t *testing.T) {
	n := store.Node{Advertise: "10.8.0.1:7773, 10.9.0.1:7773"}
	if o := Addrs(n, store.Addr{S3: "https://node1.example.com"}); strings.Join(o, " ") != "10.8.0.1:7773 10.9.0.1:7773 https://node1.example.com" {
		t.Fatal(o)
	}
	if o := Addrs(store.Node{}, store.Addr{S3: "http://10.8.0.1:7771"}); len(o) != 0 {
		t.Fatal(o)
	}
}
