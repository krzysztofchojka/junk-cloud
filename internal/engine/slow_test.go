package engine

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
)

// slowDisk dławi odczyt i zapis do bps bajtów na sekundę (0 = bez limitu).
type slowDisk struct {
	provider.Driver
	bps   atomic.Int64
	reads atomic.Int64 // wydane bajty
}

type slowBody struct {
	io.ReadCloser
	ctx context.Context
	d   *slowDisk
	n   *atomic.Int64
}

func (b slowBody) Read(p []byte) (int, error) {
	if v := b.d.bps.Load(); v > 0 {
		p = p[:min(len(p), 16<<10)]
		select {
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		case <-time.After(time.Duration(float64(len(p)) / float64(v) * float64(time.Second))):
		}
	}
	n, err := b.ReadCloser.Read(p)
	if b.n != nil {
		b.n.Add(int64(n))
	}
	return n, err
}

func (d *slowDisk) Get(ctx context.Context, blob, rid string, off, n int64) (io.ReadCloser, error) {
	r, err := d.Driver.Get(ctx, blob, rid, off, n)
	if err != nil {
		return nil, err
	}
	return slowBody{r, ctx, d, &d.reads}, nil
}

func (d *slowDisk) Put(ctx context.Context, blob string, size int64, body provider.Body) (string, error) {
	return d.Driver.Put(ctx, blob, size, func() (io.ReadCloser, error) {
		r, err := body()
		if err != nil {
			return nil, err
		}
		return slowBody{r, ctx, d, nil}, nil
	})
}

func (r *rig) slow(id string) *slowDisk {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	o := r.e.provs[id]
	d := &slowDisk{Driver: o.D}
	r.e.provs[id] = &prov{Managed: provider.Manage(id, d, provider.Limits{}), P: o.P, raw: o.raw}
	return d
}

// Dysk, który zamulił w trakcie pracy: odczyt przechodzi na drugi, a następne
// kawałki od razu zaczynają od szybszego.
func TestSlowDiskIsSwitched(t *testing.T) {
	slowGrace = 600 * time.Millisecond
	defer func() { slowGrace = 3 * time.Second }()
	r := newRig(t, 100<<20)
	a, bb := r.slow("A"), r.slow("B")
	b := r.bucket("b", "all", []string{"A"}, []string{"B"})
	b.ChunkSize = 4 << 20
	d := crypt.Random(4 << 20)
	if err := r.put(b, "x", d); err != nil {
		t.Fatal(err)
	}
	r.until("start", healthy)
	read := func() time.Duration {
		// Poprzednie pobranie musi się skończyć, inaczej dopiero po dropCache
		// dołoży kawałek do cache i ten odczyt nie ruszy żadnego dysku.
		for busy := true; busy; time.Sleep(time.Millisecond) {
			r.e.flMu.Lock()
			busy = len(r.e.fetches) > 0
			r.e.flMu.Unlock()
		}
		r.dropCache()
		_, v, err := r.e.Head(context.Background(), b, "x")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		x, err := r.e.Open(b, v, 0, v.Size)
		if err != nil {
			t.Fatal(err)
		}
		defer x.Close()
		if got, err := io.ReadAll(x); err != nil || string(got) != string(d) {
			t.Fatal("zła treść po przełączeniu:", len(got), err)
		}
		return time.Since(t0)
	}
	read()
	first, second := a, bb
	if bb.reads.Load() > 0 {
		first, second = bb, a
	}
	first.bps.Store(200 << 10) // 4 MiB trwałoby 20 s
	if x := read(); x > 6*time.Second {
		t.Fatal("odczyt został na zamulonym dysku:", x)
	}
	if second.reads.Load() == 0 {
		t.Fatal("drugi dysk nie został użyty")
	}
	read()
	n := first.reads.Load()
	if x := read(); x > 2*time.Second || first.reads.Load() != n {
		t.Fatal("zamulony dysk nadal jest pierwszym wyborem:", x)
	}
	// Oba wolne: nie ma dokąd uciekać, ale odczyt musi się skończyć.
	second.bps.Store(1 << 20)
	if x := read(); x > 15*time.Second {
		t.Fatal(x)
	}
}

// Suma dysków: nowe pliki omijają zamulony dysk, dopóki inny ma miejsce.
func TestPoolAvoidsSlowDisk(t *testing.T) {
	r := newRig(t, 100<<20)
	a := r.slow("A")
	r.slow("B")
	b := r.bucket("s", "safe", []string{"A", "B"})
	a.bps.Store(400 << 10)
	d := crypt.Random(300 << 10)
	count := func() int64 { return r.e.ProvStatus("A").Chunks }
	for i := 0; i < 40 && count() == 0; i++ {
		if err := r.put(b, string(rune('a'+i)), d); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.put(b, "pomiar B", crypt.Random(300<<10)); err != nil {
		t.Fatal(err)
	}
	for r.e.prov("B").UpSpeed() == 0 {
		r.put(b, crypt.ID(), d)
	}
	n := count()
	for range 20 {
		if err := r.put(b, crypt.ID(), d); err != nil {
			t.Fatal(err)
		}
	}
	if x := count(); x != n {
		t.Fatalf("nowe pliki nadal idą na zamulony dysk: %d → %d", n, x)
	}
}

// Duża wysyłka nie może wypchnąć z cache danych, które ktoś czyta.
func TestUploadKeepsReadCache(t *testing.T) {
	t.Parallel()
	r := newRig(t, 4<<20)
	b := r.bucket("b", "all", []string{"A"}, []string{"B"})
	hot := crypt.Random(512 << 10)
	if err := r.put(b, "gorący", hot); err != nil {
		t.Fatal(err)
	}
	r.check(b, "gorący", hot)
	r.check(b, "gorący", hot)
	for i := range 10 {
		if err := r.put(b, string(rune('a'+i)), crypt.Random(2<<20)); err != nil {
			t.Fatal(err)
		}
	}
	r.until("wysłane", healthy)
	_, v, _ := r.e.S.Head("b", "gorący")
	for _, c := range v.Chunks {
		if !r.e.Cache.Has(c.ID) {
			t.Fatal("wysyłka 20 MB wypchnęła z cache czytany plik")
		}
	}
	s := r.e.Cache.Stats()
	if s.Used > s.Max || s.Pinned != 0 || s.Owed != 0 {
		t.Fatalf("%+v", s)
	}
}

// Przy zaległościach wolnego dysku cache trzyma to, co pójdzie następne.
func TestOwedEviction(t *testing.T) {
	t.Parallel()
	c, err := OpenCache(t.TempDir(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	id := func(i int) string { return hex2(i) + "000000000000000000000000000000" }
	add := func(i, copies int) {
		f, _ := c.tmp()
		f.Write(make([]byte, 100))
		f.Close()
		if err := c.add(id(i), f.Name(), 100, copies, false); err != nil {
			t.Fatal(err)
		}
	}
	add(0, 0) // czytany
	for i := 1; i <= 7; i++ {
		add(i, 2)
		c.copied(id(i))
	}
	c.mu.Lock()
	ok := c.evict(300)
	c.mu.Unlock()
	if !ok || !c.Has(id(0)) || !c.Has(id(1)) || c.Has(id(7)) {
		t.Fatal("miał zniknąć najnowszy zaległy, nie czytany ani najstarszy zaległy")
	}
	for i := 1; i <= 6; i++ {
		c.copied(id(i))
	}
	c.mu.Lock()
	c.evict(1000)
	c.mu.Unlock()
	if s := c.Stats(); s.Used != 0 || s.Owed != 0 || s.Pinned != 0 {
		t.Fatalf("%+v", s)
	}
}
