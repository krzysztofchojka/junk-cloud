package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Nowy node, który zna dopiero część plików, nie może uznać reszty kopii za
// brakujące. Po zerwaniu pobierania rusza dalej, a nie od zera.
func TestFirstSync(t *testing.T) {
	old := pullBatch
	pullBatch = 20
	defer func() { pullBatch = old }()
	a := &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32), addr: "127.0.0.1:0"}
	a.start()
	a.c.S.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "a", Cert: a.id.FP, Advertise: a.addr}})
	d1, d2 := a.disk("d1"), a.disk("d2")
	a.c.S.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "x", Encrypt: true, Ack: "all", ChunkSize: 64 << 10,
		Key: crypt.SealBox(a.key, crypt.Random(32), "bucket/x"), Mirror: [][]string{{d1}, {d2}}}})
	wait(t, "bucket", func() bool { _, err := a.e.Bucket("x"); return err == nil })
	const files = 400
	for i := range files {
		a.put("x", fmt.Sprint("plik", i), crypt.Random(4<<10))
	}
	wait(t, "obie kopie", func() bool { a.e.Kick(); s, _ := a.e.Summary(); return s.Missing == 0 })

	tok, err := a.c.Invite(a.addr)
	if err != nil {
		t.Fatal(err)
	}
	b := &node{t: t, dir: t.TempDir(), seed: NewKey()}
	id, _ := LoadIdentity(b.seed)
	r, _, err := Join(context.Background(), id, tok, store.Node{Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	b.key = r.Key
	for i := range r.Nodes {
		r.Nodes[i].Advertise = a.addr
	}
	l, _ := json.Marshal(r.Nodes)
	s, err := store.Open(b.dir+"/db", id.ID)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"nodes": string(l), "full": "0", "bootstrap": "x"} {
		if err := s.LocalSet(k, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	b.start()
	have := func() int64 { return b.c.S.Have(a.id.ID) }
	for end := time.Now().Add(20 * time.Second); have() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("pobieranie nie ruszyło")
		}
	}
	if !b.c.S.Full() {
		if _, err := b.e.Bucket("x"); err == nil {
			t.Error("niepełna lista jest już wystawiona")
		}
		if b.c.Settled() || b.e.Backup(context.Background()) == nil {
			t.Error("niepełna baza dopuszcza naprawę albo kopię zapasową")
		}
	}
	b.stop()
	got := have2(t, b, a.id.ID)
	t.Logf("przerwane przy %d z %d, pełna: %v", got, a.c.S.Seq(), b.c.S.Full())
	if got == 0 || b.c.S.Full() {
		t.Skip("za szybko, żeby przerwać w środku")
	}
	b.start()
	if b.c.S.Full() || have() < got {
		t.Fatal("po restarcie stan pobierania przepadł")
	}
	wait(t, "cała baza", b.c.S.Full)
	wait(t, "b gotowy", b.c.Settled)
	b.e.Kick()
	time.Sleep(3 * time.Second)
	var mine int
	b.c.S.DB.QueryRow(`SELECT COUNT(*) FROM entities WHERE kind='place' AND node=?`, b.id.ID).Scan(&mine)
	if mine != 0 {
		t.Errorf("nowy node wysłał ponownie %d istniejących kopii", mine)
	}
	if m, _ := b.c.S.Objects(); m["x"].N != files {
		t.Errorf("b zna %d plików z %d", m["x"].N, files)
	}
	if b.get("x", "plik7") == nil {
		t.Error("b nie czyta plików")
	}
}

func have2(t *testing.T, n *node, author string) int64 {
	s, err := store.Open(n.dir+"/db", n.id.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return s.Have(author)
}
