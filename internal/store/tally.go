package store

import (
	"database/sql"
	"strings"
)

// Liczniki. Wyzwalacze poprawiają je w tej samej transakcji co dane, więc sumy
// są zawsze dokładne, a odczyt trwa tyle samo przy tysiącu i przy milionach plików.
//
// cover: na których dyskach leży kawałek (provs: posortowane ID po przecinku).
// tally: obj(bucket), place(dysk) i cover(bucket, zestaw dysków).
//
// W wyzwalaczach nie ma UPSERT, bo "OR IGNORE" zewnętrznego polecenia
// zmieniłoby jego działanie.
const provsOf = `(SELECT COALESCE(group_concat(provider,','),'') FROM (SELECT provider FROM places WHERE chunk=`

const tallySchema = `
CREATE TABLE cover(
  chunk TEXT NOT NULL, bucket TEXT NOT NULL, size INTEGER NOT NULL, provs TEXT NOT NULL, PRIMARY KEY(chunk,bucket)) WITHOUT ROWID;
CREATE TABLE tally(
  kind TEXT NOT NULL, a TEXT NOT NULL, b TEXT NOT NULL, n INTEGER NOT NULL, bytes INTEGER NOT NULL, PRIMARY KEY(kind,a,b)) WITHOUT ROWID;

INSERT INTO cover SELECT chunk,bucket,MAX(size),` + provsOf + `c.chunk ORDER BY provider)) FROM chunks c GROUP BY chunk,bucket;
CREATE INDEX cover_set ON cover(bucket,provs);
INSERT INTO tally SELECT 'obj',bucket,'',COUNT(*),SUM(size) FROM objects WHERE tomb=0 GROUP BY bucket;
INSERT INTO tally SELECT 'place',provider,'',COUNT(*),SUM(size) FROM places GROUP BY provider;
INSERT INTO tally SELECT 'cover',bucket,provs,COUNT(*),SUM(size) FROM cover GROUP BY bucket,provs;

CREATE TRIGGER objects_ai AFTER INSERT ON objects WHEN NEW.tomb=0 BEGIN
  INSERT OR IGNORE INTO tally VALUES('obj',NEW.bucket,'',0,0);
  UPDATE tally SET n=n+1,bytes=bytes+NEW.size WHERE kind='obj' AND a=NEW.bucket AND b='';
END;
CREATE TRIGGER objects_ad AFTER DELETE ON objects WHEN OLD.tomb=0 BEGIN
  UPDATE tally SET n=n-1,bytes=bytes-OLD.size WHERE kind='obj' AND a=OLD.bucket AND b='';
END;

CREATE TRIGGER chunks_ai AFTER INSERT ON chunks BEGIN
  INSERT OR IGNORE INTO cover VALUES(NEW.chunk,NEW.bucket,NEW.size,` + provsOf + `NEW.chunk ORDER BY provider)));
END;
CREATE TRIGGER chunks_ad AFTER DELETE ON chunks BEGIN
  DELETE FROM cover WHERE chunk=OLD.chunk AND bucket=OLD.bucket
    AND NOT EXISTS(SELECT 1 FROM chunks WHERE chunk=OLD.chunk AND bucket=OLD.bucket);
END;

CREATE TRIGGER places_ai AFTER INSERT ON places BEGIN
  INSERT OR IGNORE INTO tally VALUES('place',NEW.provider,'',0,0);
  UPDATE tally SET n=n+1,bytes=bytes+NEW.size WHERE kind='place' AND a=NEW.provider AND b='';
  UPDATE cover SET provs=` + provsOf + `NEW.chunk ORDER BY provider)) WHERE chunk=NEW.chunk;
END;
CREATE TRIGGER places_ad AFTER DELETE ON places BEGIN
  UPDATE tally SET n=n-1,bytes=bytes-OLD.size WHERE kind='place' AND a=OLD.provider AND b='';
  UPDATE cover SET provs=` + provsOf + `OLD.chunk ORDER BY provider)) WHERE chunk=OLD.chunk;
END;
CREATE TRIGGER places_au AFTER UPDATE OF size ON places BEGIN
  UPDATE tally SET bytes=bytes+NEW.size-OLD.size WHERE kind='place' AND a=NEW.provider AND b='';
END;

CREATE TRIGGER cover_ai AFTER INSERT ON cover BEGIN
  INSERT OR IGNORE INTO tally VALUES('cover',NEW.bucket,NEW.provs,0,0);
  UPDATE tally SET n=n+1,bytes=bytes+NEW.size WHERE kind='cover' AND a=NEW.bucket AND b=NEW.provs;
END;
CREATE TRIGGER cover_ad AFTER DELETE ON cover BEGIN
  UPDATE tally SET n=n-1,bytes=bytes-OLD.size WHERE kind='cover' AND a=OLD.bucket AND b=OLD.provs;
END;
CREATE TRIGGER cover_au AFTER UPDATE OF provs ON cover WHEN NEW.provs<>OLD.provs BEGIN
  UPDATE tally SET n=n-1,bytes=bytes-OLD.size WHERE kind='cover' AND a=OLD.bucket AND b=OLD.provs;
  INSERT OR IGNORE INTO tally VALUES('cover',NEW.bucket,NEW.provs,0,0);
  UPDATE tally SET n=n+1,bytes=bytes+NEW.size WHERE kind='cover' AND a=NEW.bucket AND b=NEW.provs;
END;
PRAGMA user_version=1;
`

