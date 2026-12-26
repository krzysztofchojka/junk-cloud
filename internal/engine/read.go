package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

func unjson(b []byte, v any) error { return json.Unmarshal(b, v) }

// Head znajduje obiekt; gdy go nie ma (albo bucket tego wymaga), pyta sieć.
func (e *Engine) Head(ctx context.Context, b *Bucket, key string) (string, *store.Version, error) {
	if b.AskPeers {
		e.Peers.Refresh(ctx)
	}
	vid, v, err := e.S.Head(b.Name, key)
	if errors.Is(err, store.ErrNotFound) && !b.AskPeers {
		e.Peers.Refresh(ctx)
		vid, v, err = e.S.Head(b.Name, key)
	}
	return vid, v, err
}

// fetch to kawałek pobierany do cache; czytelnicy dostają dane w trakcie.
type fetch struct {
	mu   sync.Mutex
	cond *sync.Cond
	f    *os.File
	have int64
	err  error
	done bool
	refs int
	gone chan struct{} // nikt już nie czeka
}

func (f *fetch) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	for f.have < off+int64(len(p)) && !f.done {
		f.cond.Wait()
	}
	ok, err := f.have >= off+int64(len(p)), f.err
	f.mu.Unlock()
	if !ok {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	return f.f.ReadAt(p, off)
}

func (f *fetch) Close() error {
	f.mu.Lock()
	f.refs--
	last := f.refs == 0 && f.done
	f.mu.Unlock()
	if last {
		f.f.Close()
	}
	return nil
}

// open zwraca kawałek z cache albo zaczyna (lub dołącza do) pobierania.
func (e *Engine) open(c store.Chunk, cold bool) (chunkSource, error) {
	if f, err := e.Cache.Open(c.ID, cold); err == nil {
		return f, nil
	}
	e.flMu.Lock()
	defer e.flMu.Unlock()
	if f := e.fetches[c.ID]; f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.done {
			f.refs++
			return f, nil
		}
	}
	if f, err := e.Cache.Open(c.ID, cold); err == nil { // skończyło się w międzyczasie
		return f, nil
	}
	t, err := e.Cache.tmp()
	if err != nil {
		return nil, err
	}
	f := &fetch{f: t, refs: 2} // czytelnik + pobierający
	e.Cache.hold(c.Sealed)
	f.cond = sync.NewCond(&f.mu)
	e.fetches[c.ID] = f
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		err := e.download(c, f)
		e.Cache.unreserve(c.Sealed)
		kept := false
		if err == nil {
			e.Cache.mu.Lock()
			room := e.Cache.evict(c.Sealed)
			e.Cache.mu.Unlock()
			kept = room && e.Cache.add(c.ID, t.Name(), c.Sealed, 0, cold) == nil
		}
		if !kept {
			os.Remove(t.Name()) // otwarty deskryptor nadal działa
		}
		e.flMu.Lock()
		delete(e.fetches, c.ID)
		e.flMu.Unlock()
		f.mu.Lock()
		f.done, f.err = true, err
		f.cond.Broadcast()
		f.mu.Unlock()
		f.Close()
	}()
	return f, nil
}

type source struct {
	name string
	id   string  // "" = cache innych serwerów
	bps  float64 // szacowana prędkość
	wait float64 // sekundy do pierwszego bajta
	lag  func(n int64, d time.Duration)
	get  func(ctx context.Context, off int64) (io.ReadCloser, error)
}

// cost szacuje, ile sekund zajmie pobranie n bajtów.
func (s *source) cost(n int64) float64 { return s.wait + float64(n)/s.bps }

