package panel

import (
	"strings"
	"testing"

	"junkcloud/internal/store"
)

func TestRenameNode(t *testing.T) {
	r := newFriendRig(t)
	ad, id := r.login("admin"), r.p.S.Node
	x := strings.Repeat("b", 32)
	r.p.S.Put(store.Write{Kind: store.KNode, Key: x, Doc: store.Node{ID: x, Name: "drugi"}})
	r.ok(ad, "/api/node/name", map[string]string{"ID": id, "Name": "  Łódź   Dom "})
	var n store.Node
	if r.p.S.Get(store.KNode, id, &n); n.Name != "Łódź Dom" || n.Conf != "dom" || n.Cert == "" {
		t.Fatal(n)
	}
	for _, c := range [][2]string{{id, ""}, {id, "DRUGI"}, {id, "a\u202eb"}, {id, strings.Repeat("x", 41)}, {x, "offline"}, {"brak", "x"}} {
		if c, b := r.do(ad, "/api/node/name", map[string]string{"ID": c[0], "Name": c[1]}); c < 400 {
			t.Fatal(c, b)
		}
	}
	// Restart nie przywraca nazwy z pliku, ale jej zmiana w pliku działa.
	if m := (store.Node{Name: "dom"}).Named(n); m.Name != "Łódź Dom" || m.Conf != "dom" {
		t.Fatal(m)
	}
	if m := (store.Node{Name: "nowa"}).Named(n); m.Name != "nowa" || m.Conf != "" {
		t.Fatal(m)
	}
	if m := (store.Node{Name: "nowa"}).Named(store.Node{Name: "dom"}); m.Name != "nowa" {
		t.Fatal(m)
	}
}