// addTally raz zakłada liczniki w bazie ze starszej wersji. Starszy program
// na tej bazie nadal je aktualizuje, bo wyzwalacze są jej częścią.
func addTally(w *sql.DB) error {
	var v int
	if err := w.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v >= 1 {
		return err
	}
	t, err := w.Begin()
	if err != nil {
		return err
	}
	defer t.Rollback()
	if _, err := t.Exec(tallySchema); err != nil {
		return err
	}
	return t.Commit()
}

// Count to liczba i suma rozmiarów.
type Count struct{ N, Bytes int64 }

func (s *Store) counts(kind string) (map[string]Count, error) {
	rows, err := s.DB.Query(`SELECT a,n,bytes FROM tally WHERE kind=? AND n>0`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]Count{}
	for rows.Next() {
		var k string
		var c Count
		if err := rows.Scan(&k, &c.N, &c.Bytes); err != nil {
			return nil, err
		}
		m[k] = c
	}
	return m, rows.Err()
}

// Objects liczy pliki w każdym buckecie.
func (s *Store) Objects() (map[string]Count, error) { return s.counts("obj") }

// Stored liczy kawałki na każdym dysku.
func (s *Store) Stored() (map[string]Count, error) { return s.counts("place") }

// StoredOn liczy kawałki na jednym dysku.
func (s *Store) StoredOn(prov string) (c Count, err error) {
	err = s.DB.QueryRow(`SELECT n,bytes FROM tally WHERE kind='place' AND a=? AND b=''`, prov).Scan(&c.N, &c.Bytes)
	if err == sql.ErrNoRows {
		err = nil
	}
	return
}

// CoverSet to kawałki bucketu leżące na dokładnie tych samych dyskach.
type CoverSet struct {
	Bucket string
	Key    string // wartość cover.provs
	Provs  []string
	Count
}

// On mówi, czy choć jedna kopia leży na którymś z podanych dysków.
func (c *CoverSet) On(ids []string) bool {
	for _, p := range c.Provs {
		for _, id := range ids {
			if p == id {
				return true
			}
		}
	}
	return false
}

// Cover zwraca zestawy dysków w buckecie ("" = we wszystkich).
func (s *Store) Cover(bucket string) ([]CoverSet, error) {
	q, a := `SELECT a,b,n,bytes FROM tally WHERE kind='cover' AND n>0`, []any{}
	if bucket != "" {
		q, a = q+` AND a=?`, append(a, bucket)
	}
	rows, err := s.DB.Query(q, a...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var o []CoverSet
	for rows.Next() {
		var c CoverSet
		if err := rows.Scan(&c.Bucket, &c.Key, &c.N, &c.Bytes); err != nil {
			return nil, err
		}
		if c.Key != "" {
			c.Provs = strings.Split(c.Key, ",")
		}
		o = append(o, c)
	}
	return o, rows.Err()
}
