package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T, n string) *Store {
	s, err := Open(filepath.Join(t.TempDir(), "db"), n)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func pull(t *testing.T, dst, src *Store) {
	have, _ := dst.Vector()
	var recs []Rec
	vec, err := src.Since(context.Background(), have, func(r Rec) error { recs = append(recs, r); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.ApplyRemote(recs, vec); err != nil {
		t.Fatal(err)
	}
}

func ver(s *Store, key string, size int64) Write {
	id := strings.Repeat("0", 32-len(s.Node)) + s.Node
	return Write{KVersion, s.Node + key + string(rune('0'+size)), Version{Bucket: "b", Key: key, Size: size, MTime: s.Now(), Chunks: []Chunk{{ID: id, Sealed: size}}}}
}

func TestConverge(t *testing.T) {
	a, b, c := open(t, "a"), open(t, "b"), open(t, "c")
	a.Put(ver(a, "x", 1))
	b.Put(ver(b, "x", 2)) // równoczesny zapis, późniejszy wygrywa
	a.Put(Write{KBucket, "b", Bucket{Name: "stary"}})
	pull(t, c, a)
	pull(t, c, b) // c przekazuje dane a<->b
	pull(t, a, c)
	pull(t, b, c)
	for _, s := range []*Store{a, b, c} {
		_, v, err := s.Head("b", "x")
		if err != nil || v.Size != 2 {
			t.Fatalf("%s: %v %v", s.Node, v, err)
		}
		var n int
		s.DB.QueryRow(`SELECT COUNT(*) FROM versions`).Scan(&n)
		if n != 2 {
			t.Fatal("przegrana wersja powinna zostać", n)
		}
	}
	b.Put(Write{KBucket, "b", nil})
	pull(t, a, b)
	if a.Get(KBucket, "b", &Bucket{}) != ErrNotFound {
		t.Fatal("usunięcie nie doszło")
	}
	pull(t, c, a)
	va, _ := a.Vector()
	vc, _ := c.Vector()
	if va["b"] != vc["b"] || va["a"] != vc["a"] {
		t.Fatal("wektory", va, vc)
	}
}

func TestPushGapAndList(t *testing.T) {
	a, b := open(t, "a"), open(t, "b")
	var got [][]Rec
	a.OnLocal = func(r []Rec) { got = append(got, r) }
	for i, k := range []string{"d/1", "d/2", "e", "ż"} {
		a.Put(ver(a, k, int64(i+1)))
	}
	if ok, _, _ := b.ApplyPush(got[1]); ok {
		t.Fatal("luka powinna być wykryta")
	}
	pull(t, b, a)
	if ok, _, _ := b.ApplyPush(got[3]); !ok {
		t.Fatal("powtórka powinna przejść")
	}
	l, err := b.ListAfter("b", "d/", "", 10)
	if err != nil || len(l) != 2 {
		t.Fatal(l, err)
	}
	if l, _ = b.ListAfter("b", "", "e", 10); len(l) != 1 || l[0].Key != "ż" {
		t.Fatal(l)
	}
	if l, _ = b.ListAfter("b", "ż", "", 10); len(l) != 1 {
		t.Fatal("prefiks spoza ASCII", l)
	}
}
