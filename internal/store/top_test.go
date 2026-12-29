package store

import (
	"path/filepath"
	"testing"
)

// Start czyta tylko ostatni wpis każdego autora; wynik ma być taki jak z całej tabeli.
func TestTopHLC(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.db")
	s, err := Open(p, "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"x", "y", "x"} {
		if err := s.Put(Write{Kind: KFav, Key: k, Doc: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	far := s.hlc + 1000
	if err := s.ApplyRemote([]Rec{{Kind: KFav, Key: "z", Node: "b", Seq: 1, HLC: far, Doc: []byte(`1`)},
		{Kind: KFav, Key: "w", Node: "c", Seq: 7, HLC: 5, Doc: []byte(`1`)}}, map[string]int64{"b": 1, "c": 7}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(p, "a"); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var all int64
	if err := s.DB.QueryRow(`SELECT MAX(hlc) FROM entities`).Scan(&all); err != nil || all != far || s.hlc != far {
		t.Fatal(err, "z tabeli", all, "po starcie", s.hlc, "ma być", far)
	}
}
