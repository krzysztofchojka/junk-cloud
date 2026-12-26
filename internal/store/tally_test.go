package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
)

// Zestawienie liczników z pełnym przeliczeniem tabel; wynik ma być pusty.
const tallyDiff = `
WITH want AS (
  SELECT 'obj' k,bucket a,'' b,COUNT(*) n,SUM(size) s FROM objects WHERE tomb=0 GROUP BY bucket
  UNION ALL SELECT 'place',provider,'',COUNT(*),SUM(size) FROM places GROUP BY provider
  UNION ALL SELECT 'cover',bucket,provs,COUNT(*),SUM(size) FROM (SELECT bucket,MAX(size) size,` + provsOf + `c.chunk ORDER BY provider)) provs
    FROM chunks c GROUP BY chunk,bucket) GROUP BY bucket,provs),
have AS (SELECT kind,a,b,n,bytes FROM tally WHERE n<>0 OR bytes<>0)
SELECT COUNT(*) FROM (SELECT * FROM (SELECT * FROM want EXCEPT SELECT * FROM have) UNION ALL SELECT * FROM (SELECT * FROM have EXCEPT SELECT * FROM want))`

func checkTally(t *testing.T, s *Store) {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(tallyDiff).Scan(&n); err != nil || n != 0 {
		t.Fatalf("liczniki nie zgadzają się z danymi: %d różnic, %v", n, err)
	}
}

func churn(t *testing.T, s *Store, r *rand.Rand, steps int) {
	t.Helper()
	var ws []Write
	for i := range steps {
		c := fmt.Sprintf("%032d", r.Intn(12))
		vid := fmt.Sprintf("v%d", r.Intn(20))
		b := fmt.Sprintf("b%d", r.Intn(2))
		v := Version{Bucket: b, Key: fmt.Sprint(r.Intn(6)), Size: int64(r.Intn(99)), MTime: s.Now()}
		w := Write{Kind: KPlace, Key: PlaceKey(c, fmt.Sprintf("p%d", r.Intn(4)))}
		switch r.Intn(6) {
		case 0: // usunięcie kopii
		case 1, 2:
			w.Doc = Place{Blob: "x", Len: int64(1 + r.Intn(50))}
		case 3:
			v.Tomb = true
			w = Write{KVersion, vid, v}
		case 4:
			v.Purged = true
			w = Write{KVersion, vid, v}
		case 5:
			v.Chunks = []Chunk{{ID: c, Sealed: 7}, {ID: fmt.Sprintf("%032d", r.Intn(12)), Sealed: 7}}
			w = Write{KVersion, vid, v}
		}
		if ws = append(ws, w); i%10 < 9 {
			continue
		}
		if err := s.Put(ws...); err != nil {
			t.Fatal(err)
		}
		ws = nil
		checkTally(t, s)
	}
}

func TestTally(t *testing.T) {
	a, b := open(t, "a"), open(t, "b")
	r := rand.New(rand.NewSource(1))
	churn(t, a, r, 1200)
	pull(t, b, a)
	checkTally(t, b)
}

// Baza ze starszej wersji dostaje liczniki przy pierwszym otwarciu.
func TestTallyUpgrade(t *testing.T) {
	p := filepath.Join(t.TempDir(), "db")
	s, err := Open(p, "a")
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(2))
	churn(t, s, r, 300)
	for _, x := range []string{"objects_ai", "objects_ad", "chunks_ai", "chunks_ad", "places_ai", "places_ad", "places_au"} {
		if _, err := s.w.Exec(`DROP TRIGGER ` + x); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.w.Exec(`DROP TABLE cover; DROP TABLE tally; PRAGMA user_version=0`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 {
		if s, err = Open(p, "a"); err != nil {
			t.Fatal(err)
		}
		checkTally(t, s)
		churn(t, s, r, 100)
		s.Close()
	}
}

// Odbiorca, który utknął w połowie, nie może blokować skracania WAL.
func TestSinceKeepsWALFree(t *testing.T) {
	a, b := open(t, "a"), open(t, "b")
	var ws []Write
	for i := range 3 * sincePage / 2 {
		ws = append(ws, Write{KFav, fmt.Sprintf("%04d", i), []string{"x"}})
	}
	a.Put(ws...)
	n := 0
	var recs []Rec
	vec, err := a.Since(context.Background(), nil, func(r Rec) error {
		recs = append(recs, r)
		if n++; n == 10 {
			a.Put(Write{KFav, "1200", []string{"zmiana w trakcie"}}, Write{KFav, "0700", []string{"y"}})
			var busy, log, done int
			if err := a.w.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &done); err != nil || busy != 0 {
				t.Fatal("WAL zablokowany", busy, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.ApplyRemote(recs, vec); err != nil {
		t.Fatal(err)
	}
	pull(t, b, a) // zmiana w trakcie dochodzi następnym razem
	count := func(s *Store) (n int, sum sql.NullString) {
		s.DB.QueryRow(`SELECT COUNT(*),group_concat(key||hlc||doc) FROM (SELECT * FROM entities ORDER BY key)`).Scan(&n, &sum)
		return
	}
	na, sa := count(a)
	nb, sb := count(b)
	if na != nb || sa != sb {
		t.Fatal("bazy się różnią", na, nb)
	}
}
