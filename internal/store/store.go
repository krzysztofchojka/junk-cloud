// Package store to lokalna baza SQLite i replikowane rekordy klastra.
//
// Replikacja: każdy rekord (kind,key) ma autora, numer w jego dzienniku i czas
// HLC. Wygrywa większe (hlc,node). Node'y wymieniają wektory "od kogo mam do
// którego numeru" i dosyłają tylko nowsze rekordy.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS local(k TEXT PRIMARY KEY, v BLOB) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS vector(node TEXT PRIMARY KEY, seq INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS entities(
  kind TEXT NOT NULL, key TEXT NOT NULL, node TEXT NOT NULL, seq INTEGER NOT NULL,
  hlc INTEGER NOT NULL, del INTEGER NOT NULL DEFAULT 0, doc BLOB, PRIMARY KEY(kind,key)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ent_seq ON entities(node,seq);
CREATE TABLE IF NOT EXISTS versions(
  vid TEXT PRIMARY KEY, bucket TEXT NOT NULL, key TEXT NOT NULL, hlc INTEGER NOT NULL,
  size INTEGER NOT NULL, etag TEXT NOT NULL, mtime INTEGER NOT NULL, tomb INTEGER NOT NULL) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ver_key ON versions(bucket,key,hlc DESC,vid DESC);
