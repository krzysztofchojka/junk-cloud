package engine

import (
	"container/list"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"junkcloud/internal/crypt"
)

// ErrCopies: dyski bucketu nie przyjęły tylu kopii, ilu wymaga.
var ErrCopies = errors.New("za mało kopii")

var ErrBusy = errors.New("cache pełny danych czekających na wysłanie")

// Cache trzyma kawałki w postaci takiej, jak u providera (czyli zaszyfrowanej).
// Plik "<id>.pin" nie ma jeszcze żadnej kopii i nie może zostać usunięty.
//
// Reszta czeka na usunięcie w trzech kolejkach, żeby duża wysyłka nie
// wypychała danych, które ktoś naprawdę czyta:
//
//	spare  zapisane, mają już wszystkie kopie i nikt ich nie czytał: znikają pierwsze
//	used   czytane; od najdawniej używanych
//	owed   wolniejszy dysk wciąż czeka na swoją kopię; usunięcie oznacza
//	       ponowne pobranie z szybszego dysku, więc trzymamy do połowy cache
type Cache struct {
	dir string
	mu  sync.Mutex
	max int64
	m   map[string]*centry
	q   [3]*list.List
	sum int64 // wszystko
	pin int64 // przypięte
	owe int64 // suma kolejki owed
	res int64 // zarezerwowane na trwające zapisy i pobierania

	wake chan struct{} // zamykany, gdy mogło zwolnić się miejsce

	hits, misses atomic.Int64 // tylko odczyty klientów
}

const (
	spare = iota
	used
	owed
)

type centry struct {
	id   string
	size int64
	pin  bool
	open int
	left int // ile kopii jeszcze brakuje; tylko dla kawałków zapisanych tutaj
	read bool
	tier int
	el   *list.Element // nil = przypięty
}

func OpenCache(dir string, max int64) (*Cache, error) {
	c := &Cache{dir: dir, max: max, m: map[string]*centry{}, wake: make(chan struct{})}
	for i := range c.q {
		c.q[i] = list.New()
	}
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return nil, err
	}
	tmp, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	for _, e := range tmp {
		os.RemoveAll(filepath.Join(dir, "tmp", e.Name()))
	}
	type old struct {
		e  *centry
		at time.Time
	}
	var l []old
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		id, pin := strings.CutSuffix(d.Name(), ".pin")
		i, err := d.Info()
		if err != nil || len(id) != 32 {
			return nil
		}
		e := &centry{id: id, size: i.Size(), pin: pin}
		c.m[id] = e
		c.sum += e.size
		if pin {
			c.pin += e.size
		} else {
			l = append(l, old{e, i.ModTime()})
		}
		return nil
	})
	slices.SortFunc(l, func(a, b old) int { return a.at.Compare(b.at) })
	for _, x := range l {
		c.queue(x.e, used, false)
	}
	return c, err
}

func (c *Cache) path(id string, pin bool) string {
	p := filepath.Join(c.dir, id[:2], id)
	if pin {
		p += ".pin"
	}
	return p
}

// queue ustawia kawałek w kolejce do usunięcia; first = jako pierwszy.
func (c *Cache) queue(e *centry, tier int, first bool) {
	c.unqueue(e)
	e.tier = tier
	if tier == owed {
		c.owe += e.size
	}
	if first {
		e.el = c.q[tier].PushFront(e)
	} else {
		e.el = c.q[tier].PushBack(e)
	}
}

func (c *Cache) unqueue(e *centry) {
	if e.el != nil {
		c.q[e.tier].Remove(e.el)
		e.el = nil
		if e.tier == owed {
			c.owe -= e.size
		}
	}
}

func (c *Cache) freed() { close(c.wake); c.wake = make(chan struct{}) }

func (c *Cache) forget(e *centry) {
	c.unqueue(e)
	c.sum -= e.size
	if e.pin {
		c.pin -= e.size
	}
	delete(c.m, e.id)
	c.freed()
}

func (c *Cache) SetMax(n int64) { c.mu.Lock(); c.max = n; c.evict(0); c.mu.Unlock() }

// victim wybiera kawałek do usunięcia albo nil.
func (c *Cache) victim() *centry {
	first := func(t int) *centry {
		for x := c.q[t].Front(); x != nil; x = x.Next() {
			if e := x.Value.(*centry); e.open == 0 {
				return e
			}
		}
		return nil
	}
	// Wysyłka idzie w kolejności zapisu, więc najnowszy kawałek będzie
	// potrzebny najpóźniej.
	last := func() *centry {
		for x := c.q[owed].Back(); x != nil; x = x.Prev() {
			if e := x.Value.(*centry); e.open == 0 {
				return e
			}
		}
		return nil
	}
	if e := first(spare); e != nil {
		return e
	}
	if c.owe > c.max/2 {
		if e := last(); e != nil {
			return e
		}
	}
	if e := first(used); e != nil {
		return e
	}
	return last()
}

// evict zwalnia miejsce na need bajtów; zwraca false, gdy się nie da.
func (c *Cache) evict(need int64) bool {
	for c.sum+c.res+need > c.max {
		e := c.victim()
		if e == nil {
			return false
		}
		os.Remove(c.path(e.id, false))
		c.forget(e)
	}
	return true
}

// reserve czeka na miejsce dla nowego zapisu (hamowanie nadawcy).
func (c *Cache) reserve(ctx context.Context, n int64, wait time.Duration) error {
	end := time.NewTimer(wait)
	defer end.Stop()
	for {
		c.mu.Lock()
		if c.evict(n) {
			c.res += n
			c.mu.Unlock()
			return nil
		}
		wake := c.wake
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			return ErrBusy
		case <-wake:
		}
	}
}

