package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

type rig struct {
	t    *testing.T
	dir  string
	key  []byte
	e    *Engine
	stop context.CancelFunc // zamyka też bazę
	halt context.CancelFunc
	max  int64
}

func newRig(t *testing.T, max int64) *rig {
	r := &rig{t: t, dir: t.TempDir(), key: crypt.Random(32), max: max}
	r.start()
	for _, n := range []string{"A", "B", "C"} {
		r.prov(n)
	}
	return r
}

func (r *rig) start() {
	s, err := store.Open(filepath.Join(r.dir, "db"), "node1000")
	if err != nil {
		r.t.Fatal(err)
	}
	c, err := OpenCache(filepath.Join(r.dir, "cache"), r.max)
	if err != nil {
		r.t.Fatal(err)
	}
	r.e = New(s, c, r.key)
	s.OnChange = r.e.Changed
	ctx, stop := context.WithCancel(context.Background())
	r.halt = stop
	r.stop = func() { stop(); r.e.Wait(); s.Close() }
	if err := r.e.Start(ctx); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { stop(); r.e.Wait() })
}

func (r *rig) prov(n string) {
	p := filepath.Join(r.dir, n)
	os.MkdirAll(p, 0o700)
	if err := provider.InitLocal(n, p, ""); err != nil {
		r.t.Fatal(err)
	}
	r.e.S.Put(store.Write{Kind: store.KProvider, Key: n, Doc: store.Provider{ID: n, Name: n, Type: "local", Node: "node1000", Params: map[string]string{"path": p, "reserve": "1"}}})
}

func (r *rig) bucket(n, ack string, mirror ...[]string) *Bucket {
	r.e.S.Put(store.Write{Kind: store.KBucket, Key: n, Doc: store.Bucket{Name: n, Mirror: mirror, Encrypt: true, Ack: ack,
		Key: crypt.SealBox(r.key, crypt.Random(32), "bucket/"+n), ChunkSize: 256 << 10, ReadAhead: 3, KeepDays: 0}})
	b, err := r.e.Bucket(n)
	if err != nil {
		r.t.Fatal(err)
	}
	return b
}

// plug odłącza lub podłącza dysk (przez znacznik) i odświeża stan.
func (r *rig) plug(n string, on bool) {
	a, b := filepath.Join(r.dir, n), filepath.Join(r.dir, n+".odlaczony")
	if on {
		a, b = b, a
	}
	if err := os.Rename(a, b); err != nil {
		r.t.Fatal(err)
	}
	for range 3 {
		r.e.prov(n).Ping(context.Background())
	}
	if r.e.prov(n).Online() != on {
		r.t.Fatal("stan dysku", n)
	}
}

func (r *rig) put(b *Bucket, k string, d []byte) error {
	_, _, err := r.e.PutObject(WithSize(context.Background(), int64(len(d))), b, k, "", nil, bytes.NewReader(d), nil)
	return err
}

func (r *rig) check(b *Bucket, k string, d []byte) {
	r.t.Helper()
	_, v, err := r.e.Head(context.Background(), b, k)
	if err != nil {
		r.t.Fatal(k, err)
	}
	for range 4 {
		off := int64(0)
		n := int64(len(d))
		if n > 1 {
			off = mrand.Int64N(n)
			n = 1 + mrand.Int64N(n-off)
		}
		x, err := r.e.Open(b, v, off, n)
		if err != nil {
			r.t.Fatal(err)
		}
		got, err := io.ReadAll(x)
		x.Close()
		if err != nil || !bytes.Equal(got, d[off:off+n]) {
			r.t.Fatalf("%s [%d+%d] mam %d B: %v", k, off, n, len(got), err)
		}
	}
}

func (r *rig) dropCache() {
	r.e.Cache.mu.Lock()
	var ids []string
	for id, x := range r.e.Cache.m {
		if !x.pin && x.open == 0 {
			ids = append(ids, id)
		}
	}
	r.e.Cache.mu.Unlock()
	for _, id := range ids {
		r.e.Cache.drop(id)
	}
}

func (r *rig) until(what string, f func(Summary) bool) {
	r.t.Helper()
	var s Summary
	for range 150 {
		s, _ = r.e.Summary()
		if f(s) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.t.Fatalf("%s: %+v", what, s)
}

func healthy(s Summary) bool { return s.Missing == 0 && s.NoCopy == 0 && s.Uploading == 0 }

func TestRoundTripSizes(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "safe", []string{"A"}, []string{"B"})
	const c = 256 << 10
	for _, n := range []int{0, 1, crypt.Frame - 1, crypt.Frame, crypt.Frame + 1, c - 1, c, c + 1, 5*c + 12345} {
		d := crypt.Random(n)
		if err := r.put(b, "x", d); err != nil {
			t.Fatal(n, err)
		}
		r.check(b, "x", d)
		r.dropCache()
		r.check(b, "x", d)
	}
}

