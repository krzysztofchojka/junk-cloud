package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys(s ...[]string) []any {
	var o []any
	for _, l := range s {
		for _, x := range l {
			o = append(o, x)
		}
	}
	return o
}

// alive odrzuca z pozycji mirrora providerów uznanych za martwych.
func (e *Engine) alive(slot []string) []string {
	var o []string
	for _, id := range slot {
		if p := e.prov(id); p != nil && p.P.State != "dead" {
			o = append(o, id)
		}
	}
	return o
}

type missing struct {
	chunk, vid string
	size       int64
	slot       int
}

// missing zwraca kawałki bez kopii na danej pozycji; najpierw najbardziej zagrożone.
func (e *Engine) missing(b *Bucket, slot, limit int) ([]missing, error) {
	ids := e.alive(b.Mirror[slot])
	sets, err := e.S.Cover(b.Name)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(sets, func(i, j int) bool { return len(sets[i].Provs) < len(sets[j].Provs) })
	var o []missing
	for _, s := range sets {
		if len(o) >= limit {
			break
		}
		if s.On(ids) {
			continue
		}
		if o, err = e.missingIn(o, s, slot, limit-len(o)); err != nil {
			return nil, err
		}
	}
	return o, nil
}

func (e *Engine) missingIn(o []missing, s store.CoverSet, slot, limit int) ([]missing, error) {
	rows, err := e.S.DB.Query(`SELECT chunk,(SELECT MIN(vid) FROM chunks c WHERE c.chunk=v.chunk AND c.bucket=v.bucket),size
		FROM cover v WHERE bucket=? AND provs=? LIMIT ?`, s.Bucket, s.Key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m := missing{slot: slot}
		if err := rows.Scan(&m.chunk, &m.vid, &m.size); err != nil {
			return nil, err
		}
		o = append(o, m)
	}
	return o, rows.Err()
}

func (e *Engine) repairLoop() {
	for {
		if err := e.repair(); err != nil {
			e.S.Event("error", "naprawa", "%v", err)
		}
		select {
		case <-e.ctx.Done():
			return
		case <-e.scan:
			if !e.sleep(2 * time.Second) { // sklej serię zdarzeń
				return
			}
		case <-time.After(time.Minute):
		}
	}
}

func (e *Engine) repair() error {
	if !e.S.Full() { // z niepełnej listy wynikałoby, że prawie wszystkiego brakuje
		return nil
	}
	const perSlot = 64
	for _, b := range e.Buckets() {
		for i := range b.Mirror {
			ms, err := e.missing(b, i, 1000)
			if err != nil {
				return err
			}
			// Najpierw to, co jest w cache: nie trzeba tego pobierać z innego dysku.
			cached := map[string]bool{}
			for _, m := range ms {
				cached[m.chunk] = e.Cache.Has(m.chunk)
			}
			sort.SliceStable(ms, func(x, y int) bool { return cached[ms[x].chunk] && !cached[ms[y].chunk] })
			var started []*upload
			whole := 0
			seen := map[string]bool{}
			for _, m := range ms {
				if whole >= perSlot {
					break
				}
				if len(b.Mirror[i]) > 1 && !seen[m.vid] {
					seen[m.vid] = true
					e.findHome(m.vid, b.Mirror[i])
				}
				w := e.writable(b, m.vid, b.Mirror[i], m.size)
				if len(w) == 0 || !e.mine(m) {
					continue
				}
				if !w[0].packs(m.size) {
					whole++
				}
				started = append(started, e.startUpload(b.Name, m.vid, m.chunk, m.size, i, b.Mirror[i], true))
			}
			if len(started) > 0 { // jest co robić: wróć zaraz po tej porcji
				go func() {
					ok := false
					for _, u := range started {
						<-u.done
						ok = ok || u.err == nil
					}
					if ok {
						e.Kick()
					}
				}()
			}
		}
	}
	return nil
}

