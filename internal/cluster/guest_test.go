package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Gość z przerobionym programem: ma prawdziwy klucz i zaproszenie, a próbuje
// wszystkiego, co wolno serwerowi.
func TestGuestIsolation(t *testing.T) {
	ctx := context.Background()
	a := &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32), addr: "127.0.0.1:0"}
	a.start()
	a.c.S.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "tajna-nazwa", Cert: a.id.FP, Advertise: a.addr}},
		store.Write{Kind: store.KAddr, Key: a.id.ID, Doc: store.Addr{S3: "https://a.example.com"}},
		store.Write{Kind: store.KUser, Key: "admin", Doc: store.User{Name: "admin", Hash: []byte("tajny-skrot")}})
	b := a.invite("drugi", "127.0.0.1:0")
	wait(t, "sieć", func() bool { return len(a.c.Online()) == 1 && len(b.c.Online()) == 1 })

	tok, err := a.c.InviteGuest(a.addr, "dysk-kolegi", "")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := LoadIdentity(NewKey())
	raw, _ := parseGuestToken(tok)
	// Zaproszenie gościa nie wpuszcza jako serwer, a serwera jako gościa.
	if _, _, err := Join(ctx, id, raw.String(), store.Node{Name: "udaje"}); err == nil {
		t.Fatal("zaproszenie gościa dało klucz sieci")
	}
	if full, _ := a.c.Invite(a.addr); func() error { _, err := JoinGuest(ctx, id, full); return err }() == nil {
		t.Fatal("token serwera zadziałał dla gościa")
	}
	r, err := JoinGuest(ctx, id, tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := JoinGuest(ctx, id, tok); err == nil {
		t.Fatal("zaproszenie zadziałało drugi raz")
	}
	leak := func(what string, v any) {
		t.Helper()
		x, _ := json.Marshal(v)
		for _, s := range []string{"tajn", "drugi", "admin", "key", "127.0.0.1:"} {
			if strings.Contains(strings.ReplaceAll(string(x), a.addr, ""), s) {
				t.Fatalf("%s zdradza %q: %s", what, s, x)
			}
		}
	}
	leak("odpowiedź na dołączenie", r)
	if len(a.c.nodes()) != 2 {
		t.Fatal("gość trafił na listę serwerów")
	}

	me := &Cluster{ID: id}
	for _, kind := range []string{"ctl ", "data", "xxxx"} {
		conn, err := me.dialTLS(ctx, a.id.FP, a.addr, kind)
		if err != nil {
			continue
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		if n, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("serwer rozmawia z gościem jak z node'em:", kind, n)
		}
		conn.Close()
	}
	conn, err := me.dialTLS(ctx, a.id.FP, a.addr, guestLink)
	if err != nil {
		t.Fatal(err)
	}
	y, _ := yamux.Client(conn, yconf())
	defer y.Close()
	s := newSess("data", y)
	for _, q := range []string{"GET /hello", "POST /poke", "POST /push", "POST /since", "GET /chunk/" + strings.Repeat("a", 32), "GET /p/" + r.Provider + "/list?blob=data",
		"POST /probe", "GET /relay/" + b.id.ID + "/hello", "POST /relay/" + b.id.ID + "/since", "GET /", "GET /api/state", "GET /hello/../since"} {
		m, p, _ := strings.Cut(q, " ")
		rq, _ := http.NewRequest(m, "http://node"+p, strings.NewReader("{}"))
		rs, err := s.hc.Do(rq)
		if err != nil {
			t.Fatal(q, err)
		}
		x, _ := io.ReadAll(rs.Body)
		rs.Body.Close()
		if rs.StatusCode < 400 {
			t.Fatalf("gość dostał odpowiedź na %s: %d %s", q, rs.StatusCode, x)
		}
	}
	rs, err := s.hc.Post("http://node/hello", "", strings.NewReader(`{"version":"x"}`))
	if err != nil || rs.StatusCode != 200 {
		t.Fatal(rs, err)
	}
	x, _ := io.ReadAll(rs.Body)
	leak("powitanie", json.RawMessage(x))
	if !bytes.Contains(x, []byte("https://a.example.com")) {
		t.Fatal(string(x))
	}
	// Inni w sieci widzą go przez pośrednika, ale nie jako serwer.
	wait(t, "gość u drugiego serwera", func() bool { return b.c.GuestStatus()[id.ID].Online })
	if slices.Contains(b.c.Online(), id.ID) || slices.Contains(a.c.Online(), id.ID) || !a.c.Settled() {
		t.Fatal("gość liczy się jak serwer")
	}
	// Odłączenie zrywa połączenie i nie wpuszcza ponownie.
	var g store.Guest
	a.c.S.Get(store.KGuest, id.ID, &g)
	g.Revoked = true
	a.c.S.Put(store.Write{Kind: store.KGuest, Key: g.ID, Doc: g})
	wait(t, "zerwanie", y.IsClosed)
	if conn, err := me.dialTLS(ctx, a.id.FP, a.addr, guestLink); err == nil {
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("odłączony wrócił")
		}
	}
}

func TestMergePeers(t *testing.T) {
	x, y, z := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	o := MergePeers([]Peer{{x, "stary"}, {y, "y"}}, GuestNet{Peers: []Peer{{x, "nowy"}, {z, "z"}}, Gone: []string{y}})
	if len(o) != 2 || o[0].Addr != "nowy" || o[1].FP != z {
		t.Fatal(o)
	}
}
