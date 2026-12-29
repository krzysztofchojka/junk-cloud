// Package engine łączy providerów, cache i bazę: zapis w kopiach, odczyt
// z najlepszego źródła, naprawa braków i sprzątanie.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

// Peers to reszta sieci widziana przez silnik.
type Peers interface {
	Online() []string // ID pełnych node'ów online, bez tego
	Driver(node, providerID string) provider.Driver
	FetchChunk(ctx context.Context, chunk string, size int64) (io.ReadCloser, error)
	Refresh(ctx context.Context) // dociągnij metadane od wszystkich
	// Settled: widać wszystkie node'y albo ich brak trwa już dłużej. Zapobiega
	// podwójnej naprawie tuż po starcie lub chwilowym zerwaniu łącza.
	Settled() bool
	// ClockOK: zegar zgadza się z zegarami połączonych node'ów.
	ClockOK() bool
	// Confirm czeka chwilę, aż własne zmiany potwierdzi choć jeden inny node.
	Confirm(ctx context.Context)
}

type noPeers struct{}

func (noPeers) Online() []string                      { return nil }
func (noPeers) Driver(string, string) provider.Driver { return nil }
func (noPeers) FetchChunk(context.Context, string, int64) (io.ReadCloser, error) {
	return nil, provider.ErrOffline
}
func (noPeers) Refresh(context.Context) {}
func (noPeers) Settled() bool           { return true }
func (noPeers) ClockOK() bool           { return true }
func (noPeers) Confirm(context.Context) {}

type Engine struct {
	S     *store.Store
	Cache *Cache
	Peers Peers
	key   []byte // klucz klastra

	mu      sync.RWMutex
	provs   map[string]*prov
	buckets map[string]*Bucket

	flMu     sync.Mutex
	fetches  map[string]*fetch
	upMu     sync.Mutex
	ups      map[string]*upload // kawałek/pozycja w trakcie wysyłki
	pk       packer
	homes    homes
	placeCh  chan placeReq
	scan     chan struct{}
	friendMu sync.Mutex // sprawdzenie limitu i wpis do drafts naraz
	draftMu  sync.Mutex
	heldMu   sync.Mutex
	held     map[string]struct{}   // kawałki zapisów, których nie zna jeszcze baza
	rows     map[string]friendRows // pod draftMu
	drafts   map[string]*draft     // kawałek → niedokończony zapis znajomego
	placeEnd chan struct{}         // zamknięty, gdy placeLoop już nie odbiera
	ctx      context.Context
	wg       sync.WaitGroup
}

type prov struct {
	*provider.Managed
	P    store.Provider
	raw  string
	used int64
}

type Bucket struct {
	store.Bucket
	key []byte
}

func New(s *store.Store, c *Cache, key []byte) *Engine {
	return &Engine{S: s, Cache: c, Peers: noPeers{}, key: key, provs: map[string]*prov{}, buckets: map[string]*Bucket{},
		fetches: map[string]*fetch{}, ups: map[string]*upload{}, pk: packer{open: map[string]*pack{}}, homes: homes{m: map[string]home{}}, held: map[string]struct{}{}, drafts: map[string]*draft{}, placeCh: make(chan placeReq, 1024), placeEnd: make(chan struct{}), scan: make(chan struct{}, 1)}
}

func (e *Engine) Seal(v any, aad string) []byte {
	b, _ := json.Marshal(v)
	return crypt.SealBox(e.key, b, aad)
}

func (e *Engine) Unseal(b []byte, aad string, v any) error {
	p, err := crypt.OpenBox(e.key, b, aad)
	if err != nil {
		return err
	}
	return json.Unmarshal(p, v)
}

// Start uruchamia pętle; kończą się wraz z ctx.
func (e *Engine) Start(ctx context.Context) error {
	e.ctx = ctx
	if err := e.Reload(); err != nil {
		return err
	}
	if err := e.dropOrphanPins(); err != nil {
		return err
	}
	if err := errors.Join(e.recoverPacks(), e.loadDrafts()); err != nil {
		return err
	}
	e.loop(e.placeLoop)
	e.loop(e.pingLoop)
	e.loop(e.repairLoop)
	e.loop(e.gcLoop)
	e.loop(e.scrubLoop)
	e.loop(e.trafficLoop)
	return nil
}

func (e *Engine) Wait() { e.wg.Wait() }

func (e *Engine) loop(f func()) { e.wg.Add(1); go func() { defer e.wg.Done(); f() }() }