// mine: naprawia autor pliku, a gdy go nie ma (albo minęło 10 min) node
// wylosowany stałą funkcją spośród dostępnych.
func (e *Engine) mine(m missing) bool {
	if e.Cache.isPinned(m.chunk) {
		return true
	}
	if !e.Peers.Settled() {
		return false
	}
	on := e.Peers.Online()
	var author string
	var hlc int64
	e.S.DB.QueryRow(`SELECT node,hlc FROM entities WHERE kind=? AND key=?`, store.KVersion, m.vid).Scan(&author, &hlc)
	if time.Since(store.HLCTime(hlc)) < 10*time.Minute {
		if author == e.S.Node {
			return true
		}
		for _, n := range on {
			if n == author {
				return false
			}
		}
	}
	me := rank(m.chunk, e.S.Node)
	for _, n := range on {
		if rank(m.chunk, n) > me {
			return false
		}
	}
	return true
}

// lost usuwa wpis o kopii, której nie ma lub jest zła, żeby naprawa ją odtworzyła.
func (e *Engine) lost(chunk, prov, why string) {
	var n int
	e.S.DB.QueryRow(`SELECT COUNT(*) FROM places WHERE chunk=? AND provider<>?`, chunk, prov).Scan(&n)
	name := prov
	if p := e.prov(prov); p != nil {
		name = p.P.Name
	}
	if n == 0 && !e.Cache.Has(chunk) {
		// Ostatni ślad kopii: zostaje, może provider kłamie i dane wrócą.
		e.S.Event("error", name, "JEDYNA kopia kawałka %s: %s", chunk[:8], why)
		return
	}
	e.S.Event("warn", name, "kopia kawałka %s: %s, odtwarzam", chunk[:8], why)
	var pl store.Place
	e.S.Get(store.KPlace, store.PlaceKey(chunk, prov), &pl)
	e.S.PutTx(func(t *sql.Tx) error {
		if pl.Blob != "" && isPack(chunk, pl) {
			return queueDelete(t, prov, pl) // zniknie, gdy nikt inny jej nie używa
		}
		return nil
	}, store.Write{Kind: store.KPlace, Key: store.PlaceKey(chunk, prov)})
	e.Kick()
}

