package vault

import (
	"bytes"
	"context"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

type server struct {
	id   *cluster.Identity
	c    *cluster.Cluster
	s    *store.Store
	e    *engine.Engine
	addr string
	stop func()
}

func newServer(t *testing.T, name string, key []byte) *server {
	id, _ := cluster.LoadIdentity(cluster.NewKey())
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), id.ID)
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := engine.OpenCache(filepath.Join(t.TempDir(), "cache"), 64<<20)
	e := engine.New(s, cache, key)
	c := &cluster.Cluster{ID: id, S: s, E: e, Key: key, Name: name, Version: "0.8.0"}
	e.Peers, s.OnChange = c, e.Changed
	s.OnLocal = func(r []store.Rec) { c.Broadcast(r, "") }
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	x := &server{id: id, c: c, s: s, e: e, addr: ln.Addr().String()}
	s.Put(store.Write{Kind: store.KNode, Key: id.ID, Doc: store.Node{ID: id.ID, Name: name, Cert: id.FP, Advertise: x.addr}})
	c.Start(ctx, ln)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	off := false
	x.stop = func() {
		if !off {
			off = true
			cancel()
			c.Wait()
			e.Wait()
			s.Close()
		}
	}
	t.Cleanup(x.stop)
	return x
}

// Skarbiec za NAT-em i dwa serwery: najpierw widzi go tylko pierwszy (drugi
// chodzi przez pośrednika), potem oba, a na końcu pierwszy znika.
func TestServerDies(t *testing.T) {
	ctx := context.Background()
	key := crypt.Random(32)
	a, b := newServer(t, "a", key), newServer(t, "b", key)
	// Sieć z dwóch serwerów: każdy zna klucz drugiego.
	a.s.Put(store.Write{Kind: store.KNode, Key: b.id.ID, Doc: store.Node{ID: b.id.ID, Name: "b", Cert: b.id.FP, Advertise: b.addr}})
	b.s.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "a", Cert: a.id.FP, Advertise: a.addr}})
	wait(t, "sieć", func() bool { return len(a.c.Online()) == 1 && len(b.c.Online()) == 1 })

	gid, _ := cluster.LoadIdentity(cluster.NewKey())
	tok, _ := a.c.InviteGuest(a.addr, "kolega", "")
	r, err := cluster.JoinGuest(ctx, gid, tok)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Create(dir, Settings{Name: r.Name, Provider: r.Provider, Path: t.TempDir(), Quota: 2 << 30, Peers: r.Peers}); err != nil {
		t.Fatal(err)
	}
	v, err := Open(dir, gid, "0.8.0")
	if err != nil {
		t.Fatal(err)
	}
	v.Updates(update.NewTarget(dir, "0.8.0", func() { t.Error("program podmieniony bez podpisu") }))
	vctx, vstop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { v.Run(vctx); close(done) }()
	t.Cleanup(func() { vstop(); <-done })

	st := func() cluster.PeerStatus { return b.c.GuestStatus()[gid.ID] }
	wait(t, "skarbiec przez pośrednika", func() bool { return st().Via == a.id.ID && st().Version == "0.8.0" && st().Platform != "" })
	disk := b.c.Driver(gid.ID, r.Provider)
	rw := func(what, blob string) {
		t.Helper()
		c, f := context.WithTimeout(ctx, 10*time.Second)
		defer f()
		x := crypt.Random(300 << 10)
		if _, err := disk.Put(c, blob, int64(len(x)), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(x)), nil }); err != nil {
			t.Fatal(what, err)
		}
		g, err := disk.Get(c, blob, "", 0, int64(len(x)))
		if err != nil {
			t.Fatal(what, err)
		}
		defer g.Close()
		if y, _ := io.ReadAll(g); !bytes.Equal(x, y) {
			t.Fatal(what, "inna treść")
		}
	}
	rw("przez pośrednika", "data/aa/jeden")
	// Serwer nie wciśnie skarbcowi niczego bez podpisu, także przez pośrednika.
	if err := b.c.SendUpdate(ctx, gid.ID, []byte(`{"release":"e30=","sig":"AAAA"}`+"\nzło")); err == nil || !strings.Contains(err.Error(), "podpis") {
		t.Fatal(err)
	}
	if err := v.SetManual(true); err != nil {
		t.Fatal(err)
	}
	if err := b.c.SendUpdate(ctx, gid.ID, []byte("x")); err == nil || !strings.Contains(err.Error(), "nie przyjmuje") {
		t.Fatal(err)
	}
	wait(t, "wyłączone aktualizacje", func() bool { return st().Platform == "" })

	v.change(func(s *Settings) { s.Peers = append(s.Peers, cluster.Peer{FP: b.id.FP, Addr: b.addr}) })
	wait(t, "oba serwery naraz", func() bool { return st().Online && st().Via == "" && a.c.GuestStatus()[gid.ID].Online })
	a.stop()
	start := time.Now()
	rw("po awarii pierwszego", "data/aa/dwa")
	t.Logf("po awarii serwera zapis i odczyt w %s", time.Since(start).Round(time.Millisecond))
	if g, err := disk.Get(ctx, "data/aa/jeden", "", 0, 10); err != nil {
		t.Fatal("stare dane", err)
	} else {
		g.Close()
	}
}