// hold robi miejsce na pobierany kawałek. Nie czeka: cache pełny przypiętych
// danych nie może zablokować odczytu.
func (c *Cache) hold(n int64) { c.mu.Lock(); c.evict(n); c.res += n; c.mu.Unlock() }

func (c *Cache) unreserve(n int64) { c.mu.Lock(); c.res -= n; c.freed(); c.mu.Unlock() }

func (c *Cache) tmp() (*os.File, error) { return os.CreateTemp(filepath.Join(c.dir, "tmp"), "c-*") }

// add przenosi gotowy plik tymczasowy do cache. copies > 0: świeży zapis,
// przypięty do pierwszej kopii; 0: pobrany z dysku.
func (c *Cache) add(id, tmp string, size int64, copies int, cold bool) error {
	pin := copies > 0
	p := c.path(id, pin)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[id]; ok {
		return os.Remove(tmp)
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	e := &centry{id: id, size: size, pin: pin, left: copies}
	c.m[id] = e
	c.sum += size
	if !pin {
		if cold {
			c.queue(e, spare, true)
		} else {
			c.queue(e, used, false)
		}
		return nil
	}
	c.pin += size
	if d, err := os.Open(filepath.Dir(p)); err == nil {
		err = d.Sync()
		d.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// copied odnotowuje jedną gotową kopię: pierwsza odpina kawałek, ostatnia
// zwalnia go do usunięcia.
func (c *Cache) copied(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[id]
	if e == nil || (!e.pin && e.left == 0) {
		return
	}
	if e.pin {
		if os.Rename(c.path(id, true), c.path(id, false)) != nil {
			return
		}
		e.pin = false
		c.pin -= e.size
	}
	e.left = max(0, e.left-1)
	switch {
	case e.left > 0:
		if e.el == nil {
			c.queue(e, owed, false)
		}
	case e.read:
		c.queue(e, used, false)
	default:
		c.queue(e, spare, false)
	}
	c.freed()
}

func (c *Cache) drop(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[id]; e != nil {
		os.Remove(c.path(id, e.pin))
		c.forget(e)
	}
}

func (c *Cache) Has(id string) bool { c.mu.Lock(); defer c.mu.Unlock(); return c.m[id] != nil }

func (c *Cache) isPinned(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[id]
	return e != nil && e.pin
}

func (c *Cache) pinned() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var o []string
	for id, e := range c.m {
		if e.pin {
			o = append(o, id)
		}
	}
	return o
}

type cfile struct {
	*os.File
	c  *Cache
	e  *centry
	mu sync.Once
}

func (f *cfile) Close() error {
	f.mu.Do(func() {
		f.c.mu.Lock()
		if f.e.open--; f.e.open == 0 {
			f.c.freed()
		}
		f.c.mu.Unlock()
	})
	return f.File.Close()
}

// Open zwraca plik kawałka. cold = nie odświeżaj, by nie wypychał innych danych.
func (c *Cache) Open(id string, cold bool) (*cfile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[id]
	if e == nil {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(c.path(id, e.pin))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) { // ktoś usunął plik z zewnątrz
			c.forget(e)
		}
		return nil, err
	}
	e.open++
	if !cold {
		e.read = true
		if e.el != nil && e.tier != owed {
			c.queue(e, used, false)
		}
	}
	return &cfile{File: f, c: c, e: e}, nil
}

type CacheStats struct {
	Max, Used, Pinned, Owed, Hits, Misses int64
	Count                                 int
}

func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{Max: c.max, Used: c.sum, Pinned: c.pin, Owed: c.owe, Hits: c.hits.Load(), Misses: c.misses.Load(), Count: len(c.m)}
}

// chunkSource to kawałek z cache albo właśnie pobierany.
type chunkSource interface {
	io.ReaderAt
	io.Closer
}

// decReader czyta jawną treść kawałka od pozycji pos.
type decReader struct {
	src    chunkSource
	cc     *crypt.ChunkCipher // nil = bez szyfrowania
	size   int64              // jawny rozmiar
	pos    int64
	buf    []byte
	sealed []byte
}

func (d *decReader) Read(p []byte) (int, error) {
	if len(d.buf) == 0 {
		if d.pos >= d.size {
			return 0, io.EOF
		}
		i := d.pos / crypt.Frame
		n := min(crypt.Frame, d.size-i*crypt.Frame)
		skip := d.pos - i*crypt.Frame
		if d.cc == nil {
			d.sealed = grow(d.sealed, n-skip)
			if err := readAt(d.src, d.sealed, d.pos); err != nil {
				return 0, err
			}
			d.buf = d.sealed
		} else {
			d.sealed = grow(d.sealed, n+crypt.Overhead)
			if err := readAt(d.src, d.sealed, i*crypt.SealedFr); err != nil {
				return 0, err
			}
			pl, err := d.cc.Open(d.sealed[:0], d.sealed, i)
			if err != nil {
				return 0, err
			}
			d.buf = pl[skip:]
		}
	}
	n := copy(p, d.buf)
	d.buf = d.buf[n:]
	d.pos += int64(n)
	return n, nil
}

func grow(b []byte, n int64) []byte {
	if int64(cap(b)) < n {
		return make([]byte, n, crypt.SealedFr)
	}
	return b[:n]
}

func readAt(r io.ReaderAt, b []byte, off int64) error {
	n, err := r.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return err
}
