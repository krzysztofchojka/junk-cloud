package vault

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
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
	extra := secondDisk(t, a, b, v, gid.ID, r.Provider)
	a.stop()
	if u, err := b.c.Driver(gid.ID, extra).Ping(ctx); err != nil || u.Limit != 3<<30 {
		t.Fatal("drugi dysk po awarii", u, err)
	}
	start := time.Now()
	rw("po awarii pierwszego", "data/aa/dwa")
	t.Logf("po awarii serwera zapis i odczyt w %s", time.Since(start).Round(time.Millisecond))
	if g, err := disk.Get(ctx, "data/aa/jeden", "", 0, 10); err != nil {
		t.Fatal("stare dane", err)
	} else {
		g.Close()
	}
}

// Drugi dysk bez zaproszenia: widać go na obu serwerach i na koncie znajomego.
func secondDisk(t *testing.T, a, b *server, v *Vault, gid, first string) string {
	t.Helper()
	ctx := context.Background()
	soon := func(what string, f func() error) { // serwer przyjmuje zmianę raz na kilka sekund
		t.Helper()
		var err error
		wait(t, what, func() bool {
			if err = f(); err != nil && !strings.Contains(err.Error(), "za kilka sekund") {
				t.Fatal(what, err)
			}
			return err == nil
		})
	}
	foreign := crypt.ID()
	a.s.Put(store.Write{Kind: store.KProvider, Key: foreign, Doc: store.Provider{ID: foreign, Name: "tajny", Type: "local", Node: a.id.ID, Params: map[string]string{"path": "/x"}}},
		store.Write{Kind: store.KProvider, Key: "x", Doc: store.Provider{ID: "x", Name: "kolega: backup", Type: "s3", State: "dead"}},
		store.Write{Kind: store.KUser, Key: "jan", Doc: store.User{Name: "jan", Role: store.Friend, Grants: []store.Grant{{Provider: first, Own: true}}}},
		store.Write{Kind: store.KUser, Key: "ola", Doc: store.User{Name: "ola", Role: store.Friend, Grants: []store.Grant{{Provider: first, Max: 5}}}})
	wait(t, "synchronizacja", func() bool { var u store.User; return b.s.Get(store.KUser, "ola", &u) == nil })
	for _, q := range []cluster.DiskReq{{Op: "add", ID: foreign, Name: "a"}, {Op: "leave", ID: foreign}, {Op: "stay", ID: foreign}, {Op: "add", ID: "x", Name: "a"},
		{Op: "add", ID: crypt.ID(), Name: "a\nb"}, {Op: "add", ID: crypt.ID(), Name: strings.Repeat("a", 31)}, {Op: "zło", ID: crypt.ID()}, {Op: "leave", ID: first}} {
		if r, err := v.guest.AskDisk(ctx, q); err == nil || r.Name != "" {
			t.Fatal("przepuścił", q, r)
		} else if strings.Contains(err.Error(), "tajny") {
			t.Fatal("wyciek", err)
		}
	}
	p2 := t.TempDir()
	if err := v.AddDisk(ctx, "backup", p2, 3<<30); err == nil || !strings.Contains(err.Error(), "tym samym dysku") {
		t.Fatal(err)
	}
	old := device
	t.Cleanup(func() { device = old })
	device = func(p string) (uint64, error) { return uint64(len(p)<<8 | int(p[len(p)-1])), nil } // foldery testu udają osobne dyski
	soon("dodanie", func() error { return v.AddDisk(ctx, "backup", p2, 3<<30) })
	ds := v.View().Disks
	if len(ds) != 2 || ds[1].Name != "kolega: backup (2)" || ds[1].Main || ds[1].Quota != 3<<30 || !ds[0].Main {
		t.Fatalf("%+v", ds)
	}
	id := ds[1].ID
	for _, s := range []*server{a, b} {
		wait(t, "dysk na serwerze "+s.c.Name, func() bool { h := s.e.ProvLive(id); return h.State == "online" && h.Usage.Limit == 3<<30 })
		var jan, ola store.User
		s.s.Get(store.KUser, "jan", &jan)
		s.s.Get(store.KUser, "ola", &ola)
		if g, ok := jan.Grant(id); !ok || !g.Own || len(ola.Grants) != 1 {
			t.Fatal("dostęp do nowego dysku", jan.Grants, ola.Grants)
		}
	}
	d := a.c.Driver(gid, id)
	if _, err := d.Put(ctx, "data/aa/dwa", 3, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("abc")), nil }); err != nil {
		t.Fatal(err)
	}
	if x := v.View().Disks; x[1].Files != 1 || x[1].Used != 3 || len(files(p2)) < 1 {
		t.Fatalf("%+v", x)
	}
	// Uszkodzony drugi dysk nie rusza pierwszego.
	os.Rename(p2, p2+"-x")
	if _, err := d.Ping(ctx); err == nil {
		t.Fatal("brak dysku niezauważony")
	}
	if _, err := a.c.Driver(gid, first).Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if x := v.View().Disks; x[0].Error != "" || x[1].Error == "" {
		t.Fatalf("%+v", x)
	}
	os.Rename(p2+"-x", p2)
	// Dysk w buckecie nie znika, tylko przestaje przyjmować; potem wraca.
	bk := store.Bucket{Name: "b", Encrypt: true, Mirror: [][]string{{id}}}
	a.s.Put(store.Write{Kind: store.KBucket, Key: "b", Doc: bk})
	wait(t, "bucket", func() bool { var q store.Bucket; return b.s.Get(store.KBucket, "b", &q) == nil })
	state := func() string { var q store.Provider; a.s.Get(store.KProvider, id, &q); return q.State }
	soon("wycofanie", func() error {
		gone, err := v.LeaveDisk(ctx, id, true)
		if gone {
			t.Fatal("zniknął używany dysk")
		}
		return err
	})
	wait(t, "tylko odczyt", func() bool { return state() == "readonly" && v.View().Disks[1].Leaving })
	soon("powrót", func() error { _, err := v.LeaveDisk(ctx, id, false); return err })
	wait(t, "znowu działa", func() bool { return state() == "" && !v.View().Disks[1].Leaving })
	// Restart zna oba dyski, a wycofany pusty znika z sieci i z listy.
	if x, err := Open(v.dir, v.guest.ID, ""); err != nil || len(x.drives) != 2 {
		t.Fatal(err)
	}
	p3 := t.TempDir()
	device = func(p string) (uint64, error) { return map[string]uint64{p3: 1}[p], nil }
	soon("trzeci dysk", func() error { return v.AddDisk(ctx, "trzeci", p3, 1<<30) })
	three := v.View().Disks[2].ID
	wait(t, "trzeci w sieci", func() bool {
		var q store.Provider
		return a.s.Get(store.KProvider, three, &q) == nil && b.s.Get(store.KProvider, three, &q) == nil
	})
	soon("wycofanie pustego", func() error {
		gone, err := v.LeaveDisk(ctx, three, true)
		if err == nil && !gone {
			t.Fatal("pusty dysk został")
		}
		return err
	})
	wait(t, "bez trzeciego", func() bool {
		var q store.Provider
		return a.s.Get(store.KProvider, three, &q) != nil && len(v.View().Disks) == 2
	})
	return id
}
