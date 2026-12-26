package engine

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"junkcloud/internal/store"
)

// Znajomy (rola store.Friend) ma własne buckety na dyskach, które wskazał mu
// administrator, z limitem miejsca na każdym. Limit obejmuje wszystko, co przez
// niego zajmuje dysk: stare wersje, buckety w trakcie usuwania i wysyłki, które
// nigdy się nie skończyły. Pilnuje go silnik, bo tędy idzie każdy zapis.

var ErrLimit = errors.New("limit miejsca na udostępnionym dysku jest wyczerpany")

// Każdy plik, nawet pusty, zajmuje miejsce w bazie na wszystkich serwerach.
var (
	maxFriendObjects  int64 = 1_000_000
	maxFriendVersions int64 = 2_000_000 // razem ze starymi i usuniętymi
	maxFriendUploads  int64 = 1000      // rozpoczęte i niedokończone
)

type friendRows struct {
	full bool
	at   time.Time
}

// friendFull: znajomy ma już za dużo wpisów w bazie. Liczenie trwa, więc wynik
// obowiązuje przez chwilę.
func (e *Engine) friendFull(u *store.User) (bool, error) {
	e.draftMu.Lock()
	r, ok := e.rows[u.Name]
	e.draftMu.Unlock()
	if ok && time.Since(r.at) < rowsFor {
		return r.full, nil
	}
	objs, err := e.S.Objects()
	if err != nil {
		return false, err
	}
	var n, v, up int64
	for _, b := range e.Buckets() {
		if b.Owner != u.Name {
			continue
		}
		n += objs[b.Name].N
		var x, y int64
		if err := e.S.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM versions WHERE bucket=?1),(SELECT COUNT(*) FROM uploads WHERE bucket=?1)`, b.Name).Scan(&x, &y); err != nil {
			return false, err
		}
		v, up = v+x, up+y
	}
	r = friendRows{n >= maxFriendObjects || v >= maxFriendVersions || up >= maxFriendUploads, time.Now()}
	e.draftMu.Lock()
	defer e.draftMu.Unlock()
	if e.rows == nil {
		e.rows = map[string]friendRows{}
	}
	e.rows[u.Name] = r
	return r.full, nil
}

var rowsFor = 20 * time.Second

// draft to zapisany kawałek, którego nie ma jeszcze w żadnym obiekcie.
type draft struct {
	bucket string
	size   int64
	at     time.Time
	provs  []string
}

func (e *Engine) friend(owner string) *store.User {
	var u store.User
	if owner == "" || e.S.Get(store.KUser, owner, &u) != nil || u.Role != store.Friend {
		return nil
	}
	return &u
}

// friendSets zwraca zestawy kopii ze wszystkich bucketów znajomego. Usunięty
// bucket poznaje po nazwie, bo jego dane znikają z dysków dopiero po kilku dniach.
func (e *Engine) friendSets(u *store.User) ([]store.CoverSet, error) {
	all, err := e.S.Cover("")
	if err != nil {
		return nil, err
	}
	own := func(n string) bool {
		if b, err := e.Bucket(n); err == nil {
			return b.Owner == u.Name
		}
		return strings.HasPrefix(n, u.BucketPrefix())
	}
	all = slices.DeleteFunc(all, func(c store.CoverSet) bool { return !own(c.Bucket) })
	e.draftMu.Lock()
	defer e.draftMu.Unlock()
	for _, d := range e.drafts {
		if own(d.bucket) {
			all = append(all, store.CoverSet{Bucket: d.bucket, Provs: slices.Clone(d.provs), Count: store.Count{N: 1, Bytes: d.size}})
		}
	}
	return all, nil
}

// FriendUse mówi, ile znajomy zajmuje na każdym dysku.
func (e *Engine) FriendUse(u *store.User) (map[string]int64, error) {
	sets, err := e.friendSets(u)
	return usedBy(sets), err
}

func usedBy(sets []store.CoverSet) map[string]int64 {
	m := map[string]int64{}
	for _, s := range sets {
		for _, p := range s.Provs {
			m[p] += s.Bytes
		}
	}
	return m
}

// left to miejsce znajomego na jednym dysku.
func left(u *store.User, prov string, used map[string]int64) int64 {
	g, ok := u.Grant(prov)
	switch {
	case !ok:
		return 0
	case g.Max == 0:
		return unlimited
	}
	return max(0, g.Max-used[prov])
}

// FriendRoom to miejsce na nowe dane w buckecie; bez limitu dla pozostałych kont.
func (e *Engine) FriendRoom(b *Bucket) (int64, error) {
	u := e.friend(b.Owner)
	if u == nil {
		return unlimited, nil
	}
	sets, err := e.friendSets(u)
	if err != nil {
		return 0, err
	}
	if full, err := e.friendFull(u); err != nil || full {
		return 0, err
	}
	used, room := usedBy(sets), int64(unlimited)
	for _, slot := range b.Mirror {
		var r int64
		for _, id := range slot {
			if x := left(u, id, used); x == unlimited || r == unlimited {
				r = unlimited
			} else {
				r += x
			}
		}
		if r == unlimited {
			continue
		}
		// Dane przyjęte, ale jeszcze nieskopiowane, też zajmą tu miejsce.
		for _, s := range sets {
			x, err := e.Bucket(s.Bucket)
			if err != nil {
				continue
			}
			for _, o := range x.Mirror {
				if !s.On(o) && slices.ContainsFunc(o, func(id string) bool { return slices.Contains(slot, id) }) {
					r -= s.Bytes
				}
			}
		}
		room = min(room, r)
	}
	return room, nil
}

// draft wlicza kawałek do limitu, zanim pójdzie na jakikolwiek dysk. Sprawdzenie
// i wpis są jedną operacją, więc równoległe wysyłki nie przekroczą limitu.
func (e *Engine) draft(b *Bucket, c store.Chunk) error {
	if e.friend(b.Owner) == nil {
		return nil
	}
	e.friendMu.Lock()
	defer e.friendMu.Unlock()
	if n, err := e.FriendRoom(b); err != nil {
		return err
	} else if n < c.Sealed {
		return ErrLimit
	}
	e.draftMu.Lock()
	e.drafts[c.ID] = &draft{bucket: b.Name, size: c.Sealed, at: time.Now()}
	e.draftMu.Unlock()
	return nil
}

func (e *Engine) drafted(chunk, prov string) {
	e.draftMu.Lock()
	defer e.draftMu.Unlock()
	if d := e.drafts[chunk]; d != nil && !slices.Contains(d.provs, prov) {
		d.provs = append(d.provs, prov)
	}
}

func (e *Engine) undraft(cs []store.Chunk) {
	e.draftMu.Lock()
	defer e.draftMu.Unlock()
	for _, c := range cs {
		delete(e.drafts, c.ID)
	}
}

// loadDrafts odtwarza po restarcie części trwających wysyłek.
func (e *Engine) loadDrafts() error {
	rows, err := e.S.DB.Query(`SELECT u.bucket,p.doc FROM uploads u JOIN parts p ON p.upload=u.id`)
	if err != nil {
		return err
	}
	m := map[string]*draft{}
	for rows.Next() {
		var n string
		var doc []byte
		var p struct {
			Chunks []store.Chunk `json:"c"`
		}
		if err := errors.Join(rows.Scan(&n, &doc), json.Unmarshal(doc, &p)); err != nil {
			rows.Close()
			return err
		}
		if b, err := e.Bucket(n); err == nil && e.friend(b.Owner) != nil {
			for _, c := range p.Chunks {
				m[c.ID] = &draft{bucket: n, size: c.Sealed, at: time.Now()}
			}
		}
	}
	rows.Close()
	for id, d := range m {
		pl, err := e.places(id)
		if err != nil {
			return err
		}
		for p := range pl {
			d.provs = append(d.provs, p)
		}
	}
	e.draftMu.Lock()
	defer e.draftMu.Unlock()
	e.drafts = m
	return rows.Err()
}

// sweepDrafts zapomina kawałki porzuconych wysyłek, gdy nie ma ich już na dyskach.
func (e *Engine) sweepDrafts(now time.Time) error {
	e.draftMu.Lock()
	var ids []string
	for id, d := range e.drafts {
		if now.Sub(d.at) > 10*time.Minute {
			ids = append(ids, id)
		}
	}
	e.draftMu.Unlock()
	for _, id := range ids {
		var busy bool
		if err := e.S.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM places WHERE chunk=?1) OR EXISTS(SELECT 1 FROM parts WHERE instr(doc,?1)>0)`, id).Scan(&busy); err != nil {
			return err
		}
		if !busy && !e.Cache.Has(id) {
			e.undraft([]store.Chunk{{ID: id}})
		}
	}
	return nil
}
