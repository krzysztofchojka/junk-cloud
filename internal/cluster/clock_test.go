package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

func pair(t *testing.T) (a, b *node) {
	a = &node{t: t, dir: t.TempDir(), seed: NewKey(), key: crypt.Random(32), addr: "127.0.0.1:0"}
	a.start()
	a.c.S.Put(store.Write{Kind: store.KNode, Key: a.id.ID, Doc: store.Node{ID: a.id.ID, Name: "a", Cert: a.id.FP, Advertise: a.addr}})
	b = a.invite("b", "")
	d := a.disk("dysk-a")
	a.c.S.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "x", Encrypt: true, Ack: "safe", ChunkSize: 256 << 10,
		Key: crypt.SealBox(a.key, crypt.Random(32), "bucket/x"), Mirror: [][]string{{d}}}})
	wait(t, "bucket i powitania", func() bool {
		_, err := b.e.Bucket("x")
		return err == nil && a.greeted() && b.greeted()
	})
	return
}

func (n *node) greeted() bool {
	n.c.mu.Lock()
	defer n.c.mu.Unlock()
	for _, p := range n.c.peers {
		return p.clock == same && p.hello.Acks
	}
	return false
}

func (n *node) peer(id string) *peer { n.c.mu.Lock(); defer n.c.mu.Unlock(); return n.c.peers[id] }

// Po odpowiedzi "zapisane" plik zna już drugi serwer, bez żadnego czekania.
func TestSavedMeansKnownElsewhere(t *testing.T) {
	a, b := pair(t)
	t0 := time.Now()
	for i := range 30 {
		k := "p" + strings.Repeat("i", i)
		a.put("x", k, []byte("dane"))
		if _, _, err := b.c.S.Head("x", k); err != nil {
			t.Fatal(k, "nieznany drugiemu serwerowi", err)
		}
	}
	t.Log("30 zapisów po kolei:", time.Since(t0))

	// Zawieszony sąsiad wstrzymuje najwyżej jeden zapis, potem na niego nie czekamy.
	p := a.peer(b.id.ID)
	freeze := func(f func()) {
		b.c.S.Tx(func(*sql.Tx) error { f(); return nil })
	}
	freeze(func() {
		t0 = time.Now()
		a.put("x", "zawieszony", []byte("dane"))
		if d := time.Since(t0); d < confirmWait || d > confirmWait+2*time.Second {
			t.Fatal("zapis przy zawieszonym sąsiedzie", d)
		}
		t0 = time.Now()
		a.put("x", "nastepny", []byte("dane"))
		if d := time.Since(t0); d > time.Second {
			t.Fatal("kolejny zapis też czekał", d)
		}
	})
	wait(t, "sąsiad nadrobił", func() bool { a.c.mu.Lock(); defer a.c.mu.Unlock(); return !p.lag })
	b.stop()
	t0 = time.Now()
	a.put("x", "sam", []byte("dane"))
	if d := time.Since(t0); d > confirmWait+2*time.Second {
		t.Fatal("zapis bez sąsiada trwał", d)
	}
}

func TestFutureRecordsAreRefused(t *testing.T) {
	a, b := pair(t)
	far := time.Now().Add(365*24*time.Hour).UnixMilli() << 16
	// Node ze starą wersją i zepsutym zegarem: wpis dochodzi przez /push i przez /since.
	vec, _ := b.c.S.Vector()
	doc, _ := json.Marshal(store.Bucket{Name: "zly"})
	r := store.Rec{Kind: store.KBucket, Key: "zly", Node: b.id.ID, Seq: vec[b.id.ID] + 1, HLC: far, Doc: doc}
	body, _ := json.Marshal([]store.Rec{r})
	if rs, err := b.c.call(context.Background(), a.id.ID, "ctl", "POST", "/push", bytes.NewReader(body), int64(len(body))); err == nil {
		rs.Body.Close()
		t.Fatal("push przyjęty")
	}
	if err := b.c.S.ApplyRemote([]store.Rec{r}, map[string]int64{b.id.ID: r.Seq}); err != nil {
		t.Fatal(err)
	}
	h, _ := b.c.S.Vector()
	if err := a.c.pullIfBehind(context.Background(), b.id.ID, h); err != nil {
		t.Fatal(err)
	}
	if a.c.S.Get(store.KBucket, "zly", &store.Bucket{}) == nil && !a.sane("zly") {
		t.Fatal("pobrany wpis z przyszłości")
	}
	if a.c.S.Now() > time.Now().Add(store.MaxAhead).UnixMilli()<<16 {
		t.Fatal("czas sieci przestawiony")
	}
	// Zegary się zgadzają, więc b sam poprawia swoje wpisy i a je dostaje.
	wait(t, "poprawiony wpis", func() bool { return a.sane("zly") && b.sane("zly") })
	a.put("x", "po", []byte("dane"))
	b.c.S.Put(store.Write{Kind: store.KBucket, Key: "zly"})
	wait(t, "dalsze zmiany", func() bool { return a.c.S.Get(store.KBucket, "zly", &store.Bucket{}) == store.ErrNotFound })
}

func (n *node) sane(key string) bool {
	var h int64
	n.c.S.DB.QueryRow(`SELECT hlc FROM entities WHERE kind=? AND key=?`, store.KBucket, key).Scan(&h)
	return h > 0 && h <= time.Now().Add(store.MaxAhead).UnixMilli()<<16
}