// dropOrphanPins sprząta po awarii: przypięte kawałki, których nie zna żaden
// obiekt ani trwający multipart, nigdy nie zostały potwierdzone klientowi.
func (e *Engine) dropOrphanPins() error {
	for _, id := range e.Cache.pinned() {
		var n int
		if err := e.S.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM chunks WHERE chunk=?1)+(SELECT COUNT(*) FROM parts WHERE instr(doc,?1)>0)`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			e.Cache.drop(id)
			continue
		}
		if p, err := e.places(id); err == nil && len(p) > 0 {
			e.Cache.copied(id)
		}
	}
	return nil
}

func (e *Engine) gcLoop() {
	if !e.sleep(time.Minute) {
		return
	}
	for {
		if err := e.GC(time.Now()); err != nil && e.ctx.Err() == nil {
			e.S.Event("error", "sprzątanie", "%v", err)
		}
		if !e.sleep(10 * time.Minute) {
			return
		}
	}
}

// GC usuwa stare wersje po karencji i zbędne kopie.
func (e *Engine) GC(now time.Time) error {
	// Przy rozjechanych zegarach nie wiadomo, co jest dość stare do usunięcia.
	if !e.Peers.Settled() || !e.Peers.ClockOK() {
		return nil
	}
	if e.Leader() {
		for _, b := range e.Buckets() {
			keep := max(time.Hour, time.Duration(b.KeepDays)*24*time.Hour)
			if err := e.purgeBucket(b.Name, now.Add(-keep).UnixMilli()<<16, false); err != nil {
				return err
			}
			if err := e.trimExcess(b); err != nil {
				return err
			}
		}
		// Bucket usunięty jawnie ponad 7 dni temu. Sam brak wpisu nie wystarcza:
		// może po prostu jeszcze nie dotarł z innego node'a.
		rows, err := e.S.DB.Query(`SELECT key FROM entities WHERE kind=? AND del=1 AND hlc<?`, store.KBucket, now.Add(-7*24*time.Hour).UnixMilli()<<16)
		if err != nil {
			return err
		}
		var dead []string
		for rows.Next() {
			var k string
			rows.Scan(&k)
			dead = append(dead, k)
		}
		rows.Close()
		for _, k := range dead {
			if err := e.purgeBucket(k, 1<<62, true); err != nil {
				return err
			}
		}
	}
	if err := e.orphans(now); err != nil {
		return err
	}
	if e.Leader() {
		if err := e.repack(); err != nil {
			return err
		}
	}
	return errors.Join(e.sweepDrafts(now), e.drainDeletes())
}

func (e *Engine) purgeBucket(bucket string, before int64, all bool) error {
	for {
		// Wersja jest zbędna, gdy zastąpiono ją przed terminem albo jest
		// znacznikiem usunięcia starszym niż termin.
		q := `SELECT v.vid FROM versions v WHERE v.bucket=?1 AND (
			(v.tomb=1 AND v.hlc<?2 AND NOT EXISTS(SELECT 1 FROM versions o WHERE o.bucket=v.bucket AND o.key=v.key AND o.hlc<v.hlc))
			OR EXISTS(SELECT 1 FROM versions n WHERE n.bucket=v.bucket AND n.key=v.key AND n.hlc>v.hlc AND n.hlc<?2)) LIMIT 200`
		if all {
			q = `SELECT vid FROM versions WHERE bucket=?1 AND ?2>0 LIMIT 200`
		}
		rows, err := e.S.DB.Query(q, bucket, before)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var s string
			rows.Scan(&s)
			ids = append(ids, s)
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			if err := e.purge(id); err != nil {
				return err
			}
		}
	}
}

func (e *Engine) purge(vid string) error {
	var v store.Version
	if err := e.S.Get(store.KVersion, vid, &v); err != nil {
		return err
	}
	ws := []store.Write{{Kind: store.KVersion, Key: vid, Doc: store.Version{Bucket: v.Bucket, Key: v.Key, MTime: v.MTime, Tomb: v.Tomb, Purged: true}}}
	type del struct {
		prov string
		p    store.Place
	}
	var ds []del
	for _, c := range v.Chunks {
		var n int
		if err := e.S.DB.QueryRow(`SELECT COUNT(*) FROM chunks WHERE chunk=? AND vid<>?`, c.ID, vid).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue // kopia S3 w obrębie bucketu współdzieli kawałki
		}
		pl, err := e.places(c.ID)
		if err != nil {
			return err
		}
		for id, p := range pl {
			ds = append(ds, del{id, p})
			ws = append(ws, store.Write{Kind: store.KPlace, Key: store.PlaceKey(c.ID, id)})
		}
		e.Cache.drop(c.ID)
	}
	return e.S.PutTx(func(t *sql.Tx) error {
		for _, d := range ds {
			if err := queueDelete(t, d.prov, d.p); err != nil {
				return err
			}
		}
		return nil
	}, ws...)
}

func queueDelete(t *sql.Tx, prov string, p store.Place) error {
	_, err := t.Exec(`INSERT OR IGNORE INTO delq VALUES(?,?,?)`, prov, p.Blob, p.RID)
	return err
}

// trimExcess usuwa kopie z providerów wycofanych z bucketu, ale dopiero gdy
// wszystkie wymagane kopie istnieją gdzie indziej.
func (e *Engine) trimExcess(b *Bucket) error {
	var all []string
	for _, s := range b.Mirror {
		all = append(all, s...)
	}
	sets, err := e.S.Cover(b.Name)
	if err != nil {
		return err
	}
next:
	for _, s := range sets {
		for _, slot := range b.Mirror {
			if !s.On(e.alive(slot)) {
				continue next
			}
		}
		if !slices.ContainsFunc(s.Provs, func(id string) bool { return !slices.Contains(all, id) }) {
			continue
		}
		rows, err := e.S.DB.Query(`SELECT p.chunk,p.provider,p.doc FROM cover c CROSS JOIN places p ON p.chunk=c.chunk
			WHERE c.bucket=? AND c.provs=? AND p.provider NOT IN (`+marks(len(all))+`) LIMIT 2000`, append([]any{b.Name, s.Key}, anys(all)...)...)
		if err != nil {
			return err
		}
		if err := e.removePlaces(rows); err != nil {
			return err
		}
	}
	return nil
}

// CROSS JOIN wymusza kolejność: najpierw kopie bez pliku, potem ich wpisy po
// kluczu. SQLite sam wybierał porównanie każdej kopii z każdą, co przy setkach
// tysięcy kopii trwało bez końca i zajmowało cały rdzeń.
const orphanSQL = `SELECT p.chunk,p.provider,p.doc FROM places p CROSS JOIN entities x ON x.key=p.chunk||'/'||p.provider
	WHERE x.kind=? AND x.node=? AND x.del=0 AND x.hlc<? AND NOT EXISTS(SELECT 1 FROM chunks c WHERE c.chunk=p.chunk)
	AND NOT EXISTS(SELECT 1 FROM parts q WHERE instr(q.doc,p.chunk)>0)
	AND p.chunk NOT IN (SELECT value FROM json_each(?)) LIMIT 2000`

// orphans: kopie wysłane przez ten node dla zapisów, które nigdy nie powstały.
func (e *Engine) orphans(now time.Time) error {
	// Lista trwających zapisów musi powstać przed zapytaniem: czego na niej nie
	// ma, to jest już w bazie albo przepadło.
	busy, err := json.Marshal(e.heldList())
	if err != nil {
		return err
	}
	rows, err := e.S.DB.QueryContext(e.ctx, orphanSQL, store.KPlace, e.S.Node, now.Add(-24*time.Hour).UnixMilli()<<16, string(busy))
	if err != nil {
		return err
	}
	return e.removePlaces(rows)
}

func (e *Engine) removePlaces(rows *sql.Rows) error {
	var ws []store.Write
	type d struct {
		prov string
		p    store.Place
	}
	var ds []d
	for rows.Next() {
		var c, p string
		var b []byte
		if err := rows.Scan(&c, &p, &b); err != nil {
			rows.Close()
			return err
		}
		var pl store.Place
		if err := unjson(b, &pl); err != nil {
			rows.Close()
			return err
		}
		ws = append(ws, store.Write{Kind: store.KPlace, Key: store.PlaceKey(c, p)})
		ds = append(ds, d{p, pl})
	}
	err := rows.Err()
	rows.Close()
	if err != nil || len(ws) == 0 {
		return err
	}
	return e.S.PutTx(func(t *sql.Tx) error {
		for _, x := range ds {
			if err := queueDelete(t, x.prov, x.p); err != nil {
				return err
			}
		}
		return nil
	}, ws...)
}

// drainDeletes kasuje pliki u providerów; niedostępni poczekają w kolejce.
func (e *Engine) drainDeletes() error {
	for _, p := range e.allProvs() {
		if p.P.State != "" {
			continue
		}
		for p.Online() && e.ctx.Err() == nil {
			rows, err := e.S.DB.Query(`SELECT blob,rid FROM delq WHERE provider=? LIMIT 100`, p.ID)
			if err != nil {
				return err
			}
			var bs [][2]string
			for rows.Next() {
				var b [2]string
				rows.Scan(&b[0], &b[1])
				bs = append(bs, b)
			}
			rows.Close()
			ok := 0
			for _, b := range bs {
				// Paczka może mieć inne żywe kawałki, a wpis mógł wrócić do użycia.
				used, err := e.blobUsed(p.ID, b[0])
				if err != nil {
					return err
				}
				if !used {
					c, f := context.WithTimeout(e.ctx, time.Minute)
					err := p.Delete(c, b[0], b[1])
					f()
					if err != nil {
						break
					}
				}
				ok++
				e.S.Tx(func(t *sql.Tx) error {
					_, err := t.Exec(`DELETE FROM delq WHERE provider=? AND blob=?`, p.ID, b[0])
					return err
				})
			}
			if ok < len(bs) || len(bs) == 0 {
				break
			}
		}
	}
	return nil
}

// scrubLoop wciąż po trochu sprawdza, czy kopie istnieją i są całe.
func (e *Engine) scrubLoop() {
	for n := 0; e.sleep(5 * time.Minute); n = (n + 1) % 256 {
		for _, p := range e.allProvs() {
			if e.S.Full() && p.Online() && p.P.State == "" && e.scrubOwner(p.ID) {
				if err := e.ScrubDir(p.ID, fmt.Sprintf("%02x", n)); err != nil {
					e.S.Event("warn", p.P.Name, "kontrola: %v", err)
				}
			}
		}
	}
}

func (e *Engine) scrubOwner(id string) bool {
	for _, n := range e.Peers.Online() {
		if rank(id, n) > rank(id, e.S.Node) {
			return false
		}
	}
	return true
}

// ScrubDir porównuje listę plików z bazą i sprawdza treść jednego z nich.
func (e *Engine) ScrubDir(prov, dir string) error {
	p := e.prov(prov)
	if p == nil {
		return provider.ErrOffline
	}
	rows, err := e.S.DB.Query(`SELECT chunk,doc FROM places WHERE provider=? AND `+blobOf+`>? AND `+blobOf+`<? ORDER BY random()`, prov, "data/"+dir+"/", "data/"+dir+"/g")
	if err != nil {
		return err
	}
	type it struct {
		c string
		p store.Place
	}
	var want []it
	for rows.Next() {
		var x it
		var b []byte
		rows.Scan(&x.c, &b)
		if unjson(b, &x.p) == nil {
			want = append(want, x)
		}
	}
	rows.Close()
	if len(want) == 0 {
		return nil
	}
	ctx, c := context.WithTimeout(e.ctx, 4*time.Minute)
	defer c()
	l, err := p.List(ctx, "data/"+dir)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, n := range l {
		seen[n] = true
	}
	for i, x := range want {
		if seen[path.Base(x.p.Blob)] && i > 0 {
			continue
		}
		r, err := p.Get(ctx, x.p.Blob, x.p.RID, x.p.Off, x.p.Len)
		if errors.Is(err, provider.ErrNotExist) {
			e.lost(x.c, prov, "nie ma go u providera")
			continue
		}
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(h, r)
		r.Close()
		if err != nil {
			return err
		}
		if s := e.chunkSum(x.c); s != "" && (n != x.p.Len || hex.EncodeToString(h.Sum(nil)) != s) {
			e.lost(x.c, prov, "zła suma kontrolna")
		}
	}
	return nil
}

// Backup wysyła zaszyfrowaną kopię bazy do każdego providera (zostaje 5).
func (e *Engine) Backup(ctx context.Context) error {
	if !e.S.Full() {
		return ErrPart
	}
	dir, err := os.MkdirTemp(filepath.Join(e.Cache.dir, "tmp"), "db-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	began := time.Now().UTC()
	raw, enc := filepath.Join(dir, "db"), filepath.Join(dir, "enc")
	if err := e.S.Snapshot(raw); err != nil {
		return err
	}
	if err := sealBackup(raw, enc, e.key); err != nil {
		return err
	}
	st, err := os.Stat(enc)
	if err != nil {
		return err
	}
	name := "meta/" + time.Now().UTC().Format("20060102T150405") + "-" + e.S.Node[:8] + ".jcdb"
	var errs []error
	n := 0
	for _, p := range e.allProvs() {
		if p.P.State != "" || p.P.Type == "guest" { // znajomy nie dostaje bazy, nawet zaszyfrowanej
			continue
		}
		if _, err := p.Put(ctx, name, st.Size(), func() (io.ReadCloser, error) { return os.Open(enc) }); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.P.Name, err))
			continue
		}
		n++
		if l, err := p.List(ctx, "meta"); err == nil {
			var old []string
			for _, x := range l {
				if strings.HasSuffix(x, ".jcdb") {
					old = append(old, x)
				}
			}
			sort.Strings(old)
			for len(old) > 5 {
				p.Delete(ctx, "meta/"+old[0], "")
				old = old[1:]
			}
		}
	}
	if n > 0 {
		e.S.Put(store.Write{Kind: "meta", Key: "backup", Doc: began.Format(time.RFC3339)})
	}
	return errors.Join(errs...)
}

func (e *Engine) Settled() bool { return e.Peers.Settled() }

// BackupDue mówi, czy od ostatniej kopii bazy zmieniło się coś wartego nowej.
func (e *Engine) BackupDue(now time.Time) bool {
	var last time.Time
	if s := e.lastBackup(); s != "" {
		last, _ = time.Parse(time.RFC3339, s)
	}
	// Kopie i wersje to prawie cała baza, więc zapytania je omijają: numery
	// w dzienniku autora rosną razem z czasem, wystarczy ostatni wpis każdego.
	var cfg, all int64
	const not = `NOT (kind='meta' AND key='backup')`
	e.S.DB.QueryRow(`SELECT MAX(h) FROM (
		SELECT COALESCE(MAX(hlc),0) h FROM entities WHERE kind<?1 AND `+not+`
		UNION ALL SELECT COALESCE(MAX(hlc),0) FROM entities WHERE kind>?1 AND kind<?2 AND kind NOT IN (?3,?4,?5) AND `+not+`
		UNION ALL SELECT COALESCE(MAX(hlc),0) FROM entities WHERE kind>?2 AND kind NOT IN (?3,?4,?5) AND `+not+`)`,
		store.KPlace, store.KVersion, store.KTraffic, store.KFav, store.KSession).Scan(&cfg)
	e.S.DB.QueryRow(`SELECT COALESCE(MAX((SELECT hlc FROM entities WHERE node=v.node AND ` + not + ` ORDER BY seq DESC LIMIT 1)),0) FROM vector v`).Scan(&all)
	if len(e.allProvs()) == 0 {
		return false
	}
	return store.HLCTime(cfg).After(last) || (now.Sub(last) > time.Hour && store.HLCTime(all).After(last))
}

// lastBackup: rekord wspólny dla wszystkich node'ów, bo kopię robi tylko jeden.
func (e *Engine) lastBackup() (s string) {
	e.S.Get("meta", "backup", &s)
	return s
}

func BackupKey(cluster []byte) []byte { return crypt.PassKeyless(cluster, "junk-cloud/backup") }

type Summary struct {
	Objects   int64      `json:"objects"`
	Bytes     int64      `json:"bytes"`
	Chunks    int64      `json:"chunks"`
	Missing   int64      `json:"missing"`   // brakujące kopie
	AtRisk    int64      `json:"at_risk"`   // kawałki z 1 kopią, choć ma być więcej
	NoCopy    int64      `json:"no_copy"`   // tylko w cache
	Uploading int        `json:"uploading"` // teraz wysyłane
	Deletes   int64      `json:"deletes"`
	Cache     CacheStats `json:"cache"`
	Backup    string     `json:"backup"`
}

// Summary korzysta tylko z liczników, więc nie zależy od liczby plików.
func (e *Engine) Summary() (Summary, error) {
	s := Summary{Uploading: e.uploading(), Cache: e.Cache.Stats(), Backup: e.lastBackup()}
	objs, e1 := e.S.Objects()
	sets, e2 := e.S.Cover("")
	e3 := e.S.DB.QueryRow(`SELECT COUNT(*) FROM delq`).Scan(&s.Deletes)
	for _, o := range objs {
		s.Objects += o.N
		s.Bytes += o.Bytes
	}
	for _, c := range sets {
		s.Chunks += c.N
		if len(c.Provs) == 0 {
			s.NoCopy += c.N
		}
		b, err := e.Bucket(c.Bucket)
		if err != nil {
			continue // bucket usunięty, wersje czekają na sprzątanie
		}
		for _, slot := range b.Mirror {
			if !c.On(e.alive(slot)) {
				s.Missing += c.N
				if len(c.Provs) == 1 {
					s.AtRisk += c.N
				}
			}
		}
	}
	return s, errors.Join(e1, e2, e3)
}