func (e *Engine) sources(c store.Chunk) ([]*source, error) {
	pl, err := e.places(c.ID)
	if err != nil {
		return nil, err
	}
	var o []*source
	for id, p := range pl {
		pr := e.prov(id)
		if pr == nil {
			continue
		}
		s := &source{name: pr.P.Name, id: id, bps: pr.DownSpeed(), wait: float64(pr.Health().LatencyMs) / 1000, lag: pr.Lag,
			get: func(ctx context.Context, off int64) (io.ReadCloser, error) {
				return pr.Get(ctx, p.Blob, p.RID, p.Off+off, p.Len-off)
			}}
		if s.bps <= 0 { // jeszcze nie mierzony
			s.bps, s.wait = 20<<20, s.wait+0.5
		}
		if !pr.Online() || pr.P.State == "dead" || e.overMonth(pr, true) {
			s.wait += 1000
		}
		o = append(o, s)
	}
	// Szybki dysk wygrywa z siecią serwerów, wolny z nią przegrywa.
	return append(o, &source{name: "cache sieci", wait: 3, bps: 1 << 40, lag: func(int64, time.Duration) {},
		get: func(ctx context.Context, off int64) (io.ReadCloser, error) {
			r, err := e.Peers.FetchChunk(ctx, c.ID, c.Sealed)
			if err == nil && off > 0 {
				if _, err = io.CopyN(io.Discard, r, off); err != nil {
					r.Close()
				}
			}
			return r, err
		}}), nil
}

const (
	stall      = 10 * time.Second // tyle ciszy oznacza awarię
	maxSwitch  = 3
	switchTick = 500 * time.Millisecond
)

// slowGrace: tyle czasu dysk ma na rozpędzenie. Zmienna, bo testy ją skracają.
var slowGrace = 3 * time.Second

var errSlow = errors.New("za wolno, szybszy jest inny dysk")

// download pobiera kawałek; po błędzie, zastoju lub zamuleniu kontynuuje od
// tego samego miejsca z innego źródła.
func (e *Engine) download(c store.Chunk, f *fetch) error {
	src, err := e.sources(c)
	if err != nil {
		return err
	}
	var errs []error
	used := map[*source]bool{}
	switches := 0
	for len(src) > 0 {
		left := c.Sealed - f.have
		sort.SliceStable(src, func(i, j int) bool { return src[i].cost(left) < src[j].cost(left) })
		s := src[0]
		var alt *source
		for _, x := range src[1:] {
			if x.id != "" && switches < maxSwitch { // nie wiadomo, czy inny serwer ma ten kawałek
				alt = x
				break
			}
		}
		had := f.have
		err := e.pull(s, alt, c, f)
		if f.have > had {
			used[s] = true
		}
		if errors.Is(err, errSlow) {
			switches++
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.name, err))
			if errors.Is(err, provider.ErrNotExist) && s.id != "" {
				e.lost(c.ID, s.id, "plik zniknął")
			}
			src = src[1:]
			continue
		}
		if c.Sum == "" || fileSum(f.f, c.Sealed) == c.Sum {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: zła suma kontrolna", s.name))
		e.S.Event("error", s.name, "kawałek %s ma złą sumę kontrolną", c.ID[:8])
		if len(used) == 1 {
			if s.id != "" {
				e.lost(c.ID, s.id, "uszkodzony")
			}
			src = src[1:]
		}
		// Przy kilku źródłach winny może być dowolny: od nowa, każde z osobna.
		switches = maxSwitch
		clear(used)
		f.mu.Lock()
		f.have = 0
		f.mu.Unlock()
	}
	return fmt.Errorf("kawałek %s niedostępny: %w", c.ID[:8], errors.Join(errs...))
}

