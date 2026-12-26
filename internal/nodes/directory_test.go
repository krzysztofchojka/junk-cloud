package nodes

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"junkcloud/internal/store"
)

func TestList(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const site = "https://cloud.example.com"
	svc := store.Services{S3: "10.8.0.1:7771", Panel: "10.8.0.1:7772", Site: site}
	node := func(id string, n store.Node, a store.Addr) {
		n.ID, n.Name = id, id
		s.Put(store.Write{Kind: store.KNode, Key: id, Doc: n}, store.Write{Kind: store.KAddr, Key: id, Doc: a})
	}
	node("a", store.Node{Svc: svc, Advertise: "10.8.0.1:7773"}, store.Addr{S3: "https://node1.cloud.example.com", Panel: site, SFTP: "sftp://10.8.0.1:7775"})
	node("b", store.Node{Svc: store.Services{S3: "x"}}, store.Addr{S3: "https://node2.cloud.example.com"}) // bez site
	node("c", store.Node{Svc: svc}, store.Addr{S3: "http://10.8.0.3:7771"})                                // tylko VPN
	node("d", store.Node{Svc: svc, Revoked: true}, store.Addr{S3: "https://x.cloud.example.com"})
	d, err := List(s, nil, site)
	if err != nil || len(d.Nodes) != 2 || len(d.Revoked) != 1 || d.Revoked[0] != "d" {
		t.Fatalf("%+v %v", d, err)
	}
	if a := d.Nodes[0]; a.API != "https://node1.cloud.example.com/-/panel/" || !a.Online || d.Nodes[1].API != "" || d.Nodes[1].Online {
		t.Fatalf("%+v", d)
	}
	if b, _ := json.Marshal(d); strings.Contains(string(b), "10.8.") {
		t.Fatal("lista zdradza sieć prywatną:", string(b))
	}
	// Adres wspólnej strony nie udaje panelu tego serwera.
	if u := URLs(store.Node{Svc: svc}, store.Addr{S3: "https://node1.cloud.example.com", Panel: site})["panel"]; u[0].URL != "https://node1.cloud.example.com/-/panel/" || len(u) != 2 {
		t.Fatal(u)
	}
}