CREATE TABLE IF NOT EXISTS objects(
  bucket TEXT NOT NULL, key TEXT NOT NULL, vid TEXT NOT NULL, size INTEGER NOT NULL,
  etag TEXT NOT NULL, mtime INTEGER NOT NULL, tomb INTEGER NOT NULL, PRIMARY KEY(bucket,key)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS chunks(
  chunk TEXT NOT NULL, vid TEXT NOT NULL, bucket TEXT NOT NULL, size INTEGER NOT NULL, PRIMARY KEY(chunk,vid)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS chunk_vid ON chunks(vid);
CREATE TABLE IF NOT EXISTS places(
  chunk TEXT NOT NULL, provider TEXT NOT NULL, size INTEGER NOT NULL, doc BLOB NOT NULL, PRIMARY KEY(chunk,provider)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS place_prov ON places(provider);
CREATE INDEX IF NOT EXISTS place_blob ON places(provider,json_extract(CAST(doc AS TEXT),'$.blob'));
CREATE TABLE IF NOT EXISTS packing(provider TEXT NOT NULL, blob TEXT NOT NULL, PRIMARY KEY(provider,blob)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS delq(
  provider TEXT NOT NULL, blob TEXT NOT NULL, rid TEXT NOT NULL, PRIMARY KEY(provider,blob)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS uploads(
  id TEXT PRIMARY KEY, bucket TEXT NOT NULL, key TEXT NOT NULL, created INTEGER NOT NULL, doc BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS parts(
  upload TEXT NOT NULL, num INTEGER NOT NULL, size INTEGER NOT NULL, etag TEXT NOT NULL, doc BLOB NOT NULL, PRIMARY KEY(upload,num)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS events(id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, level TEXT NOT NULL, src TEXT NOT NULL, msg TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS traffic(provider TEXT NOT NULL, month TEXT NOT NULL, up INTEGER NOT NULL DEFAULT 0, down INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(provider,month)) WITHOUT ROWID;
`

var ErrNotFound = errors.New("nie znaleziono")

// Rec to jeden replikowany rekord.
type Rec struct {
	Kind string          `json:"k"`
	Key  string          `json:"i"`
	Node string          `json:"n"`
	Seq  int64           `json:"s"`
	HLC  int64           `json:"h"`
	Del  bool            `json:"d,omitempty"`
	Doc  json.RawMessage `json:"v,omitempty"`
}

// Write to lokalna zmiana do zapisania.
type Write struct {
	Kind, Key string
	Doc       any // nil = usunięcie
}

type Store struct {
	full atomic.Bool
	DB   *sql.DB // odczyt
	w    *sql.DB // jeden pisarz
	Node string

	mu  sync.Mutex
	hlc int64
	seq int64
	ok  bool // zegar zgadza się z resztą sieci, patrz Trust
	// OnLocal i OnChange wołane po zatwierdzeniu; nie mogą blokować.
	OnLocal  func([]Rec)
	OnChange func([]Rec)
}

const topSQL = `SELECT COALESCE(MAX((SELECT hlc FROM entities e WHERE e.node=v.node ORDER BY seq DESC LIMIT 1)),0) FROM vector v`

func Open(path, node string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=cache_size(-32000)&_pragma=journal_size_limit(67108864)"
	w, err := sql.Open("sqlite", dsn+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if _, err = w.Exec(schema); err != nil {
		return nil, fmt.Errorf("schemat bazy: %w", err)
	}
	if err = addTally(w); err != nil {
		return nil, fmt.Errorf("liczniki bazy: %w", err)
	}
	r, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	r.SetMaxOpenConns(16)
	r.SetMaxIdleConns(4) // domyślne 2 ciągle otwierałoby bazę od nowa
	s := &Store{DB: r, w: w, Node: node}
	// Najnowszy zapis każdego autora ma jego najwyższy czas. MAX po całej tabeli
	// czytałby setki MB i na wolnym dysku wydłużał każdy start o minuty.
	if err := w.QueryRow(topSQL).Scan(&s.hlc); err != nil {
		return nil, err
	}
	err = w.QueryRow(`SELECT seq FROM vector WHERE node=?`, node).Scan(&s.seq)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	return s, s.loadFull()
}

// Full: ten node pobrał już całą bazę sieci. Dopóki nie, nie zna wszystkich
// plików i kopii, więc nie wolno mu ich naprawiać, sprzątać ani pokazywać.
func (s *Store) Full() bool { return s.full.Load() }

// SetFull zapamiętuje koniec pierwszego pobierania.
func (s *Store) SetFull() error {
	if s.full.Load() {
		return nil
	}
	if err := s.LocalSet("full", []byte("1")); err != nil {
		return err
	}
	s.full.Store(true)
	return nil
}

// loadFull: node założony przez dołączenie ma wpis "bootstrap". Wersje do 1.3.0
// nie zapisywały, czy pobrał całość, ale cudze numery trafiały do wektora
// dopiero na końcu.
func (s *Store) loadFull() error {
	b, err := s.LocalGet("full")
	if err == ErrNotFound {
		var n int
		if err := s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM local WHERE k='bootstrap')=0 OR EXISTS(SELECT 1 FROM vector WHERE node<>?)`, s.Node).Scan(&n); err != nil {
			return err
		}
		b = []byte("0")
		if n == 1 {
			b = []byte("1")
		}
		err = s.LocalSet("full", b)
	}
	s.full.Store(string(b) == "1")
	return err
}

func (s *Store) Close() { s.w.Close(); s.DB.Close() }

// Tx wykonuje zapis do tabel lokalnych.
func (s *Store) Tx(f func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tx(f)
}

func (s *Store) tx(f func(*sql.Tx) error) error {
	t, err := s.w.Begin()
	if err != nil {
		return err
	}
	if err := f(t); err != nil {
		t.Rollback()
		return err
	}
	return t.Commit()
}

// HLC: 48 bitów milisekund + 16 bitów licznika.
func (s *Store) tick() int64 {
	now := time.Now().UnixMilli() << 16
	if now > s.hlc {
		s.hlc = now
	} else {
		s.hlc++
	}
	return s.hlc
}

// MaxAhead: rekord dalej w przyszłości pochodzi z node'a z zepsutym zegarem.
// Przyjęty przestawiłby czas w całej sieci. Więcej niż 5 minut różnicy zegarów,
// przy której cluster wstrzymuje pobieranie, bo czas HLC przechodzi z node'a na node.
const MaxAhead = 10 * time.Minute

var ErrFuture = errors.New("zapis z przyszłości, zegar serwera jest zepsuty")

func topHLC() int64 { return time.Now().Add(MaxAhead).UnixMilli() << 16 }

// Future: czy rekord trzeba odrzucić. Własne wracają tylko po odtworzeniu bazy z kopii.
func (s *Store) Future(r Rec) bool { return r.Node != s.Node && r.HLC > topHLC() }

// limit to najwyższy wiarygodny czas. Bez potwierdzenia zegara nie ma go wcale:
// po starcie z cofniętym zegarem cała baza wyglądałaby na zapisy z przyszłości.
func (s *Store) limit() int64 {
	if s.ok {
		return topHLC()
	}
	return math.MaxInt64
}

// Trust przekazuje, czy zegar zgadza się z resztą sieci. Jeśli tak, a baza jest
// w przyszłości (ten zegar był wcześniej zepsuty), własne wpisy z tego czasu
// dostają bieżący, bo pozostali ich nie przyjęli. Zwraca ich liczbę.
func (s *Store) Trust(ok bool) (int, error) {
	s.mu.Lock()
	s.ok = ok
	top := s.limit()
	if s.hlc <= top {
		s.mu.Unlock()
		return 0, nil
	}
	recs, err := s.restamp(top)
	if err == nil && len(recs) > 0 && len(recs) <= 1000 && s.OnLocal != nil {
		s.OnLocal(recs) // więcej pobiorą sami
	}
	s.mu.Unlock()
	if err == nil && len(recs) > 0 && s.OnChange != nil {
		s.OnChange(recs)
	}
	return len(recs), err
}

func (s *Store) restamp(top int64) ([]Rec, error) {
	hlc, seq := s.hlc, s.seq
	var recs []Rec
	err := s.tx(func(t *sql.Tx) error {
		if err := t.QueryRow(`SELECT COALESCE(MAX(hlc),0) FROM entities WHERE hlc<=?`, top).Scan(&s.hlc); err != nil {
			return err
		}
		rows, err := t.Query(`SELECT kind,key,del,doc FROM entities WHERE node=? AND hlc>? ORDER BY hlc`, s.Node, top)
		if err != nil {
			return err
		}
		for rows.Next() {
			r := Rec{Node: s.Node}
			var doc []byte
			if err := rows.Scan(&r.Kind, &r.Key, &r.Del, &doc); err != nil {
				rows.Close()
				return err
			}
			r.Doc = doc
			recs = append(recs, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range recs {
			r := &recs[i]
			if r.Kind == KVersion && !r.Del {
				var v Version
				if err := json.Unmarshal(r.Doc, &v); err != nil {
					return err
				}
				if v.MTime > top { // według niego układają się wersje pliku
					v.MTime = s.tick()
					if r.Doc, err = json.Marshal(v); err != nil {
						return err
					}
				}
			}
			s.seq++
			r.Seq, r.HLC = s.seq, s.tick()
			if err := apply(t, *r, top); err != nil {
				return err
			}
		}
		return setVec(t, s.Node, s.seq)
	})
	if err != nil {
		s.hlc, s.seq = hlc, seq
	}
	return recs, err
}

// Seq to numer ostatniego własnego wpisu.
func (s *Store) Seq() int64 { s.mu.Lock(); defer s.mu.Unlock(); return s.seq }

// Have mówi, do którego numeru znamy dziennik danego autora.
func (s *Store) Have(node string) (n int64) {
	s.DB.QueryRow(`SELECT seq FROM vector WHERE node=?`, node).Scan(&n)
	return
}

func HLCTime(h int64) time.Time { return time.UnixMilli(h >> 16) }

// Put zapisuje zmiany jednym zatwierdzeniem i rozgłasza je.
func (s *Store) Put(ws ...Write) error {
	return s.PutTx(nil, ws...)
}

// PutTx dodatkowo wykonuje pre w tej samej transakcji.
func (s *Store) PutTx(pre func(*sql.Tx) error, ws ...Write) error {
	s.mu.Lock()
	recs := make([]Rec, 0, len(ws))
	seq := s.seq
	err := func() error {
		for _, w := range ws {
			seq++
			r := Rec{Kind: w.Kind, Key: w.Key, Node: s.Node, Seq: seq, HLC: s.tick(), Del: w.Doc == nil}
			if w.Doc != nil {
				b, err := json.Marshal(w.Doc)
				if err != nil {
					return err
				}
				r.Doc = b
			}
			recs = append(recs, r)
		}
		return s.tx(func(t *sql.Tx) error {
			if pre != nil {
				if err := pre(t); err != nil {
					return err
				}
			}
			for _, r := range recs {
				if err := apply(t, r, s.limit()); err != nil {
					return err
				}
			}
			return setVec(t, s.Node, seq)
		})
	}()
	if err == nil {
		s.seq = seq
		if s.OnLocal != nil && len(recs) > 0 {
			s.OnLocal(recs)
		}
	}
	s.mu.Unlock()
	if err == nil && s.OnChange != nil {
		s.OnChange(recs)
	}
	return err
}

func setVec(t *sql.Tx, node string, seq int64) error {
	_, err := t.Exec(`INSERT INTO vector VALUES(?,?) ON CONFLICT(node) DO UPDATE SET seq=MAX(seq,excluded.seq)`, node, seq)
	return err
}

// apply wstawia rekord, jeśli jest nowszy, i odświeża tabele pochodne. Wpis
// sprzed top wygrywa z późniejszym od top, bo ten ma czas z zepsutego zegara.
func apply(t *sql.Tx, r Rec, top int64) error {
	res, err := t.Exec(`INSERT INTO entities(kind,key,node,seq,hlc,del,doc) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(kind,key) DO UPDATE SET node=excluded.node,seq=excluded.seq,hlc=excluded.hlc,del=excluded.del,doc=excluded.doc
		WHERE CASE WHEN (excluded.hlc>?8)=(entities.hlc>?8) THEN (excluded.hlc,excluded.node)>(entities.hlc,entities.node) ELSE entities.hlc>?8 END`,
		r.Kind, r.Key, r.Node, r.Seq, r.HLC, r.Del, []byte(r.Doc), top)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	switch r.Kind {
	case KVersion:
		return applyVersion(t, r)
	case KPlace:
		return applyPlace(t, r)
	}
	return nil
}

// Vector zwraca stan wiedzy tego node'a.
func (s *Store) Vector() (map[string]int64, error) { return readVec(s.DB) }

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readVec(q queryer) (map[string]int64, error) {
	rows, err := q.Query(`SELECT node,seq FROM vector`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int64{}
	for rows.Next() {
		var n string
		var q int64
		if err := rows.Scan(&n, &q); err != nil {
			return nil, err
		}
		m[n] = q
	}
	return m, rows.Err()
}

// Since przekazuje rekordy nieznane posiadaczowi wektora have i zwraca wektor,
// do którego odbiorca będzie miał komplet.
//
// Czyta porcjami, bez wspólnej transakcji: odbiorca bywa wolny albo znika,
// a otwarty odczyt nie pozwala SQLite skrócić dziennika WAL. Rekord zmieniony
// w trakcie dostaje numer spoza wektora, więc dojdzie następnym razem.
func (s *Store) Since(ctx context.Context, have map[string]int64, f func(Rec) error) (map[string]int64, error) {
	vec, err := readVec(s.DB)
	if err != nil {
		return nil, err
	}
	for node, last := range vec {
		for at := have[node]; at < last; {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			l, err := s.journal(node, at, last)
			if err != nil {
				return nil, err
			}
			if len(l) == 0 {
				break
			}
			for _, r := range l {
				if err := f(r); err != nil {
					return nil, err
				}
			}
			at = l[len(l)-1].Seq
		}
	}
	return vec, nil
}

const sincePage = 500

// journal czyta porcję dziennika autora: numery z przedziału (after, last].
func (s *Store) journal(node string, after, last int64) ([]Rec, error) {
	rows, err := s.DB.Query(`SELECT kind,key,node,seq,hlc,del,doc FROM entities WHERE node=? AND seq>? AND seq<=? ORDER BY seq LIMIT ?`, node, after, last, sincePage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var o []Rec
	for rows.Next() {
		var r Rec
		var doc []byte
		if err := rows.Scan(&r.Kind, &r.Key, &r.Node, &r.Seq, &r.HLC, &r.Del, &doc); err != nil {
			return nil, err
		}
		r.Doc = doc
		o = append(o, r)
	}
	return o, rows.Err()
}

// ApplyRemote stosuje cudze rekordy. vec podaje się dopiero z ostatnią paczką.
func (s *Store) ApplyRemote(recs []Rec, vec map[string]int64) error {
	s.mu.Lock()
	err := s.tx(func(t *sql.Tx) error { return s.applyAll(t, recs, vec) })
	s.mu.Unlock()
	if err == nil && s.OnChange != nil {
		s.OnChange(recs)
	}
	return err
}

func (s *Store) applyAll(t *sql.Tx, recs []Rec, vec map[string]int64) error {
	for _, r := range recs {
		if r.HLC > s.hlc {
			s.hlc = r.HLC
		}
		if err := apply(t, r, s.limit()); err != nil {
			return err
		}
	}
	for n, q := range vec {
		if n == s.Node && q > s.seq {
			// Sieć zna nasze nowsze wpisy: baza została cofnięta do kopii.
			// Numeracja musi iść dalej, bo inaczej nowe wpisy by przepadły.
			s.seq = q
		}
		if err := setVec(t, n, q); err != nil {
			return err
		}
	}
	return nil
}

// ApplyPush stosuje ciągły fragment dziennika jednego autora.
// ok=false: brakuje wcześniejszych wpisów i trzeba pobrać całość.
// fresh=false: wszystko było już znane, więc nie ma czego przekazywać dalej.
func (s *Store) ApplyPush(recs []Rec) (ok, fresh bool, err error) {
	if len(recs) == 0 {
		return true, false, nil
	}
	if slices.ContainsFunc(recs, s.Future) {
		return false, false, ErrFuture
	}
	s.mu.Lock()
	node, first, last := recs[0].Node, recs[0].Seq, recs[len(recs)-1].Seq
	for i, r := range recs {
		if r.Node != node || r.Seq != first+int64(i) {
			s.mu.Unlock()
			return false, false, errors.New("nieciągła paczka zmian")
		}
	}
	err = s.tx(func(t *sql.Tx) error {
		var have int64
		if err := t.QueryRow(`SELECT seq FROM vector WHERE node=?`, node).Scan(&have); err != nil && err != sql.ErrNoRows {
			return err
		}
		if have < first-1 {
			return nil
		}
		ok = true
		if fresh = have < last; !fresh {
			return nil
		}
		return s.applyAll(t, recs, map[string]int64{node: last})
	})
	s.mu.Unlock()
	if err == nil && fresh && s.OnChange != nil {
		s.OnChange(recs)
	}
	return ok, fresh, err
}

// Get odczytuje dokument rekordu.
func (s *Store) Get(kind, key string, out any) error {
	var b []byte
	err := s.DB.QueryRow(`SELECT doc FROM entities WHERE kind=? AND key=? AND del=0`, kind, key).Scan(&b)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// All zwraca wszystkie żywe dokumenty danego rodzaju.
func All[T any](s *Store, kind string) (map[string]T, error) {
	rows, err := s.DB.Query(`SELECT key,doc FROM entities WHERE kind=? AND del=0`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]T{}
	for rows.Next() {
		var k string
		var b []byte
		var v T
		if err := rows.Scan(&k, &b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &v); err != nil {
			return nil, fmt.Errorf("%s/%s: %w", kind, k, err)
		}
		m[k] = v
	}
	return m, rows.Err()
}

func (s *Store) LocalGet(k string) ([]byte, error) {
	var b []byte
	err := s.DB.QueryRow(`SELECT v FROM local WHERE k=?`, k).Scan(&b)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return b, err
}

func (s *Store) LocalSet(k string, v []byte) error {
	return s.Tx(func(t *sql.Tx) error {
		_, err := t.Exec(`INSERT INTO local VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
		return err
	})
}

// Snapshot zapisuje spójną kopię bazy do pliku.
func (s *Store) Snapshot(path string) error {
	_, err := s.DB.Exec(`VACUUM INTO ?`, path)
	return err
}

func (s *Store) Event(level, src, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	s.Tx(func(t *sql.Tx) error {
		if _, err := t.Exec(`INSERT INTO events(ts,level,src,msg) VALUES(?,?,?,?)`, time.Now().UnixMilli(), level, src, msg); err != nil {
			return err
		}
		_, err := t.Exec(`DELETE FROM events WHERE id<=(SELECT MAX(id) FROM events)-5000`)
		return err
	})
}