func (e *Engine) sleep(d time.Duration) bool {
	select {
	case <-e.ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// Changed reaguje na zmiany w bazie, własne i cudze.
func (e *Engine) Changed(recs []store.Rec) {
	cfg, ver := false, false
	for _, r := range recs {
		switch r.Kind {
		case store.KProvider, store.KBucket:
			cfg = true
		case store.KVersion:
			ver = ver || r.Node != e.S.Node
		}
	}
	if cfg {
		if err := e.Reload(); err != nil {
			log.Print("konfiguracja: ", err)
		}
	}
	if cfg || ver {
		e.Kick()
	}
}

// ErrPart: "nie ma takiego pliku" byłoby nieprawdą, skoro lista nie jest pełna.
var ErrPart = errors.New("ten serwer pobiera jeszcze listę plików z sieci")

func (e *Engine) Kick() {
	select {
	case e.scan <- struct{}{}:
	default:
	}
}

func (e *Engine) Reload() error {
	ps, err := store.All[store.Provider](e.S, store.KProvider)
	if err != nil {
		return err
	}
	bs, err := store.All[store.Bucket](e.S, store.KBucket)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	nb := map[string]*Bucket{}
	for n, b := range bs {
		x := &Bucket{Bucket: b}
		if b.Encrypt {
			if x.key, err = crypt.OpenBox(e.key, b.Key, "bucket/"+n); err != nil {
				log.Printf("bucket %s: klucz nie pasuje: %v", n, err)
				continue
			}
		}
		nb[n] = x
	}
	e.buckets = nb
	np := map[string]*prov{}
	for id, p := range ps {
		raw, _ := json.Marshal(p)
		if o := e.provs[id]; o != nil && o.raw == string(raw) {
			np[id] = o
			continue
		}
		d, err := e.driver(p)
		if err != nil {
			log.Printf("provider %s: %v", p.Name, err)
			continue
		}
		m := provider.Manage(id, d, provider.Limits{RateBps: p.RateBps, RPM: p.RPM, Parallel: p.Parallel})
		x := &prov{Managed: m, P: p, raw: string(raw)}
		if o := e.provs[id]; o != nil {
			x.used = o.used
		}
		name := p.Name
		m.OnState = func(old, cur, msg string) {
			lvl := "info"
			if cur == "offline" {
				lvl = "error"
			}
			go e.S.Event(lvl, name, "stan: %s → %s %s", old, cur, msg)
			if cur != "offline" {
				e.Kick()
			}
		}
		m.OnBytes = func(up, dn int64) { go e.traffic(id, up, dn) }
		np[id] = x
		if e.provs[id] == nil && e.ctx != nil { // od razu zmierz miejsce nowego dysku
			go func() {
				c, f := context.WithTimeout(e.ctx, 20*time.Second)
				defer f()
				x.Ping(c)
			}()
		}
	}
	e.provs = np
	return nil
}

func (e *Engine) driver(p store.Provider) (provider.Driver, error) {
	if p.Node != "" && p.Node != e.S.Node {
		if d := e.Peers.Driver(p.Node, p.ID); d != nil {
			return d, nil
		}
		return nil, errors.New("dysk innego node'a, a sieć jest wyłączona")
	}
	sec := map[string]string{}
	if len(p.Secret) > 0 {
		if err := e.Unseal(p.Secret, "provider/"+p.ID, &sec); err != nil {
			return nil, err
		}
	}
	return provider.New(p.Type, p.ID, p.Root, p.Params, sec)
}

func (e *Engine) traffic(id string, up, dn int64) {
	e.S.DB.Exec(`INSERT INTO traffic VALUES(?,?,?,?) ON CONFLICT(provider,month) DO UPDATE SET up=up+excluded.up,down=down+excluded.down`,
		id, time.Now().UTC().Format("2006-01"), up, dn)
}

func (e *Engine) overMonth(p *prov, down bool) bool {
	if p.P.MonthUp == 0 && p.P.MonthDn == 0 {
		return false
	}
	u, d := e.monthTraffic(p.ID)
	if down {
		return p.P.MonthDn > 0 && d >= p.P.MonthDn
	}
	return p.P.MonthUp > 0 && u >= p.P.MonthUp
}

func thisMonth() string { return time.Now().UTC().Format("2006-01") }

// monthTraffic sumuje własny licznik i ostatnio ogłoszone liczniki innych.
func (e *Engine) monthTraffic(id string) (up, down int64) {
	e.S.DB.QueryRow(`SELECT up,down FROM traffic WHERE provider=? AND month=?`, id, thisMonth()).Scan(&up, &down)
	rows, err := e.S.DB.Query(`SELECT doc FROM entities WHERE kind=? AND key>? AND key<? AND key<>? AND del=0`, store.KTraffic, id+"/", id+"0", id+"/"+e.S.Node)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var t store.Traffic
		if rows.Scan(&b) == nil && unjson(b, &t) == nil && t.Month == thisMonth() {
			up += t.Up
			down += t.Down
		}
	}
	return
}

// trafficLoop ogłasza liczniki tego node'a, gdy urosły o ponad 16 MiB.
func (e *Engine) trafficLoop() {
	for e.sleep(5 * time.Minute) {
		var ws []store.Write
		for _, p := range e.allProvs() {
			cur := store.Traffic{Month: thisMonth()}
			e.S.DB.QueryRow(`SELECT up,down FROM traffic WHERE provider=? AND month=?`, p.ID, cur.Month).Scan(&cur.Up, &cur.Down)
			var old store.Traffic
			k := p.ID + "/" + e.S.Node
			e.S.Get(store.KTraffic, k, &old)
			if old.Month != cur.Month {
				old = store.Traffic{}
			}
			if cur.Up+cur.Down-old.Up-old.Down > 16<<20 {
				ws = append(ws, store.Write{Kind: store.KTraffic, Key: k, Doc: cur})
			}
		}
		if len(ws) > 0 {
			e.S.Put(ws...)
		}
	}
}

func (e *Engine) Bucket(n string) (*Bucket, error) {
	if !e.S.Full() {
		return nil, ErrPart
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if b := e.buckets[n]; b != nil {
		return b, nil
	}
	return nil, store.ErrNotFound
}

func (e *Engine) Buckets() []*Bucket {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var o []*Bucket
	for _, b := range e.buckets {
		o = append(o, b)
	}
	return o
}

func (e *Engine) prov(id string) *prov { e.mu.RLock(); defer e.mu.RUnlock(); return e.provs[id] }

func (e *Engine) allProvs() []*prov {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var o []*prov
	for _, p := range e.provs {
		o = append(o, p)
	}
	return o
}

// LocalDriver udostępnia innym node'om lokalny dysk tego node'a.
func (e *Engine) LocalDriver(id string) (*provider.Managed, error) {
	p := e.prov(id)
	if p == nil || p.P.Node != e.S.Node {
		return nil, provider.ErrOffline
	}
	return p.Managed, nil
}

type ProvStatus struct {
	provider.Health
	Bytes  int64 `json:"bytes"` // nasze dane
	Chunks int64 `json:"chunks"`
	Up     int64 `json:"month_up_used"`
	Down   int64 `json:"month_down_used"`
}

func (e *Engine) ProvStatus(id string) ProvStatus {
	s := e.ProvLive(id)
	c, _ := e.S.StoredOn(id)
	s.Chunks, s.Bytes = c.N, c.Bytes
	return s
}

// ProvLive to stan dysku bez liczenia danych.
func (e *Engine) ProvLive(id string) ProvStatus {
	var s ProvStatus
	if p := e.prov(id); p != nil {
		s.Health = p.Health()
	} else {
		s.State = "offline"
		s.LastErr = "sterownik nie wystartował (szczegóły w logu)"
	}
	s.Up, s.Down = e.monthTraffic(id)
	return s
}

// TestProvider sprawdza zapis, odczyt i usuwanie przed dodaniem providera.
func (e *Engine) TestProvider(ctx context.Context, p store.Provider) error {
	d, err := e.driver(p)
	if err != nil {
		return err
	}
	if _, err := d.Ping(ctx); err != nil {
		return fmt.Errorf("połączenie: %w", err)
	}
	data := crypt.Random(4096)
	n := "test/" + crypt.ID()
	rid, err := d.Put(ctx, n, 4096, func() (io.ReadCloser, error) { return io.NopCloser(bytesReader(data)), nil })
	if err != nil {
		return fmt.Errorf("zapis: %w", err)
	}
	defer d.Delete(context.WithoutCancel(ctx), n, rid)
	r, err := d.Get(ctx, n, rid, 100, 1000)
	if err != nil {
		return fmt.Errorf("odczyt: %w", err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != string(data[100:1100]) {
		return fmt.Errorf("odczytane dane się nie zgadzają: %v", err)
	}
	return nil
}

// Wake sprawdza dysk od razu, bez czekania na kolejną rundę pingów.
func (e *Engine) Wake(id string) {
	if p := e.prov(id); p != nil && e.ctx != nil {
		c, f := context.WithTimeout(e.ctx, 20*time.Second)
		defer f()
		p.Ping(c)
	}
}

func (e *Engine) pingLoop() {
	for {
		var wg sync.WaitGroup
		for _, p := range e.allProvs() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, f := context.WithTimeout(e.ctx, 20*time.Second)
				defer f()
				if p.P.Node == "" { // limity konta dzielą się na dostępne node'y
					p.Share(1 + len(e.Peers.Online()))
				}
				p.Ping(c)
				if u, err := e.S.StoredOn(p.ID); err == nil {
					e.mu.Lock()
					p.used = u.Bytes
					e.mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if !e.sleep(30 * time.Second) {
			return
		}
	}
}

// rank: stabilny, wspólny dla wszystkich node'ów wybór "kto się tym zajmie".
func rank(a, b string) uint64 {
	h := sha256.Sum256([]byte(a + "|" + b))
	return binary.BigEndian.Uint64(h[:])
}

// Leader: node o najniższym ID wśród dostępnych robi prace porządkowe.
func (e *Engine) Leader() bool {
	for _, n := range e.Peers.Online() {
		if n < e.S.Node {
			return false
		}
	}
	return true
}