// pull pobiera kawałek z jednego źródła od miejsca, w którym skończyło
// poprzednie. Przerywa z errSlow, gdy alt skończyłby co najmniej dwa razy szybciej.
func (e *Engine) pull(s, alt *source, c store.Chunk, f *fetch) error {
	ctx, cancel := context.WithCancelCause(e.ctx)
	defer cancel(nil)
	w := time.AfterFunc(stall, func() { cancel(errors.New("brak danych przez 10 s")) })
	defer w.Stop()
	start, from := time.Now(), f.have
	if alt != nil {
		stop, gone := make(chan struct{}), make(chan struct{})
		defer func() { close(stop); <-gone }()
		go func() {
			defer close(gone)
			t := time.NewTicker(switchTick)
			defer t.Stop()
			at, was := start, from // początek mierzonego okna
			for {
				select {
				case <-stop:
					return
				case now := <-t.C:
					d := now.Sub(at)
					if d < slowGrace {
						continue
					}
					f.mu.Lock()
					have := f.have
					f.mu.Unlock()
					bps := max(1, float64(have-was)/d.Seconds())
					left := c.Sealed - have
					if float64(left)/bps > 2*alt.cost(left)+1 {
						s.bps = bps
						s.lag(have-was, d)
						cancel(errSlow)
						return
					}
					at, was = now, have
				}
			}
		}()
	}
	err := func() error {
		r, err := s.get(ctx, from)
		if err != nil {
			return err
		}
		defer r.Close()
		buf := make([]byte, 128<<10)
		for f.have < c.Sealed {
			n, err := r.Read(buf[:min(int64(len(buf)), c.Sealed-f.have)])
			w.Reset(stall)
			if n > 0 {
				if _, e := f.f.WriteAt(buf[:n], f.have); e != nil {
					return e
				}
				f.mu.Lock()
				f.have += int64(n)
				f.cond.Broadcast()
				f.mu.Unlock()
			}
			if err != nil && f.have < c.Sealed {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return err
			}
		}
		return nil
	}()
	if x := context.Cause(ctx); err != nil && x != nil {
		return x
	}
	return err
}

func fileSum(f io.ReaderAt, n int64) string {
	h := sha256.New()
	io.Copy(h, io.NewSectionReader(f, 0, n))
	return hex.EncodeToString(h.Sum(nil))
}

// sealedReader daje postać do wysłania: z cache albo z innego źródła.
func (e *Engine) sealedReader(ctx context.Context, chunk string, size int64) (io.ReadCloser, error) {
	c := store.Chunk{ID: chunk, Sealed: size, Sum: e.chunkSum(chunk)}
	s, err := e.open(c, true)
	if err != nil {
		return nil, err
	}
	if f, ok := s.(*fetch); ok {
		// Przed powieleniem kopii trzeba znać całość i jej sumę.
		f.mu.Lock()
		for !f.done {
			f.cond.Wait()
		}
		err := f.err
		f.mu.Unlock()
		if err != nil {
			f.Close()
			return nil, err
		}
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(s, 0, size), s}, nil
}

func (e *Engine) chunkSum(chunk string) string {
	var vid string
	if e.S.DB.QueryRow(`SELECT vid FROM chunks WHERE chunk=? LIMIT 1`, chunk).Scan(&vid) != nil {
		return ""
	}
	var v store.Version
	if e.S.Get(store.KVersion, vid, &v) == nil {
		for _, c := range v.Chunks {
			if c.ID == chunk {
				return c.Sum
			}
		}
	}
	return ""
}