func TestDiskDiesAndReturns(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "safe", []string{"A"}, []string{"B"})
	d1, d2 := crypt.Random(700<<10), crypt.Random(900<<10)
	if err := r.put(b, "przed", d1); err != nil {
		t.Fatal(err)
	}
	r.until("start", healthy)
	r.plug("A", false)
	if err := r.put(b, "w trakcie", d2); err != nil {
		t.Fatal("awaria jednego dysku nie może przerwać zapisu:", err)
	}
	r.dropCache()
	r.check(b, "przed", d1)
	r.check(b, "w trakcie", d2)
	if s, _ := r.e.Summary(); s.Missing == 0 || s.AtRisk == 0 {
		t.Fatalf("braki powinny być widoczne: %+v", s)
	}
	r.dropCache() // znika z cache: nadrabianie musi czytać z B
	r.plug("A", true)
	r.until("nadrobienie", healthy)
	r.plug("B", false)
	r.dropCache()
	r.check(b, "w trakcie", d2)
}

func TestCorruptionHeals(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "all", []string{"A"}, []string{"B"})
	d := crypt.Random(600 << 10)
	if err := r.put(b, "x", d); err != nil {
		t.Fatal(err)
	}
	r.until("start", healthy)
	n := 0
	filepath.Walk(filepath.Join(r.dir, "A", "data"), func(p string, i os.FileInfo, _ error) error {
		if !i.IsDir() {
			if n++; n == 1 {
				os.Remove(p)
			} else {
				f, _ := os.OpenFile(p, os.O_WRONLY, 0)
				f.WriteAt([]byte("BLAD"), 1000)
				f.Close()
			}
		}
		return nil
	})
	r.dropCache()
	// kontrola po katalogach, aż wszystkie uszkodzenia zostaną wykryte
	for range n {
		for i := range 256 {
			if err := r.e.ScrubDir("A", hex2(i)); err != nil {
				t.Fatal(err)
			}
		}
		r.until("naprawa", healthy)
	}
	r.plug("B", false)
	r.dropCache()
	r.check(b, "x", d)
}

func hex2(i int) string { const h = "0123456789abcdef"; return string([]byte{h[i>>4], h[i&15]}) }

func TestFastModeSurvivesRestart(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "fast", []string{"A"}, []string{"B"})
	r.plug("A", false)
	r.plug("B", false)
	d := crypt.Random(500 << 10)
	if err := r.put(b, "x", d); err != nil {
		t.Fatal(err)
	}
	// porzucony zapis: kawałek w cache, bez obiektu
	if _, err := r.e.writeOnly(b, crypt.Random(1000)); err != nil {
		t.Fatal(err)
	}
	before := r.e.Cache.Stats().Count
	r.stop()
	r.start()
	if n := r.e.Cache.Stats().Count; n != before-1 {
		t.Fatal("porzucony kawałek powinien zniknąć, a potwierdzone zostać:", before, n)
	}
	b, _ = r.e.Bucket("b")
	r.check(b, "x", d)
	r.plug2("A")
	r.plug2("B")
	r.until("wysłanie po restarcie", healthy)
	if s := r.e.Cache.Stats(); s.Pinned != 0 {
		t.Fatal("nadal przypięte", s)
	}
}

func (e *Engine) writeOnly(b *Bucket, d []byte) (*Written, error) {
	dek, _ := e.NewDEK(b)
	return e.Write(context.Background(), b, crypt.ID(), dek, bytes.NewReader(d))
}

func (r *rig) plug2(n string) {
	os.Rename(filepath.Join(r.dir, n+".odlaczony"), filepath.Join(r.dir, n))
	r.e.prov(n).Ping(context.Background())
	r.e.Kick()
}

