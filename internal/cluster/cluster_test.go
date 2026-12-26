package cluster

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

type node struct {
	t    *testing.T
	dir  string
	seed []byte
	key  []byte
	addr string // pusty = brak portów (NAT)
	id   *Identity
	c    *Cluster
	e    *engine.Engine
	stop func()
}

func (n *node) start() {
	n.id, _ = LoadIdentity(n.seed)
	s, err := store.Open(filepath.Join(n.dir, "db"), n.id.ID)
	if err != nil {
		n.t.Fatal(err)
	}
	ca, _ := engine.OpenCache(filepath.Join(n.dir, "cache"), 64<<20)
	n.e = engine.New(s, ca, n.key)
	n.c = &Cluster{ID: n.id, S: s, E: n.e, Key: n.key}
	n.e.Peers = n.c
	s.OnChange = n.e.Changed
	s.OnLocal = func(r []store.Rec) { n.c.Broadcast(r, "") }
	ctx, cancel := context.WithCancel(context.Background())
	var lns []net.Listener
	if n.addr != "" {
		ln, err := net.Listen("tcp", n.addr)
		if err != nil {
			n.t.Fatal(err)
		}
		lns = append(lns, ln)
		n.addr = ln.Addr().String()
	}
	n.c.Start(ctx, lns...)
	if err := n.e.Start(ctx); err != nil {
		n.t.Fatal(err)
	}
	done := false
	n.stop = func() {
		if !done {
			done = true
			cancel()
			n.c.Wait()
			n.e.Wait()
			s.Close()
		}
	}
	n.t.Cleanup(func() { n.stop() })
}

func (n *node) invite(name, addr string) *node {
	tok, err := n.c.Invite(n.addr)
	if err != nil {
		n.t.Fatal(err)
	}
	m := &node{t: n.t, dir: n.t.TempDir(), seed: NewKey(), addr: addr}
	id, _ := LoadIdentity(m.seed)
	r, _, err := Join(context.Background(), id, tok, store.Node{Name: name})
	if err != nil {
		n.t.Fatal(err)
	}
	if _, _, err := Join(context.Background(), id, tok, store.Node{Name: name}); err == nil {
		n.t.Fatal("token zadziałał drugi raz")
	}
	m.key = r.Key
	m.start()
	for _, x := range r.Nodes { // zna tylko zapraszającego, resztę dostanie z bazą
		if x.ID == n.id.ID {
			x.Advertise = n.addr
			m.c.S.Put(store.Write{Kind: store.KNode, Key: x.ID, Doc: x})
		}
	}
	return m
}

func wait(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 300 {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("nie doczekałem się: " + what)
}

func (n *node) disk(name string) string {
	p := n.t.TempDir()
	id := crypt.ID()
	if err := provider.InitLocal(id, p, ""); err != nil {
		n.t.Fatal(err)
	}
	n.c.S.Put(store.Write{Kind: store.KProvider, Key: id, Doc: store.Provider{ID: id, Name: name, Type: "local", Node: n.id.ID, Params: map[string]string{"path": p, "reserve": "1"}}})
	return id
}

func (n *node) put(b, k string, d []byte) {
	n.t.Helper()
	x, err := n.e.Bucket(b)
	if err != nil {
		n.t.Fatal(err)
	}
	if _, _, err := n.e.PutObject(context.Background(), x, k, "", nil, bytes.NewReader(d), nil); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) get(b, k string) []byte {
	x, err := n.e.Bucket(b)
	if err != nil {
		return nil
	}
	t0 := time.Now()
	defer func() { n.t.Logf("get %s: %s", k, time.Since(t0).Round(time.Millisecond)) }()
	_, v, err := n.e.Head(context.Background(), x, k)
	if err != nil {
		n.t.Log("head", err)
		return nil
	}
	r, err := n.e.Open(x, v, 0, v.Size)
	if err != nil {
		return nil
	}
	defer r.Close()
	d, err := io.ReadAll(r)
	if err != nil {
		n.t.Log(err)
		return nil
	}
	return d
}

func TestThreeNodesTwoBehindNAT(t *testing.T) {
	a := &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32), addr: "127.0.0.1:0"}
	a.start()
	a.c.S.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "a", Cert: a.id.FP, Advertise: a.addr}})
	b, c := a.invite("b", ""), a.invite("c", "")
	wait(t, "b widzi c przez a", func() bool { return len(b.c.Online()) == 2 && len(c.c.Online()) == 2 })

	db, dc := b.disk("dysk-b"), c.disk("dysk-c")
	b.c.S.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "x", Encrypt: true, Ack: "all", ChunkSize: 256 << 10, ReadAhead: 2,
		Key: crypt.SealBox(b.key, crypt.Random(32), "bucket/x"), Mirror: [][]string{{db}, {dc}}}})
	wait(t, "bucket wszędzie", func() bool { _, e1 := a.e.Bucket("x"); _, e2 := c.e.Bucket("x"); return e1 == nil && e2 == nil })

	d1 := crypt.Random(900 << 10)
	t0 := time.Now()
	b.put("x", "z-b", d1)
	t.Log("zapis", time.Since(t0))
	// // Ack=all: kopia na dysku C poszła przez pośrednika A
	if !bytes.Equal(c.get("x", "z-b"), d1) || !bytes.Equal(a.get("x", "z-b"), d1) {
		t.Fatal("plik z b nieczytelny u innych")
	}

	// c znika, reszta pisze dalej, c wraca i nadrabia bazę oraz kopie
	c.stop()
	wait(t, "a zauważa brak c", func() bool { return len(a.c.Online()) == 1 })
	bk, _ := b.e.Bucket("x")
	nb := bk.Bucket
	nb.Ack = "safe"
	b.c.S.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: nb})
	d2 := crypt.Random(500 << 10)
	b.put("x", "bez-c", d2)
	c.start()
	wait(t, "c ma plik", func() bool { return bytes.Equal(c.get("x", "bez-c"), d2) })
	wait(t, "druga kopia na dysku c", func() bool {
		b.e.Kick()
		s, _ := b.e.Summary()
		return s.Missing == 0
	})
	wait(t, "identyczne wektory", func() bool {
		va, _ := a.c.S.Vector()
		vb, _ := b.c.S.Vector()
		vc, _ := c.c.S.Vector()
		for k := range va {
			if va[k] != vb[k] || va[k] != vc[k] {
				return false
			}
		}
		return len(va) == 3
	})

	// unieważniony node traci dostęp
	var n store.Node
	a.c.S.Get(store.KNode, c.id.ID, &n)
	n.Revoked = true
	a.c.S.Put(store.Write{Kind: store.KNode, Key: n.ID, Doc: n})
	wait(t, "c wyrzucony", func() bool { return len(c.c.Online()) == 0 })
	time.Sleep(6 * time.Second)
	if len(c.c.Online()) != 0 {
		t.Fatal("unieważniony node wrócił")
	}
}

func TestStrangerRejected(t *testing.T) {
	a := &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32), addr: "127.0.0.1:0"}
	a.start()
	id, _ := LoadIdentity(NewKey())
	s := &Cluster{ID: id}
	conn, err := s.dialTLS(context.Background(), a.id.FP, a.addr, "ctl ")
	if err == nil {
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
			t.Fatal("obcy node nie został rozłączony", err)
		}
	}
	if _, err := s.dialTLS(context.Background(), id.FP, a.addr, "ctl "); err == nil {
		t.Fatal("podmieniony serwer przeszedł")
	}
}