// ServeSealed wydaje innemu node'owi kawałek, jeśli jest w cache.
func (e *Engine) ServeSealed(chunk string) (io.ReadCloser, int64, error) {
	f, err := e.Cache.Open(chunk, true)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// Reader czyta zakres obiektu, pobierając kilka kawałków naprzód.
type Reader struct {
	e      *Engine
	b      *Bucket
	v      *store.Version
	dek    []byte
	i      int   // następny kawałek
	skip   int64 // przesunięcie w pierwszym kawałku
	left   int64
	cur    *decReader
	ahead  map[int]chunkSource
	window int
}

func (e *Engine) Open(b *Bucket, v *store.Version, off, n int64) (*Reader, error) {
	dek, err := b.OpenDEK(v.DEK)
	if err != nil {
		return nil, fmt.Errorf("klucz pliku: %w", err)
	}
	r := &Reader{e: e, b: b, v: v, dek: dek, left: n, ahead: map[int]chunkSource{}, window: max(1, b.ReadAhead)}
	for r.i < len(v.Chunks) && off >= v.Chunks[r.i].Size {
		off -= v.Chunks[r.i].Size
		r.i++
	}
	r.skip = off
	return r, nil
}

func (r *Reader) src(i int) (chunkSource, error) {
	if s := r.ahead[i]; s != nil {
		delete(r.ahead, i)
		return s, nil
	}
	return r.open(i)
}

// open liczy trafienia tylko dla klientów; wysyłanie kopii też czyta cache,
// ale nic nie mówi o jego skuteczności.
func (r *Reader) open(i int) (chunkSource, error) {
	s, err := r.e.open(r.v.Chunks[i], r.b.NoCache)
	if _, hit := s.(*cfile); hit {
		r.e.Cache.hits.Add(1)
	} else if err == nil {
		r.e.Cache.misses.Add(1)
	}
	return s, err
}

func (r *Reader) Read(p []byte) (int, error) {
	for {
		if r.left <= 0 {
			return 0, io.EOF
		}
		if r.cur == nil {
			if r.i >= len(r.v.Chunks) {
				return 0, io.ErrUnexpectedEOF
			}
			c := r.v.Chunks[r.i]
			s, err := r.src(r.i)
			if err != nil {
				return 0, err
			}
			// Zapas tylko w granicach żądanego zakresu.
			rest := r.left - (c.Size - r.skip)
			for j := r.i + 1; j < len(r.v.Chunks) && j <= r.i+r.window && rest > 0; j++ {
				if r.ahead[j] == nil {
					if a, err := r.open(j); err == nil {
						r.ahead[j] = a
					}
				}
				rest -= r.v.Chunks[j].Size
			}
			var cc *crypt.ChunkCipher
			if r.dek != nil {
				if cc, err = crypt.NewChunkCipher(r.dek, c.ID, c.Size); err != nil {
					s.Close()
					return 0, err
				}
			}
			r.cur = &decReader{src: s, cc: cc, size: c.Size, pos: r.skip}
			r.skip = 0
			r.i++
		}
		if int64(len(p)) > r.left {
			p = p[:r.left]
		}
		n, err := r.cur.Read(p)
		r.left -= int64(n)
		if err == io.EOF {
			r.cur.src.Close()
			r.cur = nil
			if n == 0 {
				continue
			}
			err = nil
		}
		return n, err
	}
}

func (r *Reader) Close() error {
	if r.cur != nil {
		r.cur.src.Close()
		r.cur = nil
	}
	for _, s := range r.ahead {
		s.Close()
	}
	clear(r.ahead)
	return nil
}

var numbered = regexp.MustCompile(`^(.*?)(\d+)(\.[A-Za-z0-9]+)$`)

// PrefetchNext dla streamingu ściąga kolejne segmenty: seg_41.ts → 42, 43…
func (e *Engine) PrefetchNext(b *Bucket, key string) {
	if b.Profile != "streaming" || b.ReadAhead <= 0 {
		return
	}
	m := numbered.FindStringSubmatch(path.Base(key))
	if m == nil {
		return
	}
	n, err := strconv.ParseInt(m[2], 10, 63)
	if err != nil {
		return
	}
	w := 0
	if m[2][0] == '0' {
		w = len(m[2])
	}
	dir := key[:len(key)-len(path.Base(key))]
	for i := 1; i <= b.ReadAhead; i++ {
		_, v, err := e.S.Head(b.Name, fmt.Sprintf("%s%s%0*d%s", dir, m[1], w, n+int64(i), m[3]))
		if err != nil {
			return
		}
		for _, c := range v.Chunks {
			if !e.Cache.Has(c.ID) {
				if s, err := e.open(c, false); err == nil {
					s.Close()
				}
			}
		}
	}
}