func TestCacheLimitAndBackpressure(t *testing.T) {
	t.Parallel()
	r := newRig(t, 1<<20)
	b := r.bucket("b", "safe", []string{"A"})
	d := crypt.Random(3 << 20) // plik większy od cache
	if err := r.put(b, "duzy", d); err != nil {
		t.Fatal(err)
	}
	if s := r.e.Cache.Stats(); s.Used > 1<<20 {
		t.Fatal("limit cache przekroczony", s)
	}
	r.check(b, "duzy", d)
	f := r.bucket("f", "fast", []string{"A"})
	r.plug("A", false)
	ctx, c := context.WithTimeout(context.Background(), 3*time.Second)
	defer c()
	_, _, err := r.e.PutObject(ctx, f, "x", "", nil, bytes.NewReader(d), nil)
	if err == nil {
		t.Fatal("zapis ponad cache bez dysku nie może się udać")
	}
	if !errors.Is(err, ErrBusy) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func files(p string) (n int) {
	filepath.Walk(filepath.Join(p, "data"), func(_ string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() {
			n++
		}
		return nil
	})
	return
}

func TestGCAndPolicyChange(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "all", []string{"A"}, []string{"B"})
	keep, drop := crypt.Random(600<<10), crypt.Random(600<<10)
	r.put(b, "k", drop)
	r.put(b, "k", keep)
	r.put(b, "usuniety", drop)
	r.e.DeleteObject("b", "usuniety")
	if err := r.e.GC(time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := files(filepath.Join(r.dir, "A")); n != 9 {
		t.Fatal("przed karencją nic nie znika, plików:", n)
	}
	r.plug("B", false)
	r.e.GC(time.Now().Add(2 * time.Hour))
	if n := files(filepath.Join(r.dir, "A")); n != 3 {
		t.Fatal("po karencji zostaje tylko bieżąca wersja, plików:", n)
	}
	r.plug("B", true)
	r.e.GC(time.Now().Add(2 * time.Hour))
	if n := files(filepath.Join(r.dir, "B")); n != 3 {
		t.Fatal("B powinien nadrobić usuwanie", n)
	}
	// zamiana B na C: najpierw nowa kopia, potem sprzątanie starej
	x := b.Bucket
	x.Mirror = [][]string{{"A"}, {"C"}}
	r.e.S.Put(store.Write{Kind: store.KBucket, Key: "b", Doc: x})
	r.until("przenosiny", healthy)
	r.e.GC(time.Now())
	if a, bb, c := files(filepath.Join(r.dir, "A")), files(filepath.Join(r.dir, "B")), files(filepath.Join(r.dir, "C")); a != 3 || bb != 0 || c != 3 {
		t.Fatal("po przenosinach", a, bb, c)
	}
	r.dropCache()
	b, _ = r.e.Bucket("b")
	r.check(b, "k", keep)
}

func TestBackupRestore(t *testing.T) {
	t.Parallel()
	r := newRig(t, 100<<20)
	b := r.bucket("b", "all", []string{"A"})
	d := crypt.Random(300 << 10)
	r.put(b, "x", d)
	if err := r.e.Backup(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.e.prov("A").D
	n, err := LatestBackup(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if Restore(context.Background(), p, n, crypt.Random(32), filepath.Join(r.dir, "zly")) == nil {
		t.Fatal("zły klucz otworzył kopię")
	}
	to := filepath.Join(r.dir, "db2")
	if err := Restore(context.Background(), p, n, r.key, to); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(to, "node2")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, v, err := s.Head("b", "x"); err != nil || v.Size != int64(len(d)) {
		t.Fatal(v, err)
	}
}

func TestPacking(t *testing.T) {
	packUrgent, packLinger = 150*time.Millisecond, 400*time.Millisecond
	r := newRig(t, 200<<20)
	p := r.e.prov("B").P
	p.Pack = "on"
	r.e.S.Put(store.Write{Kind: store.KProvider, Key: "B", Doc: p})
	b := r.bucket("b", "safe", []string{"A"}, []string{"B"})
	data := map[string][]byte{}
	for i := range 40 {
		k := string(rune('a'+i%26)) + string(rune('0'+i/26))
		data[k] = crypt.Random(20<<10 + i)
		t0 := time.Now()
		if err := r.put(b, k, data[k]); err != nil {
			t.Fatal(err)
		}
		if time.Since(t0) > 120*time.Millisecond && !testing.Short() {
			t.Logf("zapis %s trwał %s", k, time.Since(t0))
		}
	}
	r.until("wszystko spakowane", healthy)
	pb := filepath.Join(r.dir, "B")
	n0 := files(pb)
	if n0 >= 20 || files(filepath.Join(r.dir, "A")) != 40 {
		t.Fatal("małe pliki powinny być w paczkach tylko na B:", n0)
	}
	// odczyt wyłącznie z paczek
	r.plug("A", false)
	r.dropCache()
	for k, d := range data {
		r.check(b, k, d)
	}
	r.plug("A", true)
	// usunięcie 3/4 plików: paczki przepisane, reszta nadal czytelna
	i := 0
	for k := range data {
		if i++; i <= 30 {
			r.e.DeleteObject("b", k)
			delete(data, k)
		}
	}
	size := func() (n int64) {
		filepath.Walk(filepath.Join(pb, "data"), func(_ string, i os.FileInfo, err error) error {
			if err == nil && !i.IsDir() {
				n += i.Size()
			}
			return nil
		})
		return
	}
	s0 := size()
	for range 2 {
		if err := r.e.GC(time.Now().Add(2 * time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if s := size(); s*2 > s0 {
		t.Fatal("miejsce po usuniętych nie wróciło:", s0, "→", s)
	}
	r.plug("A", false)
	r.dropCache()
	for k, d := range data {
		r.check(b, k, d)
	}
	r.plug("A", true)
	// znika cała paczka: kontrola wykrywa, naprawa odtwarza z A
	filepath.Walk(filepath.Join(pb, "data"), func(p string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() {
			os.Remove(p)
		}
		return nil
	})
	r.dropCache()
	for i := range 256 {
		if err := r.e.ScrubDir("B", hex2(i)); err != nil {
			t.Fatal(err)
		}
	}
	r.until("odbudowa paczek", healthy)
	r.plug("A", false)
	r.dropCache()
	for k, d := range data {
		r.check(b, k, d)
	}
}

// Pula: plik w całości na jednym dysku, a awaria dysku nie rusza reszty.
func TestPoolKeepsFilesWhole(t *testing.T) {
	r := newRig(t, 400<<20)
	for _, n := range []string{"A", "B", "C"} { // małe dyski, razem 9 MB
		var p store.Provider
		r.e.S.Get(store.KProvider, n, &p)
		p.MaxBytes = 3 << 20
		r.e.S.Put(store.Write{Kind: store.KProvider, Key: n, Doc: p})
	}
	b := r.bucket("suma", "safe", []string{"A", "B", "C"})
	where := func(k string) map[string]int {
		_, v, err := r.e.S.Head("suma", k)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]int{}
		for _, c := range v.Chunks {
			ps, _ := r.e.places(c.ID)
			for id := range ps {
				m[id]++
			}
		}
		return m
	}
	used := map[string]bool{}
	var on string
	files := map[string][]byte{}
	for i := range 7 { // 7 MB: więcej niż mieszczą dwa dyski
		k := string(rune('a' + i))
		files[k] = crypt.Random(1 << 20)
		if err := r.put(b, k, files[k]); err != nil {
			t.Fatal(k, err)
		}
		m := where(k)
		if len(m) != 1 && i < 6 {
			t.Fatal("plik pocięty między dyski:", m)
		}
		for id := range m {
			used[id] = true
			on = id
		}
	}
	if len(used) != 3 {
		t.Fatal("pula nie używa wszystkich dysków:", used)
	}
	// plik większy niż wolne miejsce na jednym dysku rozlewa się na inne
	big := r.bucket("duze", "safe", []string{"A", "B", "C"})
	d := crypt.Random(1 << 20)
	if err := r.put(big, "x", d); err != nil {
		t.Fatal("brak miejsca mimo puli:", err)
	}
	r.check(big, "x", d)
	// utrata jednego dysku: pliki z innych nadal się czytają
	r.dropCache()
	r.plug(on, false)
	ok := 0
	for k, d := range files {
		if where(k)[on] == 0 {
			r.check(b, k, d)
			ok++
		}
	}
	if ok == 0 {
		t.Fatal("brak plików poza utraconym dyskiem")
	}
}

// Wysyłka kończąca się w trakcie zamykania nie może zawisnąć na zapisie kopii.
func TestPlaceAfterStop(t *testing.T) {
	r := newRig(t, 100<<20)
	r.halt()
	r.e.Wait()
	done := make(chan error, 1)
	go func() {
		for i := range 40 {
			if err := r.e.putPlace(store.PlaceKey(strings.Repeat("a", 30)+string(rune('a'+i%26)), "A"), store.Place{Len: 1}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("zapis kopii wisi po zatrzymaniu")
	}
}

func TestOrphansUseIndex(t *testing.T) {
	r := newRig(t, 100<<20)
	rows, err := r.e.S.DB.Query("EXPLAIN QUERY PLAN "+orphanSQL, store.KPlace, "n", 1, "[]")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	plan := ""
	for rows.Next() {
		var a, b, c int
		var s string
		if err := rows.Scan(&a, &b, &c, &s); err != nil {
			t.Fatal(err)
		}
		plan += s + "\n"
	}
	if !strings.Contains(plan, "SEARCH x USING PRIMARY KEY (kind=? AND key=?)") {
		t.Fatal("łączenie każdej kopii z każdą:\n" + plan)
	}
}
